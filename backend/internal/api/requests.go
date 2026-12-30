// ---
// relationships:
//   implements: [workspace-api, controller-and-agents]
// ---

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// JobRequest is the body of POST /api/jobs.
type JobRequest struct {
	Policies   []string `json:"policies,omitempty"`
	Operation  string   `json:"operation"`
	Workspace  string   `json:"workspace"`
	TemplateID string   `json:"templateId,omitempty"`
	// Host names the approved host on which a create makes the workspace, for which it can be
	// left out while there is one, the one that a move moves it to, and the one whose folder a
	// remove-copy removes.
	Host string `json:"host,omitempty"`
	// Volumes are the workspace's own volumes that a move copies, which names none by an empty
	// list.
	Volumes *[]string `json:"volumes,omitempty"`
	// BackupRepositoryID names the registered backup repository a create
	// backs the workspace up to, or a move-backup moves its backups to.
	BackupRepositoryID string `json:"backupRepositoryId,omitempty"`
	// Branch names the branch of the workspace repository that
	// apply-branch applies.
	Branch string `json:"branch,omitempty"`
	// Reanswer makes an upgrade ask every question again, with the
	// workspace's recorded answers as the defaults.
	Reanswer bool `json:"reanswer,omitempty"`
}

// CommitMessage is the message of a commit started through the workspace API.
const CommitMessage = "chore(menagerie): commit workspace changes"

// Kinds that refuse a job request.
const (
	KindInvalidRequest        = "invalid-request"
	KindInvalidWorkspaceName  = "invalid-workspace-name"
	KindWorkspaceNotFound     = "workspace-not-found"
	KindWorkspaceExists       = "workspace-exists"
	KindTemplateNotRegistered = "template-not-registered"
	KindUpgradeNotNeeded      = "upgrade-not-needed"
	KindTemplateVersionMoved  = "template-version-moved"
	// KindAppliedVersionUnknown refuses to change the answers of a workspace whose template
	// version is not one of its template's.
	KindAppliedVersionUnknown = "applied-version-unknown"
	// KindBackupRepositoryUnchanged refuses a move to the repository the
	// workspace already backs up to.
	KindBackupRepositoryUnchanged = "backup-repository-unchanged"
)

func refuse(status int, kind, format string, args ...any) error {
	return &RequestError{Status: status, Kind: kind, Message: fmt.Sprintf(format, args...)}
}

// jobRequest is a request for a job with what the host's grant says about it.
type jobRequest struct {
	JobRequest
	// asked is the job with its host, as a create begins it.
	asked store.Create
	// allowed are the policies a create can choose.
	allowed []string
}

// operations check a request against Menagerie's data and return what the agent
// needs beside the workspace's assignment. A create also begins the workspace's
// data. Each is one transaction, which ends before the agent is asked.
var operations = map[string]func(tx *store.Tx, req jobRequest) (agentprotocol.Parameters, error){
	agentprotocol.OperationStart:         existing(noParameters),
	agentprotocol.OperationStop:          existing(noParameters),
	agentprotocol.OperationRebuild:       existing(noParameters),
	agentprotocol.OperationApplyPolicies: existing(noParameters),
	agentprotocol.OperationCommit:        existing(commit),
	agentprotocol.OperationApplyBranch:   existing(applyBranch),
	agentprotocol.OperationUpgrade:       existing(upgrade),
	agentprotocol.OperationChangeAnswers: existing(changeAnswers),
	agentprotocol.OperationMoveBackup:    existing(moveBackup),
	agentprotocol.OperationDelete:        deletion,
	agentprotocol.OperationCreate:        create,
	agentprotocol.OperationRemoveCopy:    removeCopy,
}

