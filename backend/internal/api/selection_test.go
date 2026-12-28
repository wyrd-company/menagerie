package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/wyrwood/operator"
)

// selectionApplication applies the policies of a workspace's folder.
type selectionApplication struct{ applied chan string }

func (a *selectionApplication) ApplyPolicies(folder string) error {
	if a.applied != nil {
		a.applied <- folder
	}
	return nil
}

// TestASelectionIsEditedOnceItIsImported edits a selection that the workspace's binding still
// has, while Wyrwood does not answer the agent and after it has.
func TestASelectionIsEditedOnceItIsImported(t *testing.T) {
	f := newFixture(t, nil)
	f.binding = func(context.Context, string) (agentprotocol.Binding, error) {
		return agentprotocol.Binding{}, errors.New("controller unavailable")
	}
	f.usePolicies(t, &policyFixture{policies: []operator.Policy{{Name: "one"}, {Name: "two"}}})
	if err := f.data.Update(t.Context(), func(tx *store.Tx) error { return tx.LackSelection("alpha") }); err != nil {
		t.Fatal(err)
	}
	f.look(t)
	before, err := f.data.Selection(t.Context(), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"policies":["two"],"revision":%d}`, before.Revision)
	response := policyCall(f.server, "PUT", "/api/workspaces/alpha/policies", body)
	assertRefusal(t, response.Code, response.Body.Bytes(), 503, "wyrwood-unavailable", "", "The workspace's policy selection is still to be imported from Wyrwood. Try again.")
	current, err := f.data.Selection(t.Context(), "alpha")
	if err != nil || current.Revision != before.Revision || current.Imported {
		t.Fatalf("%+v %v", current, err)
	}
	if len(f.manager.List()) != 0 {
		t.Fatal("refused edit started a job")
	}
	f.binding = holds("one")
	f.connectLocal(t)
	f.look(t) // The import follows the inventory of the session.
	response = policyCall(f.server, "PUT", "/api/workspaces/alpha/policies", body)
	assertRefusal(t, response.Code, response.Body.Bytes(), 409, "selection-changed", "", "The workspace's policies changed. Reload them and try again.")
	current, err = f.data.Selection(t.Context(), "alpha")
	if err != nil || !current.Imported || len(current.Policies) != 1 || current.Policies[0] != "one" {
		t.Fatalf("%+v %v", current, err)
	}
	f.settle(t)
}

func TestSelectionHTTPQueuesAfterBusyJobAndAcceptsLastRemoval(t *testing.T) {
	f := newFixture(t, nil)
	_ = policyCall(f.server, "GET", "/api/workspaces", "")
	f.usePolicies(t, &policyFixture{policies: []operator.Policy{{Name: "one"}}})
	app := &selectionApplication{applied: make(chan string, 1)}
	f.application = app
	before, err := f.data.Selection(context.Background(), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	added, err := f.data.SaveSelection(context.Background(), "alpha", []string{"one"}, before.Revision, []string{"one"})
	if err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	defer func() {
		select {
		case <-hold:
		default:
			close(hold)
		}
	}()
	if _, err = f.manager.Start("alpha", "start", func(context.Context, *jobs.Run) error { <-hold; return nil }); err != nil {
		t.Fatal(err)
	}
	response := policyCall(f.server, "PUT", "/api/workspaces/alpha/policies", fmt.Sprintf(`{"policies":[],"revision":%d}`, added.Revision))
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"jobId":null`) {
		t.Fatalf("%d %s", response.Code, response.Body.String())
	}
	close(hold)
	select {
	case <-app.applied:
	case <-time.After(10 * time.Second):
		t.Fatal("policy edit was not applied after the active job")
	}
	current, err := f.data.Selection(context.Background(), "alpha")
	if err != nil || len(current.Policies) != 0 || current.Revision != added.Revision+1 {
		t.Fatalf("%+v %v", current, err)
	}
}

