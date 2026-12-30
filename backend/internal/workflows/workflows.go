// ---
// relationships:
//   implements: menagerie
//   references: [workspace-api, template-service-api, workspace, job-without-timeout-blocks-workspace]
// ---

// Package workflows runs the create and upgrade operations. Each is a job
// that holds its workspace's job slot from the request to its end,
// including while its template interview waits for answers. Create
// interviews, initializes the workspace repository, generates, checks what
// the definition needs from the host, commits the independent root of the
// workspace branch, backs it up and starts the devcontainer. Upgrade backs up local changes to tracked files, interviews,
// applies the merge, commits, backs up and rebuilds. Apply-branch fetches a
// branch of the workspace repository, backs up every local change, brings
// the branch into the workspace, backs up and rebuilds. Delete backs up and
// removes the workspace from the host. Remove-copy removes a folder whose name a workspace of
// another host has, and backs nothing up.
//
// The workspace root can go away while a job waits. README.md lists the waits of every
// operation, also of those that other packages run, with the check after each.
package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/backups"
	"github.com/wyrd-company/menagerie/backend/internal/credential"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/registrycreds"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Templates is the template service. *templates.Client satisfies it.
type Templates interface {
	StartInterview(ctx context.Context, s templates.Selector) (*templates.Reply, error)
	AnswerInterview(ctx context.Context, s templates.Selector, session, submission json.RawMessage) (*templates.Reply, error)
	Generate(ctx context.Context, s templates.Selector, session json.RawMessage, hookToken string) (*templates.Applied, error)
	StartUpgrade(ctx context.Context, s templates.Selector, reanswer bool) (*templates.Reply, error)
	AnswerUpgrade(ctx context.Context, s templates.Selector, session, submission json.RawMessage) (*templates.Reply, error)
	ApplyUpgrade(ctx context.Context, s templates.Selector, session json.RawMessage, hookToken string) (*templates.Applied, error)
	// CheckSince checks a version and says whether its commit is since or
	// descends from it.
	CheckSince(ctx context.Context, address, ref, since string, credential *templates.Credential) (*templates.Checked, error)
}

// Runtime starts, stops and rebuilds devcontainers with their provisioning,
// reads their state and lists the running containers that mount a folder.
// *provisioning.Steps satisfies it.
type Runtime interface {
	Status(ctx context.Context, folder string) (devcontainer.Status, error)
	Start(ctx context.Context, folder string, p devcontainer.Progress) error
	Stop(ctx context.Context, folder string, p devcontainer.Progress) error
	Rebuild(ctx context.Context, folder string, p devcontainer.Progress) error
	Mounting(ctx context.Context, folder string) ([]string, error)
	// Create starts a workspace with no commit: it checks the host and runs
	// save, which commits and backs the workspace up, before the start.
	Create(ctx context.Context, folder string, p devcontainer.Progress, save func(context.Context) error) error
	// Delete removes a workspace from the host, and runs save, which commits
	// and backs the workspace up, before it removes anything.
	Delete(ctx context.Context, folder string, p devcontainer.Progress, save func(context.Context) error) error
	// Copy identifies a folder whose name another host's workspace has, and RemoveCopy removes
	// it from this host.
	Copy(ctx context.Context, folder string) (is string, err error)
	RemoveCopy(ctx context.Context, folder, is string, p devcontainer.Progress) error
}

// Remotes reaches a backup repository. *backups.Repositories satisfies it.
type Remotes interface {
	// Remote is the repository repo, reached with its credential.
	Remote(repo agentprotocol.BackupRepository) *backup.Remote
}

// Options compose the workflows.
type Options struct {
	Root *workspace.Root
	// Holds says whether this host holds a container name or a key for a workspace,
	// which a delete then removes also when the folder is gone.
	Holds func(ctx context.Context, workspace string) (bool, error)
	// Record has the controller record the backup repository that a job moved a
	// workspace's backups to, and returns once this host knows that it has. A refusal is
	// an *agentprotocol.Error.
	Record    func(ctx context.Context, job string, of agentprotocol.Assignment, to agentprotocol.BackupRepository) error
	Templates Templates
	// Remotes reaches the backup repository the workspace's backups go to and
	// Apply branch fetches from.
	Remotes Remotes
	// Runtime is that of a job, which works from the assignment of its command.
	Runtime func(agentprotocol.Assignment) Runtime
	// Hooks runs the template service's hooks in throwaway containers.
	// Nil refuses every hook.
	Hooks *throwaway.HookRunner
	// RunnerImage returns the image a template's hooks run in: the template's
	// own, or another when it has none, "".
	RunnerImage func(ctx context.Context, own string) (string, error)
	// RestartLimit bounds the start of a devcontainer an apply refused
	// after stopping it; zero is DefaultRestartLimit.
	RestartLimit time.Duration
}

// Workflows owns the create, upgrade, apply-branch and delete operations of an
// agent, and the interviews of the first two.
type Workflows struct {
	opts Options

	mu         sync.Mutex
	interviews map[string]*interview
}