// checkRequest refuses a request whose members alone say that it cannot be.
func checkRequest(req JobRequest) error {
	if err := workspace.ValidName(req.Workspace); err != nil {
		return refuse(http.StatusBadRequest, KindInvalidWorkspaceName, "%v", err)
	}
	if !agentprotocol.ValidWorkspaceName(req.Workspace) {
		return refuse(http.StatusBadRequest, KindInvalidWorkspaceName, "a workspace name has at most 255 characters")
	}
	switch req.Operation {
	case agentprotocol.OperationCreate, agentprotocol.OperationUpgrade, agentprotocol.OperationChangeAnswers, agentprotocol.OperationApplyBranch:
		if _, err := backup.Branch(req.Workspace); err != nil {
			return refuse(http.StatusBadRequest, KindInvalidWorkspaceName, "%v", err)
		}
	}
	switch {
	case req.Operation == agentprotocol.OperationCreate && req.TemplateID == "":
		return refuse(http.StatusBadRequest, KindInvalidRequest, "templateId is required")
	case req.Operation == agentprotocol.OperationUpgrade && req.TemplateID != "":
		return refuse(http.StatusBadRequest, KindInvalidRequest, "an upgrade takes no templateId: it applies the current version of the workspace's template")
	case req.Operation == agentprotocol.OperationChangeAnswers && req.TemplateID != "":
		return refuse(http.StatusBadRequest, KindInvalidRequest, "a change of answers takes no templateId: it keeps the workspace's template and version")
	case req.Operation == agentprotocol.OperationApplyBranch && req.Branch == "":
		return refuse(http.StatusBadRequest, KindInvalidRequest, "branch is required")
	case req.Operation == agentprotocol.OperationRemoveCopy && req.Host == "":
		return refuse(http.StatusBadRequest, KindInvalidRequest, "host is required: name the host that has the folder")
	case req.Operation == controller.OperationMove && (req.Host == "" || req.Volumes == nil):
		return refuse(http.StatusBadRequest, KindInvalidRequest, "host and volumes are required: name the host to move the workspace to, and the workspace's own volumes to copy, or none in an empty list")
	case req.Operation == agentprotocol.OperationMoveBackup && req.BackupRepositoryID == "":
		return refuse(http.StatusBadRequest, KindInvalidRequest, "backupRepositoryId is required: name the registered backup repository to move the workspace's backups to")
	}
	if req.Operation == agentprotocol.OperationApplyBranch {
		if _, err := backup.ApplyBranch(req.Branch); err != nil {
			return refuse(http.StatusBadRequest, "invalid-branch", "%v", err)
		}
	}
	return nil
}

// existing refuses a request for a workspace that has no folder on its host. Of one that is
// being created the host says that itself, because its create can have made the folder
// since the last report, and then has the workspace's slot.
func existing(then func(*store.Tx, jobRequest) (agentprotocol.Parameters, error)) func(*store.Tx, jobRequest) (agentprotocol.Parameters, error) {
	return func(tx *store.Tx, req jobRequest) (agentprotocol.Parameters, error) {
		_, creating, err := tx.Creating(req.Workspace)
		if err != nil {
			return nil, err
		}
		if !creating {
			if err := hasFolder(tx, req.Workspace); err != nil {
				return nil, err
			}
		}
		return then(tx, req)
	}
}

// hasFolder refuses a workspace that has no folder on its host, by the last report.
func hasFolder(tx *store.Tx, name string) error {
	host, err := tx.Host(name)
	if err != nil {
		return err
	}
	if report, there, err := tx.Report(host, name); err != nil {
		return err
	} else if !there || !report.HasFolder() {
		return refuse(http.StatusNotFound, KindWorkspaceNotFound, "%v: %s", workspace.ErrNotFound, name)
	}
	return nil
}

func noParameters(*store.Tx, jobRequest) (agentprotocol.Parameters, error) {
	return agentprotocol.NoParameters{}, nil
}

func commit(*store.Tx, jobRequest) (agentprotocol.Parameters, error) {
	return agentprotocol.CommitParameters{Message: CommitMessage}, nil
}

// deletion also takes a workspace whose folder is gone and for which its host still
// holds a name or a key, listed as no-folder.
func deletion(tx *store.Tx, req jobRequest) (agentprotocol.Parameters, error) {
	exists, err := tx.Exists(req.Workspace)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, refuse(http.StatusNotFound, KindWorkspaceNotFound, "%v: %s", workspace.ErrNotFound, req.Workspace)
	}
	return agentprotocol.NoParameters{}, nil
}

// removeCopy removes a folder of a host whose name the workspace of another host has.
func removeCopy(tx *store.Tx, req jobRequest) (agentprotocol.Parameters, error) {
	_, volumes, err := controller.Copy(tx, req.asked.Host, req.Workspace)
	return agentprotocol.RemoveCopyParameters{Volumes: volumes}, err
}