func TestCreatePolicyRefusalsHappenBeforeAJob(t *testing.T) {
	f := newFixture(t, nil)
	f.operations[agentprotocol.OperationCreate] = func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
		return func(context.Context, *jobs.Run) error { return nil }, nil
	}
	source := &policyFixture{policies: []operator.Policy{{Name: "one"}, {Name: "two"}}}
	f.usePolicies(t, source)
	_, err := f.data.SavePolicySettings(context.Background(), store.PolicySettings{Groups: []store.PolicyGroup{{Name: "SSH", Mode: "single", Policies: []string{"one", "two"}}}}, []string{"one", "two"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		policies, kind string
		status         int
	}{{`[]`, "policy-choice-required", 422}, {`["one","two"]`, "policy-choice-required", 422}, {`["outside"]`, "policy-outside-grant", 422}, {`["one","one"]`, "invalid-request", 400}} {
		response := policyCall(f.server, "POST", "/api/jobs", `{"operation":"create","workspace":"new","policies":`+tc.policies+`}`)
		if response.Code != tc.status || !strings.Contains(response.Body.String(), tc.kind) {
			t.Fatalf("%d %s", response.Code, response.Body.String())
		}
	}
	source.fail = errors.New("unavailable")
	if response := policyCall(f.server, "POST", "/api/jobs", `{"operation":"create","workspace":"new","policies":["one"]}`); response.Code != 503 || !strings.Contains(response.Body.String(), "wyrwood-unavailable") {
		t.Fatal(response.Body.String())
	}
	// The name is refused before what Wyrwood says, and before what is chosen, as long as the host
	// has one, whether it answers or not.
	for _, fail := range []error{errors.New("unavailable"), nil} {
		source.fail = fail
		for _, name := range []string{"Uppercase", "-new", "a.b", strings.Repeat("a", 64)} {
			response := policyCall(f.server, "POST", "/api/jobs", `{"operation":"create","workspace":"`+name+`","policies":["outside"]}`)
			assertRefusal(t, response.Code, response.Body.Bytes(), 400, "invalid-workspace-name", "", "A provisioned workspace name must be 1 to 63 lowercase letters, digits, _ or -, starting with a letter or digit.")
		}
	}
	f.usePolicies(t, nil)
	if response := policyCall(f.server, "POST", "/api/jobs", `{"operation":"create","workspace":"new","policies":["one"]}`); response.Code != 409 || !strings.Contains(response.Body.String(), "provisioning-unavailable") {
		t.Fatal(response.Body.String())
	}
	if len(f.manager.List()) != 0 {
		t.Fatal("refused create started a job")
	}
}
func TestCreateWithNoPoliciesIsAccepted(t *testing.T) {
	f := newFixture(t, nil)
	f.usePolicies(t, &policyFixture{policies: []operator.Policy{{Name: "one"}}})
	f.operations[agentprotocol.OperationCreate] = func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
		return func(context.Context, *jobs.Run) error { return nil }, nil
	}
	f.register(t)
	if response := policyCall(f.server, "POST", "/api/jobs", `{"operation":"create","workspace":"new","templateId":"sample","policies":[]}`); response.Code != 202 {
		t.Fatalf("%d %s", response.Code, response.Body.String())
	}
	f.settle(t)
}

func TestSelectionHTTPDoesNotRequireListingTheFolderFirst(t *testing.T) {
	f := newFixture(t, nil)
	f.usePolicies(t, &policyFixture{policies: []operator.Policy{{Name: "one"}}})
	response := policyCall(f.server, "PUT", "/api/workspaces/alpha/policies", `{"policies":["one"],"revision":0}`)
	if response.Code != 200 {
		t.Fatalf("%d %s", response.Code, response.Body.String())
	}
	f.settle(t)
	current, err := f.data.Selection(context.Background(), "alpha")
	if err != nil || len(current.Policies) != 1 || current.Policies[0] != "one" {
		t.Fatalf("%+v %v", current, err)
	}
}

