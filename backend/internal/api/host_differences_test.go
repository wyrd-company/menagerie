package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wyrd-company/wyrwood/operator"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templatecheck"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

func TestAnAwayOnlyHostShowsItsLastWorkspaceReport(t *testing.T) {
	for _, problem := range []string{"root", "docker"} {
		t.Run(problem, func(t *testing.T) {
			f := newFixture(t, nil)
			f.look(t)
			f.stopLocal()
			at := time.Date(2026, 1, 4, 4, 0, 0, 0, time.UTC)
			if err := f.data.Update(t.Context(), func(tx *store.Tx) error {
				report, _, err := tx.Report("local", "alpha")
				if err != nil {
					return err
				}
				report.Silent = problem == "docker"
				root := ""
				if problem == "root" {
					root = "it is away"
				}
				return errors.Join(tx.SetReport("local", "alpha", report), tx.SetRootProblem("local", root), tx.SetReportedAt("local", at))
			}); err != nil {
				t.Fatal(err)
			}
			resp, body := f.do(t, http.MethodGet, "/api/workspaces", "")
			validateOpenAPIResponse(t, "/api/workspaces", body)
			rows := decode[struct{ Workspaces []workspaceRow }](t, body).Workspaces
			if resp.StatusCode != 200 || len(rows) != 3 || rows[0].Name != "alpha" || rows[0].State != "running" || rows[0].Host.Name != "local" ||
				rows[0].Host.Connected || rows[0].Host.ReportedAt == nil || !rows[0].Host.ReportedAt.Equal(at) {
				t.Fatalf("offline workspace list: %d %s", resp.StatusCode, body)
			}
			resp, body = f.do(t, http.MethodPost, "/api/jobs", `{"operation":"stop","workspace":"alpha"}`)
			assertRefusal(t, resp.StatusCode, body, 503, "host-offline", "", "the host is not connected")
			resp, body = f.do(t, http.MethodPut, "/api/workspaces/alpha/policies", `{"policies":[],"revision":0}`)
			assertRefusal(t, resp.StatusCode, body, 503, "host-offline", "", "the host is not connected")
		})
	}
}

func TestCredentialListMergesAnswersWhileAnotherHostIsLost(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil)
	asked, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var wire atomic.Pointer[io.ReadWriteCloser]
	dial := func(ctx context.Context) (io.ReadWriteCloser, error) {
		conn, err := c.Pipe("a-host")(ctx)
		if err == nil {
			wire.Store(&conn)
		}
		return conn, err
	}
	connectHost(t, c, "a-host", agent.HostRequests{Credentials: credentialLookup{readKeys: once(func(ctx context.Context) ([]gitcreds.Key, error) {
		select {
		case <-asked:
			_ = (*wire.Load()).Close()
		case <-release:
		case <-ctx.Done():
		}
		return nil, nil
	})}}, nil, dial, nil)
	shared := gitcreds.Key{Name: "shared", Fingerprint: "SHA256:sample", PublicKey: sampleTemplateKey}
	app := gitcreds.App{Name: "Same-App", Server: "https://git.example.invalid"}
	connectHost(t, c, "b-host", agent.HostRequests{Credentials: credentialLookup{
		offeredCredentials: offeredCredentials{apps: []gitcreds.App{app}},
		readKeys:           once(func(context.Context) ([]gitcreds.Key, error) { close(asked); return []gitcreds.Key{shared}, nil }),
	}}, nil, nil, nil)
	app.Name = strings.ToLower(app.Name)
	connectHost(t, c, "c-host", agent.HostRequests{Credentials: offeredCredentials{apps: []gitcreds.App{app}, keys: []gitcreds.Key{shared}}}, nil, nil, nil)
	connectHost(t, c, "z-host", agent.HostRequests{Credentials: credentialLookup{readKeys: func(context.Context) ([]gitcreds.Key, error) {
		return nil, errors.New("the key list failed")
	}}}, nil, nil, nil)

	resp, body := f.do(t, http.MethodGet, "/api/credentials", "")
	validateOpenAPIResponse(t, "/api/credentials", body)
	type offer struct {
		Name  string
		Hosts []string
	}
	list := decode[struct {
		GitHubApps, SSHKeys []offer
		SSHAgent            *string
		UnavailableOn       []string
	}](t, body)
	want := []string{"b-host", "c-host"}
	if resp.StatusCode != 200 || len(list.GitHubApps) != 1 || list.GitHubApps[0].Name != "Same-App" || !slices.Equal(list.GitHubApps[0].Hosts, want) ||
		len(list.SSHKeys) != 1 || list.SSHKeys[0].Name != "shared" || !slices.Equal(list.SSHKeys[0].Hosts, want) || list.SSHAgent != nil ||
		!slices.Equal(list.UnavailableOn, []string{"a-host"}) || slices.Contains(c.Hosts(), "a-host") {
		t.Fatalf("merged answers: %d %s, connected hosts %v", resp.StatusCode, body, c.Hosts())
	}
}