// create names a registered template, whose current version its job pins, and
// begins the workspace's data, which keeps the name from another create and from
// discovery. It refuses a name Menagerie's data has, and a template whose current
// version's tag has moved.
func create(tx *store.Tx, req jobRequest) (agentprotocol.Parameters, error) {
	template, err := tx.Template(req.TemplateID)
	if errors.Is(err, store.ErrNoTemplate) {
		return nil, refuse(http.StatusNotFound, KindUnknownTemplate, "no registered template has the id %q", req.TemplateID)
	} else if err != nil {
		return nil, err
	}
	if template.CurrentMoved() {
		return nil, moved(template)
	}
	backups, err := createBackups(tx, req.BackupRepositoryID)
	if err != nil {
		return nil, err
	}
	on, err := tx.Host(req.Workspace)
	if err != nil {
		return nil, err
	}
	report, there, err := tx.Report(req.asked.Host, req.Workspace)
	switch {
	case err != nil:
		return nil, err
	case there && report.Copy != nil && on == "":
		return nil, refuse(http.StatusConflict, KindWorkspaceExists, "host %s has a copy of a workspace %s, which a move left; remove the copy first", req.asked.Host, req.Workspace)
	case there && report.HasFolder() && (on == "" || on == req.asked.Host):
		return nil, refuse(http.StatusConflict, KindWorkspaceExists, "workspace %s already exists", req.Workspace)
	case on == req.asked.Host:
		return nil, refuse(http.StatusConflict, KindWorkspaceExists, "workspace %s already exists in Menagerie's data: it is being created, or its folder is gone and it still holds a binding or a key, which its delete removes", req.Workspace)
	case on != "":
		return nil, refuse(http.StatusConflict, KindWorkspaceExists, "workspace %s already exists on host %s", req.Workspace, on)
	}
	if err := tx.BeginCreate(req.asked, template.ID, backups.ID); err != nil {
		return nil, err
	}
	if err := tx.SetCreateSelection(req.Workspace, req.Policies, req.allowed); err != nil {
		return nil, selectionError(err)
	}
	return agentprotocol.CreateParameters{Template: pinned(template)}, nil
}

// createBackups is the backup repository a create names, or, when it names
// none, the only registered one.
func createBackups(tx *store.Tx, id string) (store.BackupRepository, error) {
	if id != "" {
		return backupRepository(tx, id)
	}
	registered, err := tx.BackupRepositories()
	if err != nil {
		return store.BackupRepository{}, err
	}
	if len(registered) != 1 {
		return store.BackupRepository{}, refuse(http.StatusBadRequest, KindInvalidRequest, "backupRepositoryId is required: name one of the registered backup repositories")
	}
	return registered[0], nil
}

func backupRepository(tx *store.Tx, id string) (store.BackupRepository, error) {
	repository, err := tx.BackupRepository(id)
	if errors.Is(err, store.ErrNoBackupRepository) {
		return repository, refuse(http.StatusNotFound, KindUnknownBackupRepository, "no registered backup repository has the id %q", id)
	}
	return repository, err
}

// upgrade applies the current version of the workspace's registered template. It
// is refused when the workspace has no registered template, when its applied
// version is that version or a newer one, so no upgrade applies an older
// version, and while that version's tag has moved.
func upgrade(tx *store.Tx, req jobRequest) (agentprotocol.Parameters, error) {
	template, last, err := registered(tx, req.Workspace)
	if err != nil {
		return nil, err
	}
	if last.Version != "" && !applied.Newer(template.CurrentVersion, last.Version) {
		return nil, refuse(http.StatusConflict, KindUpgradeNotNeeded, "workspace %s already has version %s of template %s, whose current version is %s", req.Workspace, last.Version, template.ID, template.CurrentVersion)
	}
	if template.CurrentMoved() {
		return nil, moved(template)
	}
	return agentprotocol.UpgradeParameters{Template: pinned(template), Reanswer: req.Reanswer}, nil
}

// changeAnswers asks the questions of the version the workspace has again, whatever the
// template's current version is. It is refused when that version is not known or is no
// longer one of the template's, since the template service reads the template at its tag.
func changeAnswers(tx *store.Tx, req jobRequest) (agentprotocol.Parameters, error) {
	template, last, err := registered(tx, req.Workspace)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(template.Versions, func(v store.Version) bool { return v.Version == last.Version })
	if last.Version == "" || i < 0 {
		return nil, refuse(http.StatusConflict, KindAppliedVersionUnknown, "the version of template %s that workspace %s has is not one of the template's known versions; upgrade the workspace, with every question asked again, to change its answers", template.ID, req.Workspace)
	}
	// The applied commit pins the version, so the template service refuses a tag moved since.
	version := agentprotocol.PinnedVersion{Version: last.Version, Tag: template.Versions[i].Tag, Commit: &template.Versions[i].Commit}
	if last.Commit != "" {
		version.Commit = &last.Commit
	}
	return agentprotocol.ChangeAnswersParameters{Template: version}, nil
}

