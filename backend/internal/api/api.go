// ---
// relationships:
//   implements: workspace-api
//   references: menagerie
// ---

// Package api serves the workspace service's browser API and, when given,
// the web UI's static files. Authentication wraps the returned handler.
package api

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/backuprepos"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Options compose a Server.
type Options struct {
	// Data is the controller's data, with what the hosts last reported.
	Data *store.Store
	// Hosts runs every job, on the host of its workspace, has the jobs of every
	// host, and answers what else needs a host.
	Hosts *controller.Controller
	// Registry registers and changes templates.
	Registry Registry
	// Backups registers backup repositories. Nil registers none.
	Backups BackupRegistry
	// Version is Menagerie's version, which the interface shows.
	Version string
	// UI holds the built web UI (index.html and assets/). Nil serves no UI.
	UI fs.FS
}

// Server is the workspace service's HTTP surface.
type Server struct {
	opts Options
	mux  *http.ServeMux
}

// Route is one API route.
type Route struct {
	Method  string
	Pattern string
}

func (s *Server) routes() []struct {
	Route
	handler http.HandlerFunc
} {
	return []struct {
		Route
		handler http.HandlerFunc
	}{
		{Route{http.MethodGet, "/healthz"}, health},
		{Route{http.MethodGet, "/api/version"}, s.version},
		{Route{http.MethodGet, "/api/workspaces"}, s.listWorkspaces},
		{Route{http.MethodPost, "/api/workspaces/{name}/t3-code-pairing-tokens"}, s.mintPairingToken},
		{Route{http.MethodPost, "/api/workspaces/{name}/move-plans"}, s.planMove},
		{Route{http.MethodGet, "/api/policies"}, s.listPolicies},
		{Route{http.MethodPut, "/api/policies/settings"}, s.savePolicySettings},
		{Route{http.MethodPut, "/api/workspaces/{name}/policies"}, s.saveWorkspacePolicies},
		{Route{http.MethodGet, "/api/templates"}, s.listTemplates},
		{Route{http.MethodPost, "/api/templates"}, s.registerTemplate},
		{Route{http.MethodPost, "/api/templates/addresses"}, s.readTemplateAddress},
		{Route{http.MethodPatch, "/api/templates/{id}"}, s.editTemplate},
		{Route{http.MethodDelete, "/api/templates/{id}"}, s.removeTemplate},
		{Route{http.MethodPost, "/api/templates/{id}/upgrades"}, s.upgradeTemplate},
		{Route{http.MethodPost, "/api/templates/{id}/version-checks"}, s.checkTemplateVersions},
		{Route{http.MethodPut, "/api/templates/{id}/credential"}, s.setTemplateCredential},
		{Route{http.MethodGet, "/api/backup-repositories"}, s.listBackupRepositories},
		{Route{http.MethodPost, "/api/backup-repositories"}, s.registerBackupRepository},
		{Route{http.MethodDelete, "/api/backup-repositories/{id}"}, s.removeBackupRepository},
		{Route{http.MethodPut, "/api/backup-repositories/{id}/credential"}, s.setBackupCredential},
		{Route{http.MethodGet, "/api/credentials"}, s.listCredentials},
		{Route{http.MethodGet, "/api/hosts"}, s.listHosts},
		{Route{http.MethodDelete, "/api/hosts/{name}"}, s.removeHost},
		{Route{http.MethodPost, "/api/hosts/{name}/approvals"}, s.approveHost},
		{Route{http.MethodDelete, "/api/hosts/{name}/approvals/{fingerprint}"}, s.rejectHost},
		{Route{http.MethodPost, "/api/hosts/{name}/takeover"}, s.confirmTakeover},
		{Route{http.MethodGet, "/api/jobs"}, s.listJobs},
		{Route{http.MethodPost, "/api/jobs"}, s.startJob},
		{Route{http.MethodGet, "/api/jobs/{id}"}, s.getJob},
		{Route{http.MethodGet, "/api/jobs/{id}/events"}, s.jobEvents},
		{Route{http.MethodPost, "/api/jobs/{id}/answers"}, s.answerJob},
		{Route{http.MethodPost, "/api/jobs/{id}/cancel"}, s.cancelJob},
		{Route{http.MethodPost, "/api/jobs/{id}/destination-off"}, s.destinationOff},
	}
}