// New returns the workflows.
func New(opts Options) *Workflows {
	return &Workflows{opts: opts, interviews: map[string]*interview{}}
}

// Operations returns the start, create, upgrade, apply-branch, delete,
// remove-copy and move-backup operations.
func (w *Workflows) Operations() agent.Operations {
	return agent.Operations{
		agentprotocol.OperationStart:         w.start,
		agentprotocol.OperationCreate:        w.create,
		agentprotocol.OperationUpgrade:       w.upgrade,
		agentprotocol.OperationChangeAnswers: w.changeAnswers,
		agentprotocol.OperationApplyBranch:   w.applyBranch,
		agentprotocol.OperationDelete:        w.delete,
		agentprotocol.OperationRemoveCopy:    w.removeCopy,
		agentprotocol.OperationMoveBackup:    w.moveBackup,
	}
}

// Job error kinds of the create and upgrade operations, beside the
// container operations' kinds.
const (
	KindWorkspaceExists     = "workspace-exists"
	KindTemplateRefused     = "template-refused"
	KindTemplateUnavailable = "template-service-unavailable"
	KindGenerationFailed    = "generation-failed"
	KindUpgradeFailed       = "upgrade-failed"
	KindNotApplied          = "not-applied"
	KindMergeConflicted     = "merge-conflicted"
	KindBackupFailed        = "backup-failed"
)

// named resolves the folder of a workspace whose name is also a branch, which
// create and upgrade need. It changes nothing.
func (w *Workflows) named(name string) (string, error) {
	if err := workspace.ValidName(name); err != nil {
		return "", &agentprotocol.Error{Kind: agent.KindInvalidWorkspaceName, Message: err.Error()}
	}
	if _, err := backup.Branch(name); err != nil {
		return "", &agentprotocol.Error{Kind: agent.KindInvalidWorkspaceName, Message: err.Error()}
	}
	return w.opts.Root.FolderPath(name)
}

// parametersOf are the command's parameters, whose type its operation decides.
func parametersOf[P agentprotocol.Parameters](command agentprotocol.StartJob) (P, error) {
	parameters, ok := command.Parameters.(P)
	if !ok {
		return parameters, fmt.Errorf("a %s with parameters of another operation", command.Operation)
	}
	return parameters, nil
}

// create refuses a workspace whose folder exists.
func (w *Workflows) create(_ context.Context, command agentprotocol.StartJob) (jobsRunner, error) {
	name := command.Assignment.Workspace
	folder, err := w.named(name)
	if err != nil {
		return nil, err
	}
	parameters, err := parametersOf[agentprotocol.CreateParameters](command)
	if err != nil {
		return nil, err
	}
	if command.Assignment.Template == nil {
		return nil, fmt.Errorf("the create of workspace %s names no template", name)
	}
	if _, err := os.Lstat(folder); err == nil {
		return nil, &agentprotocol.Error{Kind: KindWorkspaceExists, Message: fmt.Sprintf("workspace %s already exists", name)}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("whether workspace %s exists cannot be read: %w", name, err)
	}
	return (&creation{w: w, name: name, folder: folder, template: templateOf(command.Assignment, parameters.Template),
		remote: w.backups(command.Assignment), assignment: command.Assignment}).run, nil
}

// upgrade applies the version the command names, for a workspace whose folder
// exists.
func (w *Workflows) upgrade(_ context.Context, command agentprotocol.StartJob) (jobsRunner, error) {
	parameters, err := parametersOf[agentprotocol.UpgradeParameters](command)
	if err != nil {
		return nil, err
	}
	u, err := w.upgrading(command, parameters.Template)
	if err != nil {
		return nil, err
	}
	u.reanswer = parameters.Reanswer
	return u.run, nil
}

// changeAnswers asks every question of the version that the workspace has again.
func (w *Workflows) changeAnswers(_ context.Context, command agentprotocol.StartJob) (jobsRunner, error) {
	parameters, err := parametersOf[agentprotocol.ChangeAnswersParameters](command)
	if err != nil {
		return nil, err
	}
	u, err := w.upgrading(command, parameters.Template)
	if err != nil {
		return nil, err
	}
	u.reanswer, u.keeps = true, true
	return u.run, nil
}

func (w *Workflows) upgrading(command agentprotocol.StartJob, version agentprotocol.PinnedVersion) (*upgrading, error) {
	name := command.Assignment.Workspace
	if _, err := w.named(name); err != nil {
		return nil, err
	}
	folder, err := agent.ExistingFolder(w.opts.Root, name)
	if err != nil {
		return nil, err
	}
	if command.Assignment.Template == nil {
		return nil, fmt.Errorf("the %s of workspace %s names no template", command.Operation, name)
	}
	return &upgrading{w: w, runtime: w.opts.Runtime(command.Assignment), name: name, folder: folder, template: templateOf(command.Assignment, version),
		remote: w.backups(command.Assignment), previous: appliedOf(command.Assignment)}, nil
}