// registered is a workspace's registered template and the version last applied from it.
func registered(tx *store.Tx, name string) (store.Template, store.AppliedVersion, error) {
	id, err := tx.WorkspaceTemplate(name)
	if err != nil {
		return store.Template{}, store.AppliedVersion{}, err
	}
	if id == "" {
		return store.Template{}, store.AppliedVersion{}, refuse(http.StatusConflict, KindTemplateNotRegistered, "workspace %s has no registered template; register the template its applied record names, which joins it", name)
	}
	template, err := tx.Template(id)
	if err != nil {
		return store.Template{}, store.AppliedVersion{}, err
	}
	last, err := tx.AppliedVersion(name)
	return template, last, err
}

// applyBranch gives the agent the versions that the applied record of the branch
// is checked against.
func applyBranch(tx *store.Tx, req jobRequest) (agentprotocol.Parameters, error) {
	parameters := agentprotocol.ApplyBranchParameters{Branch: req.Branch}
	id, err := tx.WorkspaceTemplate(req.Workspace)
	if err != nil || id == "" {
		return parameters, err
	}
	template, err := tx.Template(id)
	if err != nil {
		return nil, err
	}
	known := agentprotocol.BranchTemplate{CurrentVersion: template.CurrentVersion, CurrentMoved: template.CurrentMoved()}
	for _, v := range template.Versions {
		known.Versions = append(known.Versions, agentprotocol.PinnedVersion{Version: v.Version, Tag: v.Tag, Commit: &v.Commit})
	}
	parameters.Template = &known
	return parameters, nil
}

// moveBackup names a registered backup repository other than the one the
// workspace backs up to.
func moveBackup(tx *store.Tx, req jobRequest) (agentprotocol.Parameters, error) {
	destination, err := backupRepository(tx, req.BackupRepositoryID)
	if err != nil {
		return nil, err
	}
	current, ok, err := tx.WorkspaceBackupRepository(req.Workspace)
	if err != nil {
		return nil, err
	}
	if ok && current.ID == destination.ID {
		return nil, refuse(http.StatusConflict, KindBackupRepositoryUnchanged, "workspace %s already backs up to %s", req.Workspace, current.Name)
	}
	return agentprotocol.MoveBackupParameters{Destination: controller.BackupRepository(destination)}, nil
}

// moved refuses a create or an upgrade of a template whose current
// version's tag has moved.
func moved(template store.Template) error {
	return &RequestError{Status: http.StatusConflict, Kind: KindTemplateVersionMoved, Message: registry.MovedMessage(template)}
}

// pinned is the template's current version, as its job works from.
func pinned(template store.Template) agentprotocol.PinnedVersion {
	out := agentprotocol.PinnedVersion{Version: template.CurrentVersion, Tag: template.CurrentTag}
	if template.CurrentCommit != "" {
		out.Commit = &template.CurrentCommit
	}
	return out
}

// createHost is the approved host that a create is for: the one that it names, or, when it
// names none, the only one.
func (s *Server) createHost(ctx context.Context, name string) (string, error) {
	var hosts []string
	if err := s.opts.Data.Update(ctx, func(tx *store.Tx) (err error) { hosts, err = tx.Hosts(); return err }); err != nil {
		return "", err
	}
	switch {
	case name != "" && slices.Contains(hosts, name):
		return name, nil
	case name != "":
		return "", refuse(http.StatusNotFound, KindUnknownHost, "no approved host is called %q", name)
	case len(hosts) == 0:
		return "", refuse(http.StatusBadRequest, KindInvalidRequest, "no host is approved yet, so no workspace can be created")
	case len(hosts) > 1:
		return "", refuse(http.StatusBadRequest, KindInvalidRequest, "host is required: name one of the approved hosts, %s", strings.Join(hosts, ", "))
	}
	return hosts[0], nil
}

// start checks a request and has the workspace's host run its job.
func (s *Server) start(ctx context.Context, req jobRequest) (*controller.Job, error) {
	if err := checkRequest(req.JobRequest); err != nil {
		return nil, err
	}
	return s.opts.Hosts.Start(ctx, controller.Command{Workspace: req.Workspace, Operation: req.Operation, Host: req.Host,
		Prepare: func(tx *store.Tx, asked store.Create) (agentprotocol.Parameters, error) {
			if err := rootUsable(tx, asked.Host); err != nil {
				return nil, err
			}
			req.asked = asked
			return operations[req.Operation](tx, req)
		}})
}