// Routes lists the API routes the Server implements.
func (s *Server) Routes() []Route {
	var out []Route
	for _, r := range s.routes() {
		out = append(out, r.Route)
	}
	return out
}

// New returns a Server.
func New(opts Options) *Server {
	s := &Server{opts: opts, mux: http.NewServeMux()}
	for _, r := range s.routes() {
		s.mux.HandleFunc(r.Method+" "+r.Pattern, r.handler)
	}
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, apiError{Kind: "not-found", Message: "no such API route"})
	})
	if opts.UI != nil {
		s.mountUI(opts.UI)
	}
	return s
}

func health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": s.opts.Version})
}

// ServeHTTP implements http.Handler. What a request stores relies on what the agents said that
// it asked, so none of it is stored once the key of one of them was taken back.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		r = r.WithContext(store.Relying(r.Context()))
	}
	s.mux.ServeHTTP(w, r)
}

// Handle registers an additional route, such as a later operation's
// routes. Patterns use net/http ServeMux syntax.
func (s *Server) Handle(pattern string, h http.Handler) { s.mux.Handle(pattern, h) }

func (s *Server) mountUI(ui fs.FS) {
	index := func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, ui, "index.html")
	}
	s.mux.Handle("GET /assets/", http.FileServerFS(ui))
	s.mux.HandleFunc("GET /{$}", index)
	s.mux.HandleFunc("GET /create", index)
	s.mux.HandleFunc("GET /hosts", index)
	s.mux.HandleFunc("GET /policies", index)
	s.mux.HandleFunc("GET /templates", index)
	s.mux.HandleFunc("GET /backup-repositories", index)
	s.mux.HandleFunc("GET /workspaces/{name}/upgrade", index)
	s.mux.HandleFunc("GET /workspaces/{name}/answers", index)
}