func TestPoliciesUseAvailableGrantsAndNameFailedHosts(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil)
	grant := func(name string, action operator.Action, values ...string) policiesFunc {
		return func(context.Context) (operator.Grant, []operator.Policy, error) {
			return operator.Grant{Agents: []string{name}, Policies: []string{name}, Actions: []operator.Action{action}},
				[]operator.Policy{{Name: "shared", ValueNames: values}}, nil
		}
	}
	connectHost(t, c, "a-host", agent.HostRequests{Policies: grant("alpha", operator.ActionRead, "one")}, nil, nil, nil)
	connectHost(t, c, "b-host", agent.HostRequests{Policies: grant("beta", "bind", "one", "two")}, nil, nil, nil)
	connectHost(t, c, "c-host", agent.HostRequests{}, nil, nil, nil)
	stop := connectHost(t, c, "z-host", agent.HostRequests{Policies: &policyFixture{fail: errors.New("the grant is unreadable")}}, nil, nil, nil)

	put := func(body string) (*http.Response, []byte) {
		return f.do(t, http.MethodPut, "/api/policies/settings", body)
	}
	resp, body := put(`{"required":["shared"],"groups":[],"revision":0}`)
	if resp.StatusCode != 200 {
		t.Fatalf("an answering host covers the required policy: %d %s", resp.StatusCode, body)
	}
	resp, body = put(`{"required":["shared"],"groups":[],"revision":1}`)
	if resp.StatusCode != 200 {
		t.Fatalf("an unchanged policy can be kept: %d %s", resp.StatusCode, body)
	}
	resp, body = put(`{"required":["missing","shared"],"groups":[],"revision":2}`)
	assertRefusal(t, resp.StatusCode, body, 503, "wyrwood-unavailable", "", "Could not read the Wyrwood grant and policies on z-host.")
	settings, _, err := f.data.Policies(t.Context())
	if err != nil || settings.Revision != 2 || !slices.Equal(settings.Required, []string{"shared"}) {
		t.Fatalf("a refused change affected settings: %+v, %v", settings, err)
	}
	resp, body = f.do(t, http.MethodGet, "/api/policies", "")
	validateOpenAPIResponse(t, "/api/policies", body)
	list := decode[struct {
		Grant         *operator.Grant
		Policies      []policyRow
		UnavailableOn []string
	}](t, body)
	wantGrant := &operator.Grant{Agents: []string{"alpha", "beta"}, Policies: []string{"alpha", "beta"}, Actions: []operator.Action{operator.ActionRead, "bind"}}
	wantRows := []policyRow{{Name: "shared", ValueNames: []string{"one", "two"}, InGrant: true, NotGrantedOn: []string{"c-host"}}}
	if resp.StatusCode != 200 || !reflect.DeepEqual(list.Grant, wantGrant) || !reflect.DeepEqual(list.Policies, wantRows) || !slices.Equal(list.UnavailableOn, []string{"z-host"}) {
		t.Fatalf("merged grants: %d %s", resp.StatusCode, body)
	}
	stop()
	resp, body = put(`{"required":["missing","shared"],"groups":[],"revision":2}`)
	assertRefusal(t, resp.StatusCode, body, 422, "policy-outside-grant", "", "Policies outside the operator key's grant or missing in Wyrwood: missing")
}

