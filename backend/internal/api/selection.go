// ---
// relationships:
//   implements: workspace-api
//   references: menagerie
// ---

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"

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

// provisionedName is the form of a workspace's name that Wyrwood and Xolotl take too.
var provisionedName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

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
	allowed, granted, err := s.grantedPolicies(ctx, req.Host)
	// A host whose Wyrwood does not answer has one too.
	var refused *agentprotocol.Error
	if provisions := granted || errors.As(err, &refused) && refused.Kind == "wyrwood-unavailable"; provisions && !provisionedName.MatchString(req.Workspace) {
		return nil, &RequestError{400, "invalid-workspace-name", "A provisioned workspace name must be 1 to 63 lowercase letters, digits, _ or -, starting with a letter or digit."}
	}
	if err != nil {
		return nil, err
	}
	if !granted && len(selected) > 0 {
		return nil, s.withoutWyrwood(ctx, "choosing workspace policies", req.Host)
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
	var host, workspaceID string
	if err := s.opts.Data.Update(r.Context(), func(tx *store.Tx) error {
		var err error
		host, err = tx.Host(name)
		if err != nil {
			return err
		}
		if host != "" && !slices.Contains(s.opts.Hosts.Hosts(), host) {
			return controller.ErrOffline
		}
		if err := rootUsable(tx, host); err != nil {
			return err
		}
		if err := hasFolder(tx, name); err != nil {
			return err
		}
		workspaceID, err = tx.WorkspaceID(name)
		return err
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
	allowed, granted, err := s.grantedPolicies(r.Context(), host)
	if err != nil {
		writeHostError(w, err)
		return
	}
	if !granted {
		s.writeRequestError(w, s.withoutWyrwood(r.Context(), "changing workspace policies", host))
		return
	}
	var current store.Selection
	if err = s.opts.Data.Update(r.Context(), func(tx *store.Tx) error {
		now, err := tx.WorkspaceID(name)
		if err != nil {
			return err
		}
		if now != workspaceID {
			return refuse(http.StatusNotFound, KindWorkspaceNotFound, "workspace %s is gone", name)
		}
		if err := rootUsable(tx, host); err != nil {
			return err
		}
		if err := hasFolder(tx, name); err != nil {
			return err
		}
		// The host imports the old selection from Wyrwood before it can be edited.
		selection, err := tx.Selection(name)
		if err != nil {
			return err
		}
		if !selection.Imported {
			return refuse(http.StatusServiceUnavailable, "wyrwood-unavailable", "The workspace's policy selection is still to be imported from Wyrwood. Try again.")
		}
		current, err = tx.SaveSelection(name, *req.Policies, *req.Revision, allowed)
		return err
	}); err != nil {
		var policy *store.PolicyError
		if errors.As(err, &policy) {
			err = selectionError(err)
		}
		s.writeRequestError(w, err)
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

// withoutWyrwood refuses what needs provisioning.wyrwood on one of these hosts, none of which has
// it. It is in the configuration of the host's agent, so the message says which host that is,
// unless the one agent is in this process.
func (s *Server) withoutWyrwood(ctx context.Context, before string, hosts ...string) error {
	on := " on one of the hosts " + strings.Join(hosts, ", ")
	if len(hosts) == 1 {
		var is store.Host
		if err := s.opts.Data.Update(ctx, func(tx *store.Tx) (err error) { is, _, err = tx.Enrolled(hosts[0]); return err }); err != nil {
			return err
		}
		if on = " on host " + is.Name; is.Own {
			on = ""
		}
	}
	return refuse(http.StatusConflict, "provisioning-unavailable", "Configure provisioning.wyrwood%s before %s.", on, before)
}

// grantedPolicies asks a host for the policies that its grant covers now. granted is false
// for a host without Wyrwood.
func (s *Server) grantedPolicies(ctx context.Context, host string) (names []string, granted bool, err error) {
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