type apiError struct {
	Kind        string `json:"kind"`
	Message     string `json:"message"`
	ActiveJobID string `json:"activeJobId,omitempty"`
	// Check names the registration check a template-check-failed refusal
	// failed.
	Check string `json:"check,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, e apiError) {
	writeJSON(w, status, map[string]apiError{"error": e})
}

type activeJob struct {
	JobID     string     `json:"jobId"`
	Operation string     `json:"operation"`
	State     jobs.State `json:"state"`
}

type workspaceHost struct {
	Name       string     `json:"name"`
	Connected  bool       `json:"connected"`
	ReportedAt *time.Time `json:"reportedAt"`
}

type workspaceRow struct {
	Host              workspaceHost       `json:"host"`
	Policies          []string            `json:"policies"`
	SelectionRevision int64               `json:"selectionRevision"`
	AppliedRevision   *int64              `json:"appliedRevision"`
	ApplyFailure      *store.ApplyFailure `json:"applyFailure"`
	SelectionImported bool                `json:"selectionImported"`
	XolotlKey         *string             `json:"xolotlKey"`
	NeedsChoice       []string            `json:"needsChoice"`
	Template          *templateRef        `json:"template"`
	// BackupRepository is the repository the workspace backs up to, or
	// null when it has none.
	BackupRepository *backupRepositoryRef `json:"backupRepository"`
	// AppliedVersion is the template version last applied, or null while
	// it is unknown; AppliedCommit is its commit, or null.
	AppliedVersion *string `json:"appliedVersion"`
	AppliedCommit  *string `json:"appliedCommit"`
	// NeedsUpgrade says that the template's current version is newer than
	// the applied version, which is known.
	NeedsUpgrade bool       `json:"needsUpgrade"`
	Name         string     `json:"name"`
	State        string     `json:"state"`
	ContainerID  *string    `json:"containerId"`
	ActiveJob    *activeJob `json:"activeJob"`
	// Copies are what moves left of the name on other hosts.
	Copies []workspaceCopy `json:"copies"`
}

// errDockerUnavailable says that a host's Docker Engine does not answer its agent, so that
// the state of its workspaces is not known.
func errDockerUnavailable(host string) error {
	return refuse(http.StatusServiceUnavailable, "docker-unavailable", "Docker Engine of host %s does not answer", host)
}

// rootUsable refuses what needs a host's workspace root while the host says that it cannot
// be used.
func rootUsable(tx *store.Tx, host string) error {
	problem, err := tx.RootProblem(host)
	if err == nil && problem != "" {
		return refuse(http.StatusInternalServerError, workspace.KindUnusable, "%s", problem)
	}
	return err
}

// listWorkspaces lists each workspace as its host last reported it: those with a
// folder, joined to their container, and those whose folder is gone and for which the host
// still holds a name or a key, as no-folder. A create that made no folder yet is not
// one of them. A connected single host still reports root and Docker errors. An away
// host and a troubled host among several are shown with what they last said.
func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	rows := []workspaceRow{}
	if err := s.opts.Data.Update(r.Context(), func(tx *store.Tx) error {
		rows = rows[:0]
		hosts, err := tx.AllEnrolled()
		if err != nil {
			return err
		}
		connected := s.opts.Hosts.Hosts()
		byName := make(map[string]workspaceHost, len(hosts))
		for _, h := range hosts {
			info := workspaceHost{Name: h.Name, Connected: slices.Contains(connected, h.Name)}
			if !h.ReportedAt.IsZero() {
				info.ReportedAt = &h.ReportedAt
			}
			byName[h.Name] = info
		}
		singleConnected := len(hosts) == 1 && byName[hosts[0].Name].Connected
		if singleConnected {
			if err := rootUsable(tx, hosts[0].Name); err != nil {
				return err
			}
		}
		names, err := tx.Workspaces()
		if err != nil {
			return err
		}
		settings, err := tx.PolicySettings()
		if err != nil {
			return err
		}
		for _, name := range names {
			row, there, err := rowOf(tx, name, settings, byName, singleConnected)
			if err != nil {
				return err
			}
			if there {
				rows = append(rows, row)
			}
		}
		return nil
	}); err != nil {
		s.writeRequestError(w, err)
		return
	}
	for i := range rows {
		rows[i] = s.withJob(rows[i])
	}
	writeJSON(w, http.StatusOK, map[string][]workspaceRow{"workspaces": rows})
}

// rowOf returns false for a workspace its host has never reported.
func rowOf(tx *store.Tx, name string, settings store.PolicySettings, hosts map[string]workspaceHost, singleConnected bool) (row workspaceRow, there bool, err error) {
	host, err := tx.Host(name)
	if err != nil {
		return row, false, err
	}
	report, there, err := tx.Report(host, name)
	if err != nil || !there {
		return row, false, err
	}
	if report.Silent && singleConnected {
		return row, false, errDockerUnavailable(host)
	}
	if report.State == "" {
		return row, false, nil // Its host has never said.
	}
	row = workspaceRow{Host: hosts[host], Name: name, State: report.State, ContainerID: optional(report.ContainerID)}
	last, err := tx.AppliedVersion(name)
	if err != nil {
		return row, false, err
	}
	row.AppliedVersion, row.AppliedCommit = optional(last.Version), optional(last.Commit)
	id, err := tx.WorkspaceTemplate(name)
	if err != nil {
		return row, false, err
	}
	if id != "" {
		template, err := tx.Template(id)
		if err != nil {
			return row, false, err
		}
		row.Template = &templateRef{ID: template.ID, Name: template.Name}
		row.NeedsUpgrade = last.Version != "" && applied.Newer(template.CurrentVersion, last.Version)
	}
	repository, ok, err := tx.WorkspaceBackupRepository(name)
	if err != nil {
		return row, false, err
	}
	if ok {
		row.BackupRepository = &backupRepositoryRef{ID: repository.ID, Name: repository.Name, URL: backuprepos.PublicURL(repository.URL)}
	}
	selection, err := tx.Selection(name)
	if err != nil {
		return row, false, err
	}
	row.Policies, row.SelectionRevision, row.SelectionImported, row.XolotlKey = selection.Policies, selection.Revision, selection.Imported, optional(selection.Key)
	row.NeedsChoice = []string{}
	if selection.Imported {
		row.NeedsChoice = settings.NeedsChoice(selection.Policies)
	}
	row.AppliedRevision = report.AppliedRevision
	// The failure of an earlier selection says nothing of this one.
	if report.FailedRevision != nil && *report.FailedRevision == selection.Revision {
		row.ApplyFailure = report.Failure
	}
	if row.Copies, err = copiesOf(tx, name); err != nil {
		return row, false, err
	}
	return row, true, nil
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// withJob names the workspace's unfinished job on its row.
func (s *Server) withJob(row workspaceRow) workspaceRow {
	if snap, ok := s.opts.Hosts.Active(row.Host.Name, row.Name); ok {
		row.ActiveJob = &activeJob{JobID: snap.JobID, Operation: snap.Operation, State: snap.State}
	}
	return row
}

func (s *Server) listJobs(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string][]jobs.Snapshot{"jobs": s.opts.Hosts.List()})
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	job, ok := s.opts.Hosts.Get(r.PathValue("id"))
	if !ok {
		s.writeRequestError(w, controller.ErrNoJob)
		return
	}
	writeJSON(w, http.StatusOK, job.Snapshot())
}

// maxRequestBody bounds a job request body. An interview answer is not
// held to it: it carries the whole session.
const maxRequestBody = 1 << 20

func (s *Server) startJob(w http.ResponseWriter, r *http.Request) {
	var req JobRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, apiError{Kind: "invalid-request", Message: err.Error()})
		return
	}
	// The body must end after one JSON document: a second decode must reach
	// EOF, which also rejects trailing delimiters that More does not see.
	if err := dec.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, apiError{Kind: "invalid-request", Message: "request body must hold exactly one JSON document"})
		return
	}
	if req.Operation != agentprotocol.OperationCreate && req.Policies != nil {
		s.writeRequestError(w, &RequestError{400, "invalid-request", "policies is only accepted for create."})
		return
	}
	if req.BackupRepositoryID != "" && req.Operation != agentprotocol.OperationCreate && req.Operation != agentprotocol.OperationMoveBackup {
		s.writeRequestError(w, &RequestError{400, "invalid-request", "backupRepositoryId is only accepted for create and move-backup."})
		return
	}
	if req.Host != "" && req.Operation != agentprotocol.OperationCreate && req.Operation != agentprotocol.OperationRemoveCopy && req.Operation != controller.OperationMove {
		s.writeRequestError(w, &RequestError{400, "invalid-request", "host is only accepted for create, move and remove-copy."})
		return
	}
	if req.Volumes != nil && req.Operation != controller.OperationMove {
		s.writeRequestError(w, &RequestError{400, "invalid-request", "volumes is only accepted for move."})
		return
	}
	if req.Host != "" && req.Operation == agentprotocol.OperationRemoveCopy {
		if _, err := s.createHost(r.Context(), req.Host); err != nil {
			s.writeRequestError(w, err)
			return
		}
	}
	asked := jobRequest{JobRequest: req}
	if req.Operation == agentprotocol.OperationCreate {
		host, err := s.createHost(r.Context(), req.Host)
		if err != nil {
			s.writeRequestError(w, err)
			return
		}
		req.Host, asked.Host = host, host
		// The prepare transaction checks the root again before reserving the name.
		if !slices.Contains(s.opts.Hosts.Hosts(), host) {
			s.writeRequestError(w, controller.ErrOffline)
			return
		}
		if err := s.opts.Data.Update(r.Context(), func(tx *store.Tx) error { return rootUsable(tx, host) }); err != nil {
			s.writeRequestError(w, err)
			return
		}
		allowed, err := s.createPolicies(r.Context(), req)
		if err != nil {
			s.writeRequestError(w, err)
			return
		}
		asked.allowed = allowed
	}
	if _, ok := operations[req.Operation]; !ok && req.Operation != controller.OperationMove {
		writeError(w, http.StatusBadRequest, apiError{Kind: "unknown-operation", Message: "operation " + quote(req.Operation) + " is not available"})
		return
	}
	var job *controller.Job
	var err error
	if req.Operation == controller.OperationMove {
		job, err = s.moveJob(r, req)
	} else {
		job, err = s.start(r.Context(), asked)
	}
	if err != nil {
		s.writeRequestError(w, err)
		return
	}
	w.Header().Set("Location", "/api/jobs/"+job.ID())
	writeJSON(w, http.StatusAccepted, job.Snapshot())
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
