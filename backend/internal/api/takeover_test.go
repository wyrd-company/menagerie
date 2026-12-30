package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// hostSchema is the definition of a host of the list, whole.
func hostSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	raw, err := os.ReadFile("../../../docs/specifications/workspace-api.openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	// The validator takes what a JSON decoder gives.
	if raw, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if doc, err = jsonschema.UnmarshalJSON(strings.NewReader(string(raw))); err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource("openapi.json", doc); err != nil {
		t.Fatal(err)
	}
	schema, err := c.Compile("openapi.json#/components/schemas/Host")
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

// offering is the agent of an install that hands something over, on a host of its own.
type offering struct {
	*testing.T
	f        *fixture
	host     string
	offer    agentprotocol.TakeOver
	answered chan agentprotocol.TakeOverResult
	offers   agentprotocol.CredentialsResult
}

func (o *offering) connects() {
	o.Helper()
	if err := o.f.data.AddHost(o.Context(), o.host); err != nil {
		o.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	o.answered = make(chan agentprotocol.TakeOverResult, 1)
	go func() {
		defer close(done)
		agentsession.Run(ctx, agentsession.AgentOptions{
			Dial: o.f.server.opts.Hosts.Pipe(o.host),
			Hello: func() agentprotocol.Hello {
				return agentprotocol.Hello{At: time.Now(), ProcessID: strings.Repeat("a", 32), Takeover: &o.offer.OfferID,
					Host: agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}}
			},
			Handler: agentsession.Handler{
				Started: func(ctx context.Context, s *agentsession.Session) {
					if out, err := agentsession.Call(ctx, s, o.offer); err == nil {
						o.answered <- out
					}
				},
				Answer: func(_ context.Context, _ *agentsession.Session, params agentprotocol.Params) (agentprotocol.Result, error) {
					switch p := params.(type) {
					case agentprotocol.Assign:
						return agentprotocol.AssignResult{Revision: p.Revision}, nil
					case agentprotocol.Credentials:
						return o.offers, nil
					case agentprotocol.Policies:
						return agentprotocol.PoliciesResult{}, nil
					}
					return nil, errors.New("not asked in this test")
				},
			},
		})
	}()
	o.Cleanup(func() { stop(); <-done })
}

// takeover is what the list has of the host, once it is what the test waits for.
func (o *offering) takeover(schema *jsonschema.Schema, is func(map[string]any) bool) string {
	o.Helper()
	var got string
	if !await(func() bool {
		resp, body := o.f.do(o.T, http.MethodGet, "/api/hosts", "")
		if resp.StatusCode != http.StatusOK {
			o.Fatalf("%d %s", resp.StatusCode, body)
		}
		for _, raw := range decode[struct{ Hosts []json.RawMessage }](o.T, body).Hosts {
			host, err := jsonschema.UnmarshalJSON(strings.NewReader(string(raw)))
			if err != nil {
				o.Fatal(err)
			}
			if err := schema.Validate(host); err != nil {
				o.Errorf("%s is not a host by the definition: %v", raw, err)
			}
			of := decode[struct {
				Name     string
				Takeover json.RawMessage
			}](o.T, raw)
			var takeover map[string]any
			if of.Name != o.host || json.Unmarshal(of.Takeover, &takeover) != nil || takeover == nil {
				continue
			}
			if got = string(of.Takeover); is(takeover) {
				return true
			}
		}
		return false
	}) {
		o.Fatalf("the host has the takeover %s", got)
	}
	return got
}

// TestATakeoverIsShownAndConfirmedThroughTheAPI follows an install that joins from its offer to its
// report: what it waits for, each refusal of a confirmation, and what a manager cannot do with its
// host until then. Each host of the list is as the definition says.
func TestATakeoverIsShownAndConfirmedThroughTheAPI(t *testing.T) {
	f, schema := newFixture(t, nil), hostSchema(t)
	f.register(t)
	f.look(t)
	app := func(name string) *agentprotocol.Credential { return &agentprotocol.Credential{GitHubApp: name} }
	kit := "github.com/example-org/sample"
	bring := func(name string, id string) agentprotocol.OfferedWorkspace {
		return agentprotocol.OfferedWorkspace{Assignment: agentprotocol.Assignment{Workspace: name, WorkspaceID: strings.Repeat(id, 32), Role: agentprotocol.RoleActive, SelectionImported: true}, TemplateSource: &kit}
	}
	o := &offering{T: t, f: f, host: "office", offer: agentprotocol.TakeOver{OfferID: strings.Repeat("c", 32),
		Templates:          []agentprotocol.OfferedTemplate{{Source: kit, Address: "gh:example-org/sample", Name: "Kit", Credential: app("office"), CurrentVersion: "0.9.0", CurrentTag: "0.9.0"}},
		BackupRepositories: []agentprotocol.OfferedBackupRepository{{ID: "office", Name: "Office backups", URL: "https://github.com/example-org/office.git", Credential: app("office")}},
		PolicySettings:     json.RawMessage(`{"required":["office"],"groups":[],"revision":2}`),
		Workspaces:         []agentprotocol.OfferedWorkspace{bring("alpha", "1"), bring("billing", "2")}},
		offers: agentprotocol.CredentialsResult{GitHubApps: []agentprotocol.GitHubAppChoice{{Name: "office", Server: "https://github.com"}}}}
	o.connects()

	waits := o.takeover(schema, func(of map[string]any) bool {
		return of["state"] == "waiting" && len(of["lacksCredentials"].([]any)) > 0
	})
	if want := `{"state":"waiting","offerId":"cccccccccccccccccccccccccccccccc","brings":{"workspaces":["alpha","billing"],"templates":["Kit"],"backupRepositories":["Office backups"],"policySettings":true},` +
		`"nameTaken":[{"name":"alpha","host":"local"}],"confirmed":false,"lacksCredentials":[{"kind":"template","name":"Sample","credential":{"githubApp":"example-org"}}],"problem":null}`; waits != want {
		t.Errorf("the takeover is\n%s\nnot\n%s", waits, want)
	}
	// The lists that a manager chooses from count the host as any that is connected: who offers which
	// credential, which registrations it cannot use, and which policies it cannot grant. They say
	// what has to change for the offer to go on.
	if err := f.data.Update(t.Context(), func(tx *store.Tx) error { return tx.SetCreateSelection("alpha", []string{"base"}, []string{"base"}) }); err != nil {
		t.Fatal(err)
	}
	listed := func(unusable ...string) {
		t.Helper()
		var offered struct {
			GitHubApps []struct {
				Name  string
				Hosts []string
			}
			UnavailableOn []string
		}
		var templates struct {
			Templates []struct{ UnusableOn []string }
		}
		var policies struct {
			Policies []struct {
				Name         string
				NotGrantedOn []string
			}
			UnavailableOn []string
		}
		for path, into := range map[string]any{"/api/credentials": &offered, "/api/templates": &templates, "/api/policies": &policies} {
			if resp, body := f.do(t, http.MethodGet, path, ""); resp.StatusCode != 200 || json.Unmarshal(body, into) != nil {
				t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
			}
		}
		of := map[string][]string{}
		for _, a := range offered.GitHubApps {
			of[a.Name] = a.Hosts
		}
		if !slices.Equal(of["office"], []string{"office"}) || !slices.Equal(of["example-org"], []string{"local"}) || len(offered.UnavailableOn) != 0 {
			t.Errorf("the hosts offer %+v", offered)
		}
		if len(templates.Templates) != 1 || !slices.Equal(templates.Templates[0].UnusableOn, unusable) {
			t.Errorf("the templates are %+v, not unusable on %v", templates.Templates, unusable)
		}
		if len(policies.Policies) != 1 || !slices.Equal(policies.Policies[0].NotGrantedOn, []string{"local", "office"}) || len(policies.UnavailableOn) != 0 {
			t.Errorf("the policies are %+v", policies)
		}
	}
	listed("office")
	refused := func(method, path, body string, status int, kind, message string) {
		t.Helper()
		resp, got := f.do(t, method, path, body)
		assertRefusal(t, resp.StatusCode, got, status, kind, "", message)
	}
	const joining = "host office was a Menagerie of its own, and what it had has not been taken over yet; the list of hosts says what that waits for"
	refused(http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"fresh","templateId":"sample","host":"office"}`, 409, "takeover-waiting", joining)
	if exists, err := f.data.Exists(t.Context(), "fresh"); err != nil || exists {
		t.Errorf("the refused create keeps its name: %t, %v", exists, err)
	}

	const confirm = "/api/hosts/office/takeover"
	offer := o.offer.OfferID
	for _, body := range []string{``, `{}`, `{"offerId":"` + offer + `"}`, `{"nameTaken":[]}`, `{"offerId":"","nameTaken":[]}`, `{"offerId":"` + offer + `","nameTaken":["alpha"],"more":1}`, `{"offerId":"` + offer + `","nameTaken":["alpha"]}{}`} {
		if resp, got := f.do(t, http.MethodPost, confirm, body); resp.StatusCode != 400 || !strings.Contains(string(got), `"invalid-request"`) {
			t.Errorf("%s: %d %s", body, resp.StatusCode, got)
		}
	}
	refused(http.MethodPost, "/api/hosts/nobody/takeover", `{"offerId":"`+offer+`","nameTaken":["alpha"]}`, 404, "unknown-host", "no approved host has this name")
	refused(http.MethodPost, confirm, `{"offerId":"another","nameTaken":["alpha"]}`, 404, "unknown-offer", "this host does not make this offer")
	refused(http.MethodPost, "/api/hosts/local/takeover", `{"offerId":"`+offer+`","nameTaken":["alpha"]}`, 404, "unknown-offer", "this host does not make this offer")
	refused(http.MethodPost, confirm, `{"offerId":"`+offer+`","nameTaken":[]}`, 409, "takeover-changed", "more names belong to workspaces of other hosts by now: alpha (on host local); read the list of hosts again")

	accepted := func() {
		t.Helper()
		if resp, got := f.do(t, http.MethodPost, confirm, `{"offerId":"`+offer+`","nameTaken":["alpha","gone since"]}`); resp.StatusCode != 204 || len(got) != 0 {
			t.Errorf("%d %s", resp.StatusCode, got)
		}
	}
	accepted()
	o.takeover(schema, func(of map[string]any) bool { return of["state"] == "waiting" && of["confirmed"] == true })
	// A manager gives the template a credential that this host offers.
	if _, err := f.data.SetTemplateCredential(t.Context(), "sample", store.Credential{App: "office"}, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	done := o.takeover(schema, func(of map[string]any) bool { return of["state"] == "done" })
	listed("local")
	at := decode[struct{ At time.Time }](t, []byte(done)).At
	if want := `{"state":"done","offerId":"cccccccccccccccccccccccccccccccc","at":"` + at.Format(time.RFC3339Nano) + `","workspaces":["billing"],"replaced":[],"unfinishedCreates":[],"templates":[],"backupRepositories":["Office backups"],"policySettings":false,` +
		`"nameTaken":[{"name":"alpha","host":"local"}],"kept":[{"kind":"policy-settings","name":"Policy settings","message":"The policy settings stay as they were here, because other hosts have workspaces here. This host had the required policies office."},` +
		`{"kind":"template","name":"Sample","message":"Its current version stays 1.0.0. This host had 0.9.0. Its hooks run in runner:sample. On this host they ran in the default runner image. It keeps its name. This host called it Kit."}]}`; done != want || time.Since(at) > time.Minute {
		t.Errorf("the takeover is\n%s\nnot\n%s", done, want)
	}
	if got := <-o.answered; strings.Join(got.Workspaces, " ") != "billing" || strings.Join(got.NameTaken, " ") != "alpha" || len(got.Kept) != 2 {
		t.Errorf("the agent hears %+v", got)
	}
	// Who sends the confirmation again gets the same answer.
	accepted()
}

// TestAFolderOfATakenNameIsRemovedThroughTheAPI removes a folder of this host whose name a
// workspace of another host has. It is a job of its own, and none of the workspace.
func TestAFolderOfATakenNameIsRemovedThroughTheAPI(t *testing.T) {
	f := newFixture(t, nil)
	commands, release := make(chan agentprotocol.StartJob, 1), make(chan struct{})
	f.operations[agentprotocol.OperationRemoveCopy] = func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
		commands <- command
		return func(context.Context, *jobs.Run) error { <-release; return nil }, nil
	}
	f.look(t)
	refused := func(body string, status int, kind, message string) {
		t.Helper()
		resp, got := f.do(t, http.MethodPost, "/api/jobs", body)
		assertRefusal(t, resp.StatusCode, got, status, kind, "", message)
	}
	const none = "host local has no folder alpha that a move left, or whose name a workspace on another host has"
	refused(`{"operation":"remove-copy","workspace":"alpha"}`, 400, "invalid-request", "host is required: name the host that has the folder")
	refused(`{"operation":"remove-copy","workspace":"alpha","host":"nobody"}`, 404, "unknown-host", `no approved host is called "nobody"`)
	refused(`{"operation":"remove-copy","workspace":"alpha","host":"local"}`, 404, "unknown-copy", none)
	refused(`{"operation":"remove-copy","workspace":"nothing","host":"local"}`, 404, "unknown-copy", strings.Replace(none, "alpha", "nothing", 1))
	f.moves(t, "alpha", "site-b")
	// The other host has the workspace and no folder of the name that is another's.
	refused(`{"operation":"remove-copy","workspace":"alpha","host":"site-b"}`, 503, "host-offline", "the host is not connected")

	resp, body := f.do(t, http.MethodPost, "/api/jobs", `{"operation":"remove-copy","workspace":"alpha","host":"local"}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	command, id := <-commands, decode[jobs.Snapshot](t, body).JobID
	if err := f.data.Update(t.Context(), func(tx *store.Tx) error {
		holder, err := tx.WorkspaceID("alpha")
		if command.JobID != id || command.Assignment.WorkspaceID != holder || command.Assignment.Role != agentprotocol.RoleOldCopy {
			t.Errorf("the host is told %+v of job %s, whose name %s has", command, id, holder)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if job, ok := f.server.opts.Hosts.Active("site-b", "alpha"); ok {
		t.Errorf("the workspace of the other host has the job %+v", job)
	}
	if resp, body := f.do(t, http.MethodGet, "/api/jobs/"+id, ""); resp.StatusCode != 200 || !strings.Contains(string(body), `"state":"running"`) || !strings.Contains(string(body), `"host":"local"`) {
		t.Errorf("the job is %d %s", resp.StatusCode, body)
	}
	close(release)
	f.settle(t)
}
