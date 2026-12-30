// ---
// relationships:
//   implements: workspace-api
//   references: workspace-moves
// ---

package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// KindMoveSwitched refuses to cancel a move that has given its workspace to the other host.
const KindMoveSwitched = "move-switched"

// movePlan is the answer to a plan. What the workspace's host could not tell is null or empty.
type movePlan struct {
	Refusals           []jobs.Error `json:"refusals"`
	Bytes              *int64       `json:"bytes"`
	Files              *int64       `json:"files"`
	HasCopy            bool         `json:"hasCopy"`
	SourceArchitecture *string      `json:"sourceArchitecture"`
	Architecture       *string      `json:"architecture"`
	BindSources        []string     `json:"bindSources"`
	Volumes            []moveVolume `json:"volumes"`
	ExternalVolumes    []string     `json:"externalVolumes"`
}

type moveVolume struct {
	Name     string `json:"name"`
	Bytes    int64  `json:"bytes"`
	Selected bool   `json:"selected"`
}

func (s *Server) planMove(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := workspace.ValidName(name); err != nil {
		s.writeRequestError(w, refuse(http.StatusBadRequest, KindInvalidWorkspaceName, "%v", err))
		return
	}
	var req struct {
		Host string `json:"host"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, apiError{Kind: KindInvalidRequest, Message: err.Error()})
		return
	}
	if err := dec.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) || req.Host == "" {
		writeError(w, http.StatusBadRequest, apiError{Kind: KindInvalidRequest, Message: "send the host to move the workspace to in one JSON document"})
		return
	}
	plan, err := s.opts.Hosts.PlanMove(r.Context(), name, req.Host)
	if err != nil {
		s.writeRequestError(w, err)
		return
	}
	out := movePlan{Refusals: []jobs.Error{}, HasCopy: plan.HasCopy, SourceArchitecture: optional(plan.SourceArchitecture), Architecture: optional(plan.Architecture),
		BindSources: []string{}, Volumes: []moveVolume{}, ExternalVolumes: []string{}}
	for _, refusal := range plan.Refusals {
		out.Refusals = append(out.Refusals, jobs.Error{Kind: refusal.Kind, Message: refusal.Message})
	}
	if needs := plan.Needs; needs != nil {
		out.Bytes, out.Files = &needs.Bytes, &needs.Files
		out.BindSources, out.ExternalVolumes = append(out.BindSources, needs.BindSources...), append(out.ExternalVolumes, needs.ExternalVolumes...)
		for _, v := range needs.Volumes {
			out.Volumes = append(out.Volumes, moveVolume{Name: v.Name, Bytes: v.Bytes, Selected: slices.Contains(plan.Volumes, v.Name)})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// destinationOff has a manager confirm that the host a move goes to is off.
func (s *Server) destinationOff(w http.ResponseWriter, r *http.Request) {
	err := s.opts.Hosts.DestinationOff(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, controller.ErrNotWaiting):
		writeError(w, http.StatusConflict, apiError{Kind: "job-not-waiting", Message: "only a move whose undo waits for the host that it was going to can go on without that host"})
	case err != nil:
		s.writeRequestError(w, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// cancelMove has a move be undone. It answers before that is done, which can take long.
func (s *Server) cancelMove(w http.ResponseWriter, r *http.Request) {
	job, err := s.opts.Hosts.CancelMove(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, controller.ErrSwitched):
		writeError(w, http.StatusConflict, apiError{Kind: KindMoveSwitched, Message: err.Error()})
	case errors.Is(err, controller.ErrNotWaiting):
		writeError(w, http.StatusConflict, apiError{Kind: "job-not-waiting", Message: "the move has ended, or it failed and is being undone"})
	case err != nil:
		s.writeRequestError(w, err)
	default:
		writeJSON(w, http.StatusAccepted, job.Snapshot())
	}
}

// moveJob begins a move, which is a job of the controller and not of a host.
func (s *Server) moveJob(r *http.Request, req JobRequest) (*controller.Job, error) {
	if err := checkRequest(req); err != nil {
		return nil, err
	}
	return s.opts.Hosts.Move(r.Context(), req.Workspace, req.Host, *req.Volumes)
}

// copyState is what a copy is, whoever lists it.
type copyState struct {
	State   string    `json:"state"`
	Bytes   int64     `json:"bytes"`
	Volumes []string  `json:"volumes"`
	At      time.Time `json:"at"`
}

// workspaceCopy is what a move left of a workspace on another host.
type workspaceCopy struct {
	Host string `json:"host"`
	copyState
}

// hostCopy is what a move left on a host.
type hostCopy struct {
	Workspace string `json:"workspace"`
	copyState
}

func copyOf(r store.HostReport) copyState {
	return copyState{State: r.Copy.State, Bytes: r.Copy.Bytes, Volumes: append([]string{}, r.Copy.Volumes...), At: r.Copy.At}
}

func copiesOf(tx *store.Tx, name string) ([]workspaceCopy, error) {
	reports, err := tx.CopiesOf(name)
	if err != nil {
		return nil, err
	}
	out := []workspaceCopy{}
	for _, r := range reports {
		out = append(out, workspaceCopy{r.Host, copyOf(r)})
	}
	return out, nil
}

func copiesOn(reports []store.HostReport) []hostCopy {
	out := []hostCopy{}
	for _, r := range reports {
		out = append(out, hostCopy{r.Workspace, copyOf(r)})
	}
	return out
}
