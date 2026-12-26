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
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// PolicyApplication imports a workspace's policy selection, which its host
// applies.
type PolicyApplication interface {
	EnsureImported(context.Context, string) error
}

func selectionError(err error) *RequestError {
	var policy *store.PolicyError
	if errors.As(err, &policy) {
		status := 422
		if policy.Kind == "selection-changed" || policy.Kind == "settings-changed" {
			status = 409
		}
		return &RequestError{status, policy.Kind, policy.Message}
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

// createPolicies checks the policies a create chooses, and returns those it could
// choose.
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
	if s.opts.Policies == nil {
		if len(selected) > 0 {
			return nil, &RequestError{409, "provisioning-unavailable", "Configure provisioning.wyrwood before choosing workspace policies."}
		}
		if err = settings.ValidateChoices(selected, nil, true); err != nil {
			return nil, selectionError(err)
		}
		return nil, nil
	}
	_, policies, err := s.opts.Policies.Policies(ctx)
	if err != nil {
		return nil, &RequestError{503, "wyrwood-unavailable", err.Error()}
	}
	allowed := []string{}
	for _, p := range policies {
		allowed = append(allowed, p.Name)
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
	folder, err := agent.ExistingFolder(s.opts.Root, name)
	if err != nil {
		s.writeRequestError(w, err)
		return
	}
	var req struct {
		Policies *[]string `json:"policies"`
		Revision *int64    `json:"revision"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&req); err != nil {
		writeError(w, 400, apiError{Kind: "invalid-request", Message: err.Error()})
		return
	}
	if err = dec.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) || req.Policies == nil || req.Revision == nil || *req.Revision < 0 || !validPolicies(*req.Policies) {
		writeError(w, 400, apiError{Kind: "invalid-request", Message: "Send unique policies and a non-negative revision in one JSON document."})
		return
	}
	if s.opts.PolicyApplication == nil {
		writeError(w, 409, apiError{Kind: "provisioning-unavailable", Message: "Configure provisioning.wyrwood before changing workspace policies."})
		return
	}
	allowed, err := s.workspacePolicyNames(r.Context(), name)
	if err != nil {
		writeHostError(w, err)
		return
	}
	if err = s.opts.Data.Update(r.Context(), func(tx *store.Tx) error { return tx.AddWorkspace(r.PathValue("name")) }); err != nil {
		s.writeRequestError(w, err)
		return
	}
	// Import before any revision check, so a read before import cannot overwrite it.
	if err = s.opts.PolicyApplication.EnsureImported(r.Context(), folder); err != nil {
		writeError(w, 503, apiError{Kind: "wyrwood-unavailable", Message: err.Error()})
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

func (s *Server) workspacePolicyNames(ctx context.Context, name string) ([]string, error) {
	var names []string
	host, err := s.opts.Hosts.WorkspaceHost(ctx, name)
	if err != nil {
		return nil, err
	}
	result, err := controller.Ask(ctx, s.opts.Hosts, host, agentprotocol.Policies{})
	if err != nil {
		return nil, err
	}
	if result.Grant == nil {
		return nil, &agentprotocol.Error{Kind: "provisioning-unavailable", Message: "Configure provisioning.wyrwood before changing workspace policies."}
	}
	for _, p := range result.Policies {
		names = append(names, p.Name)
	}
	return names, nil
}

// applyPolicies has the workspace's host apply its selection, now or once the
// workspace's job has ended. A workspace without a folder has nothing to apply it
// to. No job is returned for these two.
func (s *Server) applyPolicies(ctx context.Context, name string) (*controller.Job, error) {
	if s.opts.PolicyApplication == nil {
		return nil, nil
	}
	job, err := s.opts.Hosts.ApplyPolicies(ctx, name)
	var refused *agentprotocol.Error
	if errors.As(err, &refused) && refused.Kind == KindWorkspaceNotFound {
		return nil, nil
	}
	return job, err
}

// ApplyPending starts each imported workspace whose binding lacks its selection.
// Failed attempts run once at start-up and are not repeated on a timer.
func (s *Server) ApplyPending(ctx context.Context) error {
	_, selections, err := s.opts.Data.Policies(ctx)
	if err != nil {
		return err
	}
	var failed []error
	for name, selection := range selections {
		if !selection.Imported || selection.AppliedRevision == nil || *selection.AppliedRevision != selection.Revision {
			if _, err := s.applyPolicies(ctx, name); err != nil {
				failed = append(failed, fmt.Errorf("workspace %s: %w", name, err))
			}
		}
	}
	return errors.Join(failed...)
}
