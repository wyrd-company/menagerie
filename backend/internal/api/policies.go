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
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/wyrwood/operator"
)

type policyRow struct {
	Name         string   `json:"name"`
	ValueNames   []string `json:"valueNames"`
	InGrant      bool     `json:"inGrant"`
	NotGrantedOn []string `json:"notGrantedOn"`
}

func (s *Server) listPolicies(w http.ResponseWriter, r *http.Request) {
	read, err := s.readPolicies(r.Context())
	if err != nil {
		writeHostError(w, err)
		return
	}
	settings, selections, err := s.opts.Data.Policies(r.Context())
	if err != nil {
		writeError(w, 500, apiError{Kind: "internal-error", Message: err.Error()})
		return
	}
	policies := read.policies
	names := settings.Names()
	for _, selection := range selections {
		names = append(names, selection.Policies...)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	for _, name := range names {
		if !slices.ContainsFunc(policies, func(p policyRow) bool { return p.Name == name }) {
			row := policyRow{Name: name, ValueNames: []string{}}
			row.NotGrantedOn = read.hosts
			policies = append(policies, row)
		}
	}
	slices.SortFunc(policies, func(a, b policyRow) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, 200, struct {
		Grant         *operator.Grant      `json:"grant"`
		Policies      []policyRow          `json:"policies"`
		Settings      store.PolicySettings `json:"settings"`
		UnavailableOn []string             `json:"unavailableOn"`
	}{read.grant, policies, settings, read.unavailable})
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
	read, err := s.readPolicies(r.Context())
	if err != nil {
		writeHostError(w, err)
		return
	}
	if len(read.hosts) == 0 {
		writeHostError(w, controller.ErrOffline)
		return
	}
	if read.grant == nil && len(read.unavailable) == 0 {
		s.writeRequestError(w, s.withoutWyrwood(r.Context(), "changing policy settings", read.hosts...))
		return
	}
	allowed := make([]string, 0, len(read.policies))
	for _, p := range read.policies {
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
	settings, changed, err := s.opts.Data.SavePolicySettingsWithChanges(r.Context(), store.PolicySettings{Required: *request.Required, Groups: groups, Revision: *request.Revision}, allowed)
	if err != nil {
		var refusal *store.PolicyError
		if errors.As(err, &refusal) {
			if refusal.Kind == "policy-outside-grant" && len(read.unavailable) != 0 {
				writeHostError(w, unreadablePolicies(read.unavailable))
				return
			}
			status := 422
			if refusal.Kind == "settings-changed" {
				status = 409
			}
			writeError(w, status, apiError{Kind: refusal.Kind, Message: refusal.Message})
			return
		}
		s.writeRequestError(w, err)
		return
	}
	for _, name := range changed {
		s.opts.Hosts.QueuePolicies(name)
	}
	writeJSON(w, 200, settings)
}

type policyRead struct {
	grant       *operator.Grant
	policies    []policyRow
	hosts       []string
	unavailable []string
}

// policyReplyWait bounds the whole host call, including Wyrwood's connection setup
// and both requests. Their separate timeouts can add up to more than this budget.
const policyReplyWait = 61 * time.Second

func unreadablePolicies(hosts []string) error {
	return &agentprotocol.Error{Kind: "wyrwood-unavailable", Message: "Could not read the Wyrwood grant and policies on " + strings.Join(hosts, ", ") + "."}
}

func (s *Server) readPolicies(ctx context.Context) (policyRead, error) {
	read := policyRead{policies: []policyRow{}, hosts: []string{}, unavailable: []string{}}
	listed := map[string][]string{}
	covered := map[string][]string{}
	var firstFailure error
	for _, answer := range hostAnswers(s.opts.Hosts.Hosts(), func(host string) (controller.HostReply[agentprotocol.PoliciesResult], error) {
		bounded, cancel := context.WithTimeout(ctx, policyReplyWait)
		defer cancel()
		return controller.ReadHost(bounded, s.opts.Hosts, host, agentprotocol.Policies{})
	}) {
		host, reply, err := answer.host, answer.result, answer.err
		if err == nil && !reply.Current(s.opts.Hosts) {
			err = controller.ErrOffline
		}
		if err != nil {
			read.unavailable = append(read.unavailable, host)
			if !errors.Is(err, controller.ErrOffline) && firstFailure == nil {
				firstFailure = err
			}
			continue
		}
		read.hosts = append(read.hosts, host)
		reply.Rely(ctx)
		result := reply.Result
		if result.Grant != nil {
			if read.grant == nil {
				read.grant = &operator.Grant{Agents: []string{}, Policies: []string{}, Actions: []operator.Action{}}
			}
			read.grant.Agents = addUnique(read.grant.Agents, result.Grant.Agents...)
			read.grant.Policies = addUnique(read.grant.Policies, result.Grant.Policies...)
			for _, action := range result.Grant.Actions {
				read.grant.Actions = addUnique(read.grant.Actions, operator.Action(action))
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
	if err := ctx.Err(); err != nil {
		return read, err
	}
	if len(read.hosts) == 0 {
		var approved []string
		if err := s.opts.Data.Update(ctx, func(tx *store.Tx) (err error) { approved, err = tx.Hosts(); return err }); err != nil {
			return read, err
		}
		if firstFailure != nil {
			if len(approved) == 1 && slices.Equal(approved, read.unavailable) && !errors.Is(firstFailure, context.DeadlineExceeded) {
				return read, firstFailure
			}
			return read, unreadablePolicies(read.unavailable)
		}
		if len(approved) == 1 {
			return read, controller.ErrOffline
		}
	}
	for name, values := range listed {
		missing := []string{}
		for _, host := range read.hosts {
			if !slices.Contains(covered[name], host) {
				missing = append(missing, host)
			}
		}
		read.policies = append(read.policies, policyRow{Name: name, ValueNames: values, InGrant: true, NotGrantedOn: missing})
	}
	return read, nil
}

func addUnique[T comparable](values []T, additions ...T) []T {
	for _, value := range additions {
		if !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	return values
}