// template is the template of a job: that of the command's assignment at the version
// that the command pins.
type template struct {
	ID          string
	Source      string
	Address     string
	RunnerImage string
	Credential  credential.Credential
	// Version is the pinned version. Its commit is "" when no check has recorded one.
	Version applied.Version
}

func templateOf(assignment agentprotocol.Assignment, version agentprotocol.PinnedVersion) template {
	out := template{Version: applied.Version{Version: version.Version, Tag: version.Tag, Commit: given(version.Commit)}}
	if t := assignment.Template; t != nil {
		out.ID, out.Source, out.Address, out.RunnerImage, out.Credential = t.ID, t.Source, t.Address, given(t.RunnerImage), gitcreds.Assigned(t.Credential)
	}
	return out
}

// appliedOf is the template version last applied to the workspace.
func appliedOf(assignment agentprotocol.Assignment) applied.State {
	if a := assignment.Applied; a != nil {
		return applied.State{Version: given(a.Version), Commit: given(a.Commit)}
	}
	return applied.State{}
}

// given is what s points to, or "".
func given(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// backups gives a job the backup repository its command names, or a
// *backups.NoRepositoryError.
type backupOf func() (*backup.Remote, error)

func (w *Workflows) backups(assignment agentprotocol.Assignment) backupOf {
	return func() (*backup.Remote, error) {
		if assignment.BackupRepository == nil {
			return nil, &backups.NoRepositoryError{Workspace: assignment.Workspace}
		}
		return w.opts.Remotes.Remote(*assignment.BackupRepository), nil
	}
}

// start starts a workspace, and finishes a create that failed after
// generation.
func (w *Workflows) start(_ context.Context, command agentprotocol.StartJob) (jobsRunner, error) {
	name := command.Assignment.Workspace
	folder, err := agent.ExistingFolder(w.opts.Root, name)
	if err != nil {
		return nil, err
	}
	runtime := w.opts.Runtime(command.Assignment)
	return func(ctx context.Context, run *jobs.Run) error {
		pending, err := backup.CreatePending(run.Own(folder), name)
		if err != nil {
			return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("reading the workspace repository failed: %w; the devcontainer was not started", err)}
		}
		if !pending {
			return agent.ContainerFailure(runtime.Start(ctx, folder, run))
		}
		fmt.Fprintf(run.Log(""), "the workspace's create did not finish; finishing it\n")
		saving := &saving{runtime: runtime, name: name, folder: folder, remote: w.backups(command.Assignment),
			output:  backup.Output{Record: backup.RecordName},
			message: fmt.Sprintf("Create workspace %s", name),
		}
		return saving.finish(ctx, run, "nothing was committed or started; start the workspace again when this is fixed")
	}, nil
}

// selector names the workspace and the template version a job pinned: its
// registered template's address with the current version's tag and commit,
// and the template's credential.
func (w *Workflows) selector(name, folder string, tpl template) templates.Selector {
	return templates.Selector{Workspace: name, Target: folder, Address: tpl.Address, Ref: tpl.Version.Tag, Commit: tpl.Version.Commit,
		Credential: templates.CredentialOf(tpl.Credential.App, tpl.Credential.Key)}
}

// hooks is the hook grant of one generate or apply request. Its zero
// value grants nothing, so the template service refuses every hook.
type hooks struct{ grant *throwaway.HookGrant }

// grantHooks lets the template service run the template's hooks against
// targets of kind, for the job's folder, in its runner image and console,
// until revoke. The hooks stop when ctx, the job's, is cancelled.
func (w *Workflows) grantHooks(ctx context.Context, run *jobs.Run, folder string, tpl template, kind throwaway.TargetKind) (hooks, error) {
	if w.opts.Hooks == nil {
		return hooks{}, nil
	}
	image := w.opts.RunnerImage
	grant, err := w.opts.Hooks.Grant(ctx, throwaway.HookJob{
		ID:     run.JobID(),
		Folder: folder,
		Here:   run.Here,
		Target: kind,
		Image: func(ctx context.Context) (string, error) {
			if image == nil {
				return "", &throwaway.ImageError{Err: throwaway.Reason("no runner image is configured")}
			}
			return image(ctx, tpl.RunnerImage)
		},
		Log: run.Log,
	})
	return hooks{grant}, err
}

func (h hooks) token() string {
	if h.grant == nil {
		return ""
	}
	return h.grant.Token()
}

// revoke refuses the token and waits for the hooks still running, so no
// hook writes to the folder after the job's template step.
func (h hooks) revoke() {
	if h.grant != nil {
		h.grant.Revoke()
	}
}

// kind is the job error kind of a failed generate or apply: the runner
// image's or its registry credentials' when a hook found no image.
func (h hooks) kind(fallback string) string {
	if h.grant == nil {
		return fallback
	}
	err := h.grant.ImageFailure()
	var credErr *registrycreds.Error
	switch {
	case errors.As(err, &credErr):
		return agent.KindRegistryCredentialsUnavailable
	case err != nil:
		return agent.KindRunnerImageUnavailable
	}
	return fallback
}
