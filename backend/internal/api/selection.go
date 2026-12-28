// ---
// relationships:
//   implements: workspace-api
//   references: menagerie
// ---

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

func selectionError(err error) *RequestError {
	var policy *store.PolicyError
	if errors.As(err, &policy) {
		status := 422
		if policy.Kind == "selection-changed" || policy.Kind == "settings-changed" {
			status = 409
		}
		return &RequestError{status, policy.Kind, policy.Message}
	}
	if errors.Is(err, store.ErrRetired) {
		return &RequestError{http.StatusServiceUnavailable, KindHostOffline, err.Error()}
	}
	return &RequestError{500, "internal-error", err.Error()}
}

func validPolicies(names []string) bool {
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] || len(name) > 64 || !regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`).MatchString(name) {
			return false
		}
		seen[name] = true
	}
	return true
}

// createPolicies checks the policies a create chooses against the grant of the host it
// is for, and returns those it could choose.
func (s *Server) createPolicies(ctx context.Context, req JobRequest) ([]string, error) {
	if !validPolicies(req.Policies) {
		return nil, &RequestError{400, "invalid-request", "Policies must be a list of unique Wyrwood policy names."}
	}
	settings, _, err := s.opts.Data.Policies(ctx)
	if err != nil {
		return nil, err
	}
	selected := slices.Concat(req.Policies, settings.Required)
	if s.opts.Provisioned && (len(req.Workspace) == 0 || len(req.Workspace) > 63 || !regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`).MatchString(req.Workspace)) {
		return nil, &RequestError{400, "invalid-workspace-name", "A provisioned workspace name must be 1 to 63 lowercase letters, digits, _ or -, starting with a letter or digit."}
	}
	allowed, granted, err := s.workspacePolicyNames(ctx, req.Workspace)
	if err != nil {
		return nil, err
	}
	if !granted && len(selected) > 0 {
		return nil, &RequestError{409, "provisioning-unavailable", "Configure provisioning.wyrwood before choosing workspace policies."}
	}
	if err = store.CheckAllowed(selected, allowed); err != nil {
		return nil, selectionError(err)
	}
	if err = settings.ValidateChoices(selected, nil, true); err != nil {
		return nil, selectionError(err)
	}
	return allowed, nil
}

func (s *Server) saveWorkspacePolicies(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := workspace.ValidName(name); err != nil {
		s.writeRequestError(w, refuse(http.StatusBadRequest, KindInvalidWorkspaceName, "%v", err))
		return
	}
	if err := s.opts.Data.Update(r.Context(), func(tx *store.Tx) error {
		host, err := tx.Host(name)
		if err != nil {
			return err
		}
		return cmp.Or(rootUsable(tx, host), hasFolder(tx, name))
	}); err != nil {
		s.writeRequestError(w, err)
		return
	}
	var req struct {
		Policies *[]string `json:"policies"`
		Revision *int64    `json:"revision"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, 400, apiError{Kind: "invalid-request", Message: err.Error()})
		return
	}
	if err := dec.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) || req.Policies == nil || req.Revision == nil || *req.Revision < 0 || !validPolicies(*req.Policies) {
		writeError(w, 400, apiError{Kind: "invalid-request", Message: "Send unique policies and a non-negative revision in one JSON document."})
		return
	}
	allowed, granted, err := s.workspacePolicyNames(r.Context(), name)
	if err != nil {
		writeHostError(w, err)
		return
	}
	if !granted {
		writeError(w, 409, apiError{Kind: "provisioning-unavailable", Message: "Configure provisioning.wyrwood before changing workspace policies."})
		return
	}
	// A selection that is still to be read from the workspace's binding cannot be
	// changed. Its host reads it as soon as Wyrwood answers. An edit that was made
	// before that is stale then.
	if selection, err := s.opts.Data.Selection(r.Context(), name); err != nil {
		s.writeRequestError(w, err)
		return
	} else if !selection.Imported {
		writeError(w, 503, apiError{Kind: "wyrwood-unavailable", Message: "The workspace's policy selection is still to be imported from Wyrwood. Try again."})
		return
	}
	current, err := s.opts.Data.SaveSelection(r.Context(), name, *req.Policies, *req.Revision, allowed)
	if err != nil {
		s.writeRequestError(w, selectionError(err))
		return
	}
	job, err := s.applyPolicies(r.Context(), name)
	if err != nil {
		s.writeRequestError(w, err)
		return
	}
	var id *string
	if job != nil {
		value := job.ID()
		id = &value
	}
	writeJSON(w, 200, struct {
		Revision int64   `json:"selectionRevision"`
		JobID    *string `json:"jobId"`
	}{current.Revision, id})
}

// workspacePolicyNames asks the host of a workspace, or of one that is to be created
// there, for the policies that its grant covers now. granted is false for a host
// without Wyrwood.
func (s *Server) workspacePolicyNames(ctx context.Context, name string) (names []string, granted bool, err error) {
	host, err := s.opts.Hosts.WorkspaceHost(ctx, name)
	if err != nil {
		return nil, false, err
	}
	result, err := controller.Ask(ctx, s.opts.Hosts, host, agentprotocol.Policies{})
	if err != nil {
		return nil, false, err
	}
	for _, p := range result.Policies {
		names = append(names, p.Name)
	}
	return names, result.Grant != nil, nil
}

// applyPolicies has the workspace's host apply its selection, now or once the
// workspace's job has ended. A workspace without a folder has nothing to apply it
// to. No job is returned for these two.
func (s *Server) applyPolicies(ctx context.Context, name string) (*controller.Job, error) {
	job, err := s.opts.Hosts.ApplyPolicies(ctx, name)
	var refused *agentprotocol.Error
	if errors.As(err, &refused) && refused.Kind == KindWorkspaceNotFound || errors.Is(err, workspace.ErrNotFound) {
		return nil, nil
	}
	return job, err
}