// TestStartupRetriesARevisionWhoseLaterBindingAttemptFailed starts the controller with a
// selection that is applied, and with one that a later attempt failed for.
func TestStartupRetriesARevisionWhoseLaterBindingAttemptFailed(t *testing.T) {
	f := newFixture(t, nil)
	before, err := f.data.Selection(t.Context(), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	applies := func() (n int) {
		t.Helper()
		f.stopLocal()
		f.network.Reach(hostController(t, f, nil))
		f.connectLocal(t)
		f.settle(t)
		for _, job := range f.manager.List() {
			if job.Workspace == "alpha" && job.Operation == agentprotocol.OperationApplyPolicies {
				n++
			}
		}
		return n
	}
	if err = f.own.Applied(t.Context(), "alpha", before.Revision); err != nil {
		t.Fatal(err)
	}
	if n := applies(); n != 0 {
		t.Fatal("applied revision was retried")
	}
	if err = f.own.ApplyFailed(t.Context(), "alpha", before.Revision, agentstore.ApplyFailure{Kind: "binding-refused", Message: "choose a policy"}); err != nil {
		t.Fatal(err)
	}
	if n := applies(); n != 1 {
		t.Fatalf("startup tried the failed revision %d times", n)
	}
}

func TestSettingsApplySkipsWorkspacesWithNoFolder(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	_ = policyCall(f.server, "GET", "/api/workspaces", "")
	if err := f.own.HoldName(ctx, "gone", "container-gone", "host", true); err != nil {
		t.Fatal(err)
	}
	f.binding = holds()
	f.usePolicies(t, &policyFixture{policies: []operator.Policy{{Name: "one"}}})
	response := policyCall(f.server, "PUT", "/api/policies/settings", `{"required":["one"],"groups":[],"revision":0}`)
	if response.Code != 200 {
		t.Fatal(response.Code, response.Body.String())
	}
	if !await(func() bool { return len(f.manager.List()) >= 3 }) {
		t.Fatal("settings did not start applying to all three workspaces")
	}
	f.settle(t)
	jobs := f.manager.List()
	if len(jobs) != 3 {
		t.Fatalf("want three folder workspaces only, got %+v", jobs)
	}
	for _, job := range jobs {
		if job.Workspace == "gone" || job.State != "succeeded" || job.Operation != agentprotocol.OperationApplyPolicies {
			t.Fatalf("unnecessary or failed apply: %+v", job)
		}
	}
	gone, err := f.data.Selection(ctx, "gone")
	if err != nil || len(gone.Policies) != 1 || gone.Policies[0] != "one" {
		t.Fatalf("no-folder selection: %+v %v", gone, err)
	}
}

func TestWorkspacePolicyRefusalEnvelopesThroughSession(t *testing.T) {
	f := newFixture(t, nil)
	const path = "/api/workspaces/alpha/policies"
	const valid = `{"policies":[],"revision":0}`
	r := policyCall(f.server, "PUT", path, valid)
	assertRefusal(t, r.Code, r.Body.Bytes(), 409, "provisioning-unavailable", "", "Configure provisioning.wyrwood before changing workspace policies.")
	f.stopLocal()
	r = policyCall(f.server, "PUT", path, valid)
	assertRefusal(t, r.Code, r.Body.Bytes(), 503, "host-offline", "", "the host is not connected")
	source := &policyFixture{fail: errors.New("Wyrwood did not answer"), policies: []operator.Policy{{Name: "one"}, {Name: "two"}}}
	f.usePolicies(t, source)
	r = policyCall(f.server, "PUT", path, valid)
	assertRefusal(t, r.Code, r.Body.Bytes(), 503, "wyrwood-unavailable", "", "Wyrwood did not answer")
	source.fail = nil
	for _, tc := range []struct {
		workspace, kind, message string
		status                   int
	}{
		{".hidden", "invalid-workspace-name", `invalid workspace name: ".hidden"`, 400},
		{"absent", "workspace-not-found", "workspace not found: absent", 404},
	} {
		r = policyCall(f.server, "PUT", "/api/workspaces/"+tc.workspace+"/policies", valid)
		assertRefusal(t, r.Code, r.Body.Bytes(), tc.status, tc.kind, "", tc.message)
	}
	for _, body := range []string{`{"policies":[]}`, `{"policies":[],"revision":-1}`, `{"policies":["one","one"],"revision":0}`, valid + " {}"} {
		r = policyCall(f.server, "PUT", path, body)
		assertRefusal(t, r.Code, r.Body.Bytes(), 400, "invalid-request", "", "Send unique policies and a non-negative revision in one JSON document.")
	}
	r = policyCall(f.server, "PUT", path, `{"extra":1}`)
	assertRefusal(t, r.Code, r.Body.Bytes(), 400, "invalid-request", "", `json: unknown field "extra"`)
	if r := policyCall(f.server, "GET", "/api/workspaces", ""); r.Code != 200 {
		t.Fatal(r.Code, r.Body.String())
	}
	if _, err := f.data.SavePolicySettings(t.Context(), store.PolicySettings{
		Required: []string{"required"},
		Groups:   []store.PolicyGroup{{Name: "SSH", Mode: "single", Policies: []string{"one", "two"}}},
	}, []string{"one", "two", "required"}); err != nil {
		t.Fatal(err)
	}
	selected, err := f.data.Selection(t.Context(), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	r = policyCall(f.server, "PUT", path, fmt.Sprintf(`{"policies":[],"revision":%d}`, selected.Revision))
	assertRefusal(t, r.Code, r.Body.Bytes(), 422, "policy-required", "", `Policy "required" is required and cannot be removed.`)
	r = policyCall(f.server, "PUT", path, fmt.Sprintf(`{"policies":["required","one"],"revision":%d}`, selected.Revision))
	if r.Code != 200 {
		t.Fatal(r.Code, r.Body.String())
	}
	f.manager.Wait()
	r = policyCall(f.server, "PUT", path, fmt.Sprintf(`{"policies":["required","one","two"],"revision":%d}`, selected.Revision+1))
	assertRefusal(t, r.Code, r.Body.Bytes(), 422, "policy-choice-required", "", `Choose exactly one policy in group "SSH".`)
}
