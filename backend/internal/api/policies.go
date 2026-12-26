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
	"slices"
	"strings"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/wyrwood/operator"
)

// PolicySource reads Wyrwood's current grant and policy list for each request.
type PolicySource interface {
	Policies(context.Context) (operator.Grant, []operator.Policy, error)
}

type policyRow struct {
	Name         string    `json:"name"`
	ValueNames   []string  `json:"valueNames"`
	InGrant      bool      `json:"inGrant"`
	NotGrantedOn *[]string `json:"notGrantedOn,omitempty"`
}

func (s *Server) listPolicies(w http.ResponseWriter, r *http.Request) {
	grant, policies, hosts, err := s.readPolicies(r.Context())
	if err != nil {
		writeHostError(w, err)
		return
	}
	settings, selections, err := s.opts.Data.Policies(r.Context())
	if err != nil {
		writeError(w, 500, apiError{Kind: "internal-error", Message: err.Error()})
		return
	}
	names := settings.Names()
	for _, selection := range selections {
		names = append(names, selection.Policies...)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	for _, name := range names {
		if !slices.ContainsFunc(policies, func(p policyRow) bool { return p.Name == name }) {
			row := policyRow{Name: name, ValueNames: []string{}}
			if s.opts.Hosts != nil {
				row.NotGrantedOn = &hosts
			}
			policies = append(policies, row)
		}
	}
	slices.SortFunc(policies, func(a, b policyRow) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, 200, struct {
		Grant    *operator.Grant      `json:"grant"`
		Policies []policyRow          `json:"policies"`
		Settings store.PolicySettings `json:"settings"`
	}{grant, policies, settings})
}

func (s *Server) savePolicySettings(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Required *[]string `json:"required"`
		Groups   *[]struct {
			ID       *int64   `json:"id"`
			Name     string   `json:"name"`
			Mode     string   `json:"mode"`
			Policies []string `json:"policies"`
		} `json:"groups"`
		Revision *int64 `json:"revision"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeError(w, 400, apiError{Kind: "invalid-request", Message: err.Error()})
		return
	}
	if err := decoder.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) || request.Required == nil || request.Groups == nil || request.Revision == nil || *request.Revision < 0 {
		writeError(w, 400, apiError{Kind: "invalid-request", Message: "Send required, groups and a non-negative revision in one JSON document."})
		return
	}
	grant, policies, _, err := s.readPolicies(r.Context())
	if err != nil {
		writeHostError(w, err)
		return
	}
	if grant == nil {
		writeError(w, 409, apiError{Kind: "provisioning-unavailable", Message: "Configure provisioning.wyrwood before changing policy settings."})
		return
	}
	allowed := make([]string, 0, len(policies))
	for _, p := range policies {
		allowed = append(allowed, p.Name)
	}
	groups := make([]store.PolicyGroup, 0, len(*request.Groups))
	for _, group := range *request.Groups {
		g := store.PolicyGroup{Name: group.Name, Mode: group.Mode, Policies: group.Policies}
		if group.ID != nil {
			if *group.ID <= 0 {
				writeError(w, 422, apiError{Kind: "invalid-settings", Message: "A group id must name an existing group; omit id for a new group."})
				return
			}
			g.ID = *group.ID
		}
		groups = append(groups, g)
	}
	_, before, err := s.opts.Data.Policies(r.Context())
	if err != nil {
		s.writeRequestError(w, err)
		return
	}
	settings, err := s.opts.Data.SavePolicySettings(r.Context(), store.PolicySettings{Required: *request.Required, Groups: groups, Revision: *request.Revision}, allowed)
	if err != nil {
		var refusal *store.PolicyError
		if errors.As(err, &refusal) {
			status := 422
			if refusal.Kind == "settings-changed" {
				status = 409
			}
			writeError(w, status, apiError{Kind: refusal.Kind, Message: refusal.Message})
			return
		}
		writeError(w, 500, apiError{Kind: "internal-error", Message: err.Error()})
		return
	}
	_, selections, err := s.opts.Data.Policies(r.Context())
	if err != nil {
		s.writeRequestError(w, err)
		return
	}
	for name, selection := range selections {
		if selection.Revision != before[name].Revision {
			if _, err := ExistingFolder(s.opts.Root, name); err != nil {
				continue
			}
			if _, err = s.queuePolicies(name); err != nil {
				s.writeRequestError(w, err)
				return
			}
		}
	}
	writeJSON(w, 200, settings)
}

func (s *Server) readPolicies(ctx context.Context) (*operator.Grant, []policyRow, []string, error) {
	rows := []policyRow{}
	if s.opts.Hosts == nil {
		if s.opts.Policies == nil {
			return nil, rows, nil, nil
		}
		current, policies, err := s.opts.Policies.Policies(ctx)
		if err != nil {
			return nil, nil, nil, &agentprotocol.Error{Kind: "wyrwood-unavailable", Message: err.Error()}
		}
		current.Agents = append([]string{}, current.Agents...)
		current.Policies = append([]string{}, current.Policies...)
		current.Actions = append([]operator.Action{}, current.Actions...)
		for _, p := range policies {
			rows = append(rows, policyRow{Name: p.Name, ValueNames: append([]string{}, p.ValueNames...), InGrant: true})
		}
		return &current, rows, nil, nil
	}
	var grant *operator.Grant
	hosts := []string{}
	listed := map[string][]string{}
	covered := map[string][]string{}
	for _, host := range s.opts.Hosts.Hosts() {
		result, err := controller.Ask(ctx, s.opts.Hosts, host, agentprotocol.Policies{})
		if errors.Is(err, controller.ErrOffline) {
			continue
		}
		if err != nil {
			return nil, nil, nil, err
		}
		hosts = append(hosts, host)
		if result.Grant != nil {
			if grant == nil {
				grant = &operator.Grant{Agents: []string{}, Policies: []string{}, Actions: []operator.Action{}}
			}
			grant.Agents = addUnique(grant.Agents, result.Grant.Agents...)
			grant.Policies = addUnique(grant.Policies, result.Grant.Policies...)
			for _, action := range result.Grant.Actions {
				grant.Actions = addUnique(grant.Actions, operator.Action(action))
			}
		}
		for _, p := range result.Policies {
			if listed[p.Name] == nil {
				listed[p.Name] = []string{}
			}
			listed[p.Name] = addUnique(listed[p.Name], p.ValueNames...)
			covered[p.Name] = append(covered[p.Name], host)
		}
	}
	for name, values := range listed {
		missing := []string{}
		for _, host := range hosts {
			if !slices.Contains(covered[name], host) {
				missing = append(missing, host)
			}
		}
		rows = append(rows, policyRow{Name: name, ValueNames: values, InGrant: true, NotGrantedOn: &missing})
	}
	return grant, rows, hosts, nil
}

func addUnique[T comparable](values []T, additions ...T) []T {
	for _, value := range additions {
		if !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	return values
}