func TestJobCredentialsUseTheAssignmentAndNeverRefuseAnUnknownKeyList(t *testing.T) {
	f := newFixture(t, nil)
	f.register(t)
	f.look(t)
	f.backsUp(t, "alpha", "backups")
	f.backsUp(t, "beta", "backups")
	if err := f.data.Update(t.Context(), func(tx *store.Tx) error {
		return tx.ReadRecord("alpha", applied.Record{Source: "github.com/example-org/sample"})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.SetBackupRepositoryCredential(t.Context(), "backups", "https://github.com/example-org/backups.git", store.Credential{Key: sampleTemplateKey}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.RegisterBackupRepository(t.Context(), store.BackupRepository{Name: "Other", URL: "git@git.example.test:other.git", Credential: store.Credential{Key: sampleTemplateKey}}); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"create", "upgrade", "commit", "apply-branch", "move-backup"} {
		f.operations[op] = func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
			return func(context.Context, *jobs.Run) error { return nil }, nil
		}
	}
	asks := func(request string, status int, kind string) {
		t.Helper()
		before := len(f.manager.List())
		resp, body := f.do(t, http.MethodPost, "/api/jobs", request)
		if resp.StatusCode != status || kind != "" && decode[errorBody](t, body).Error.Kind != kind {
			t.Fatalf("%s answered %d %s", request, resp.StatusCode, body)
		}
		if status == 409 && len(f.manager.List()) != before {
			t.Fatal("the refused credential started a job")
		}
		f.settle(t)
	}
	f.hostOptions.Credentials = offeredCredentials{}
	f.connectLocal(t)
	const create = `{"operation":"create","workspace":"new","templateId":"sample","backupRepositoryId":"backups"}`
	asks(create, 409, "host-lacks-credential")
	asks(`{"operation":"upgrade","workspace":"alpha"}`, 409, "host-lacks-credential")

	app := gitcreds.App{Name: "EXAMPLE-ORG", Server: "https://github.com"}
	f.hostOptions.Credentials = offeredCredentials{apps: []gitcreds.App{app}}
	f.connectLocal(t)
	for _, request := range []string{create, `{"operation":"commit","workspace":"alpha"}`,
		`{"operation":"apply-branch","workspace":"beta","branch":"main"}`,
		`{"operation":"move-backup","workspace":"beta","backupRepositoryId":"other"}`} {
		asks(request, 409, "host-lacks-credential")
	}
	if exists, err := f.data.Exists(t.Context(), "new"); err != nil || exists {
		t.Fatalf("refused temporary reservation remains: %t, %v", exists, err)
	}
	var reads atomic.Int32
	f.hostOptions.Credentials = credentialLookup{offeredCredentials: offeredCredentials{apps: []gitcreds.App{app}}, readKeys: func(context.Context) ([]gitcreds.Key, error) {
		reads.Add(1)
		return nil, errors.New("the host could not list keys")
	}}
	f.connectLocal(t)
	before := reads.Load()
	asks(create, 202, "")
	if got := reads.Load() - before; got != 1 {
		t.Fatalf("a create asked the SSH agent %d times", got)
	}
}

func TestCatalogsNameOnlyHostsKnownToLackTheirCredential(t *testing.T) {
	f := newFixture(t, nil)
	f.register(t)
	if _, err := f.data.SetBackupRepositoryCredential(t.Context(), "backups", "https://github.com/example-org/backups.git", store.Credential{Key: sampleTemplateKey}); err != nil {
		t.Fatal(err)
	}
	c := hostController(t, f, nil)
	connectHost(t, c, "has-both", agent.HostRequests{Credentials: offeredCredentials{
		apps: []gitcreds.App{{Name: "EXAMPLE-ORG"}},
		keys: []gitcreds.Key{{PublicKey: sampleTemplateKey}},
	}}, nil, nil, nil)
	stop := connectHost(t, c, "has-neither", agent.HostRequests{Credentials: offeredCredentials{}}, nil, nil, nil)
	connectHost(t, c, "cannot-list", agent.HostRequests{Credentials: credentialLookup{
		offeredCredentials: offeredCredentials{apps: []gitcreds.App{{Name: "example-org"}}},
		readKeys:           func(context.Context) ([]gitcreds.Key, error) { return nil, errors.New("keys not readable") },
	}}, nil, nil, nil)
	if err := f.data.AddHost(t.Context(), "no-answer-yet"); err != nil {
		t.Fatal(err)
	}
	check := func(want []string) {
		t.Helper()
		for _, what := range []struct{ path, member string }{
			{"/api/templates", "templates"}, {"/api/backup-repositories", "backupRepositories"},
		} {
			resp, body := f.do(t, http.MethodGet, what.path, "")
			validateOpenAPIResponse(t, what.path, body)
			rows := decode[map[string][]struct{ UnusableOn []string }](t, body)[what.member]
			if resp.StatusCode != 200 || len(rows) != 1 || rows[0].UnusableOn == nil || !slices.Equal(rows[0].UnusableOn, want) {
				t.Fatalf("%s returned %d %s, want unusableOn %v", what.path, resp.StatusCode, body, want)
			}
		}
	}
	check([]string{"has-neither"})
	stop()
	check([]string{"has-neither"})
	if err := c.RemoveHost(t.Context(), "has-neither"); err != nil {
		t.Fatal(err)
	}
	check(nil)
}

func TestACredentialRoundAsksAHostAgainAfterItReconnects(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil)
	first := agentTemplates("1.1.0")
	last := agentTemplates("1.2.0")
	keys := offeredCredentials{keys: []gitcreds.Key{{PublicKey: sampleTemplateKey}}}
	stop := connectHost(t, c, "a-host", agent.HostRequests{Credentials: offeredCredentials{}}, nil, nil, nil)
	connectHost(t, c, "z-host", agent.HostRequests{Credentials: keys, Templates: templatecheck.Checks{Templates: last}}, nil, nil, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	round := c.CredentialRound(ctx, nil)
	check := func(version string) {
		t.Helper()
		checks, err := c.SelectTemplateHost(round, store.Credential{Key: sampleTemplateKey}, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		found, err := checks.ListVersions(round, kitAddress, &templates.Credential{SSHKey: sampleTemplateKey})
		if err != nil || len(found.Versions) != 1 || found.Versions[0].Version != version {
			t.Fatalf("wanted a check finding version %s, got %+v, %v", version, found, err)
		}
	}
	check("1.2.0")
	stop()
	connectHost(t, c, "a-host", agent.HostRequests{Credentials: keys, Templates: templatecheck.Checks{Templates: first}}, nil, nil, nil)
	check("1.1.0")
}

func TestSSHCheckRefusalNamesEveryHostThatCouldNotListKeys(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil)
	for _, host := range []string{"a-host", "z-host"} {
		connectHost(t, c, host, agent.HostRequests{Credentials: credentialLookup{
			readKeys: func(context.Context) ([]gitcreds.Key, error) { return nil, errors.New("unreadable from " + host) },
		}}, nil, nil, nil)
	}
	_, err := c.SelectTemplateHost(t.Context(), store.Credential{Key: sampleTemplateKey}, nil, false)
	var refused *agentprotocol.Error
	const want = "host a-host listed no SSH keys: unreadable from a-host; try again. host z-host listed no SSH keys: unreadable from z-host; try again"
	if !errors.As(err, &refused) || refused.Kind != "host-unavailable" || refused.Message != want {
		t.Fatalf("check refused with %v", err)
	}
}

func TestCredentialListDropsAnEarlierAnswerWhenItsSessionEnds(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil)
	stop := connectHost(t, c, "a-host", agent.HostRequests{Credentials: credentialLookup{readKeys: once(func(context.Context) ([]gitcreds.Key, error) {
		return []gitcreds.Key{{Name: "old", PublicKey: sampleTemplateKey}}, nil
	})}}, nil, nil, nil)
	release := make(chan struct{})
	connectHost(t, c, "z-host", agent.HostRequests{Credentials: credentialLookup{readKeys: once(func(ctx context.Context) ([]gitcreds.Key, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return []gitcreds.Key{{Name: "ready", PublicKey: sampleTemplateKey}}, ctx.Err()
	})}}, nil, nil, nil)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- policyCall(f.server, http.MethodGet, "/api/credentials", "") }()
	if !await(func() bool { last, _ := c.LastCredentials("a-host"); return len(last.SSHKeys) == 1 }) {
		close(release)
		t.Fatal("the earlier session never gave its answer")
	}
	stop()
	close(release)
	result := <-done
	list := decode[struct {
		SSHKeys []struct {
			Name  string
			Hosts []string
		}
		UnavailableOn []string
	}](t, result.Body.Bytes())
	if result.Code != 200 || len(list.SSHKeys) != 1 || list.SSHKeys[0].Name != "ready" ||
		!slices.Equal(list.SSHKeys[0].Hosts, []string{"z-host"}) || !slices.Equal(list.UnavailableOn, []string{"a-host"}) {
		t.Fatalf("the list retained an answer from the lost session: %d %s", result.Code, result.Body)
	}
}
