package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/wyrwood/operator"
)

type policyFixture struct {
	calls    int
	fail     error
	policies []operator.Policy
}

func (f *policyFixture) Policies(context.Context) (operator.Grant, []operator.Policy, error) {
	f.calls++
	return operator.Grant{Agents: []string{"host"}, Policies: []string{"*"}, Actions: []operator.Action{operator.ActionRead}}, f.policies, f.fail
}
func policyCall(s *Server, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRecorder()
	s.ServeHTTP(r, httptest.NewRequest(method, path, strings.NewReader(body)))
	return r
}

func TestPolicyHTTPReadsTheGrantAfreshAndShowsLostPolicies(t *testing.T) {
	f := newFixture(t, nil)
	source := &policyFixture{policies: []operator.Policy{{Name: "one", ValueNames: []string{"identity"}}, {Name: "two"}}}
	f.usePolicies(t, source)
	response := policyCall(f.server, "PUT", "/api/policies/settings", `{"required":["one"],"groups":[{"name":"SSH","mode":"multi","policies":["two"]}],"revision":0}`)
	if response.Code != 200 {
		t.Fatal(response.Code, response.Body.String())
	}
	response = policyCall(f.server, "GET", "/api/workspaces", "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"policies":["one"]`) || !strings.Contains(response.Body.String(), `"needsChoice":["SSH"]`) {
		t.Fatal(response.Body.String())
	}
	source.policies = []operator.Policy{{Name: "two"}}
	response = policyCall(f.server, "GET", "/api/policies", "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"name":"one","valueNames":[],"inGrant":false`) {
		t.Fatal(response.Body.String())
	}
	// A previously assigned policy outside the grant can be retained or removed.
	response = policyCall(f.server, "PUT", "/api/policies/settings", `{"required":["one"],"groups":[],"revision":1}`)
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	if source.calls != 3 {
		t.Fatalf("grant read %d times, want 3", source.calls)
	}
	// The first settings changed the selection of each workspace, and the second none.
	if !await(func() bool { return len(f.manager.List()) >= 3 }) {
		t.Fatal("settings did not start applying to all three workspaces")
	}
	f.settle(t)
	if applied := f.manager.List(); len(applied) != 3 || slices.ContainsFunc(applied, func(j jobs.Snapshot) bool { return j.Operation != agentprotocol.OperationApplyPolicies }) {
		t.Fatalf("settings started %+v", applied)
	}
}

func TestPolicyHTTPUnavailableAndRefusals(t *testing.T) {
	f := newFixture(t, nil)
	response := policyCall(f.server, "GET", "/api/policies", "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"grant":null`) {
		t.Fatal(response.Body.String())
	}
	response = policyCall(f.server, "PUT", "/api/policies/settings", `{"required":[],"groups":[],"revision":0}`)
	assertRefusal(t, response.Code, response.Body.Bytes(), 409, "provisioning-unavailable", "", "Configure provisioning.wyrwood before changing policy settings.")
	source := &policyFixture{policies: []operator.Policy{{Name: "one"}}}
	f.usePolicies(t, source)
	for _, tc := range []struct {
		body, kind, message string
		status              int
	}{
		{`{"required":["missing","outside"],"groups":[],"revision":0}`, "policy-outside-grant", "Policies outside the operator key's grant or missing in Wyrwood: missing, outside", 422},
		{`{"required":[],"groups":[{"name":"SSH","mode":"other","policies":["one"]}],"revision":0}`, "invalid-settings", `Group "SSH" has unknown mode "other"; choose single or multi.`, 422},
		{`{"required":[],"groups":[{"id":0,"name":"SSH","mode":"single","policies":["one"]}],"revision":0}`, "invalid-settings", "A group id must name an existing group; omit id for a new group.", 422},
		{`{"required":[],"groups":[{"id":8,"name":"SSH","mode":"single","policies":["one"]}],"revision":0}`, "invalid-settings", `Group "SSH" has unknown or repeated id 8.`, 422},
		{`{"required":[""],"groups":[],"revision":0}`, "invalid-settings", "A policy name must not be empty.", 422},
		{`{"required":["one"],"groups":[{"name":"SSH","mode":"single","policies":["one"]}],"revision":0}`, "invalid-settings", `Policy "one" occurs in both required policies and group "SSH"; a policy is required, in one group, or neither.`, 422},
		{`{"required":[],"groups":[{"name":"","mode":"single","policies":["one"]}],"revision":0}`, "invalid-settings", "A group name must be one line of 1 to 100 characters.", 422},
		{`{"required":[],"groups":[{"name":"SSH","mode":"single","policies":["one"]},{"name":"SSH","mode":"multi","policies":["one"]}],"revision":0}`, "invalid-settings", `Two groups have the name "SSH"; group names must be unique.`, 422},
		{`{"required":[],"groups":[{"name":"SSH","mode":"single","policies":[]}],"revision":0}`, "invalid-settings", `Group "SSH" has no policy; each group needs at least one.`, 422},
		{`{"required":[],"groups":[],"revision":1}`, "settings-changed", "Policy settings changed. Reload them and try again.", 409},
		{`{"required":[],"groups":[]}`, "invalid-request", "Send required, groups and a non-negative revision in one JSON document.", 400},
		{`{"required":[],"groups":[],"revision":0} {}`, "invalid-request", "Send required, groups and a non-negative revision in one JSON document.", 400},
		{`{"extra":1}`, "invalid-request", `json: unknown field "extra"`, 400},
	} {
		response = policyCall(f.server, "PUT", "/api/policies/settings", tc.body)
		assertRefusal(t, response.Code, response.Body.Bytes(), tc.status, tc.kind, "", tc.message)
	}
	source.fail = errors.New("controller unavailable")
	assertUnreadable := func(message string) {
		t.Helper()
		for _, method := range []string{"GET", "PUT"} {
			path := "/api/policies"
			if method == "PUT" {
				path += "/settings"
			}
			response := policyCall(f.server, method, path, `{"required":[],"groups":[],"revision":0}`)
			assertRefusal(t, response.Code, response.Body.Bytes(), 503, "wyrwood-unavailable", "", message)
		}
	}
	assertUnreadable("controller unavailable")
	if err := f.data.AddHost(t.Context(), "away"); err != nil {
		t.Fatal(err)
	}
	assertUnreadable("Could not read the Wyrwood grant and policies on local.")
	if len(f.manager.List()) != 0 {
		t.Fatal("refused settings started a job")
	}
}

func TestWorkspacePoliciesIncludeEmptySelection(t *testing.T) {
	f := newFixture(t, nil)
	r := policyCall(f.server, "GET", "/api/workspaces", "")
	var body struct {
		Workspaces []struct {
			Policies    []string `json:"policies"`
			NeedsChoice []string `json:"needsChoice"`
		}
	}
	if err := json.Unmarshal(r.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, row := range body.Workspaces {
		if row.Policies == nil || row.NeedsChoice == nil {
			t.Fatal("missing empty lists")
		}
	}
}

func TestPolicyHTTPExposesOutsideSelectionEvenAfterSettingsRemoval(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	if _, err := f.data.SavePolicySettings(ctx, store.PolicySettings{Required: []string{"lost"}}, []string{"lost"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.SavePolicySettings(ctx, store.PolicySettings{Revision: 1}, nil); err != nil {
		t.Fatal(err)
	}
	f.usePolicies(t, &policyFixture{})
	r := policyCall(f.server, "GET", "/api/policies", "")
	if !strings.Contains(r.Body.String(), `"name":"lost","valueNames":[],"inGrant":false`) {
		t.Fatal(r.Body.String())
	}
}
