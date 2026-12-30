package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wyrd-company/wyrwood/operator"
	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/backuprepos"
	"github.com/wyrd-company/menagerie/backend/internal/backups"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/githubapp"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/t3code"
	"github.com/wyrd-company/menagerie/backend/internal/templatecheck"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

// dataOf has the data of each controller of hostController.
var dataOf sync.Map

// hostController is a controller on the fixture's data, or on some of its own when the
// fixture has none.
func hostController(t *testing.T, f *fixture, logf func(string, ...any)) *controller.Controller {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	data := f.data
	if data == nil {
		var err error
		if data, err = store.Open(filepath.Join(t.TempDir(), "menagerie.db")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = data.Close() })
	}
	c, err := controller.New(ctx, controller.Options{Version: "1.0.0", Data: data, Logf: logf})
	if err != nil {
		t.Fatal(err)
	}
	dataOf.Store(c, data)
	t.Cleanup(func() { cancel(); c.Wait(); dataOf.Delete(c) })
	f.server.opts.Hosts = c
	return c
}

// connectHost connects an agent that runs no job.
func connectHost(t *testing.T, c *controller.Controller, name string, opts agent.HostRequests, advertised []agentprotocol.Credential, dial agentsession.Dial, logf func(string, ...any)) func() {
	t.Helper()
	stop, _ := connectAgent(t, c, name, agent.Options{HostRequests: opts, Jobs: jobs.NewManager(context.Background(), jobs.Options{}), Logf: logf, Host: func() agentprotocol.Host {
		return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces", Credentials: advertised}
	}}, dial, logf)
	return stop
}

func connectAgent(t *testing.T, c *controller.Controller, name string, opts agent.Options, dial agentsession.Dial, logf func(string, ...any)) (func(), *agent.Agent) {
	t.Helper()
	if dial == nil {
		dial = c.Pipe(name)
	}
	v, _ := dataOf.Load(c)
	data := v.(*store.Store)
	if err := data.AddHost(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	controllertest.Complete(t, &opts)
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan struct{})
	process, exit := context.WithCancel(context.Background())
	a := agent.New(process, opts)
	go func() { defer close(ended); a.Run(ctx, dial) }()
	// Its process ends too, so that nothing of it uses the data that are closed next.
	stop := func() { cancel(); <-ended; exit(); a.Wait() }
	t.Cleanup(stop)
	connected := func() bool { return slices.Contains(c.Hosts(), name) }
	if !await(connected) {
		t.Fatalf("host %s did not connect", name)
	}
	controllertest.Recorded(t, data, name, a, opts.Data)
	if opts.HostRequests.Credentials != nil {
		// The controller asks for them as the session opens.
		if !await(func() bool { _, known := c.LastCredentials(name); return known }) {
			t.Fatalf("host %s did not say which credentials it offers", name)
		}
	}
	return func() {
		stop()
		if !await(func() bool { return !connected() }) {
			t.Fatalf("host %s did not disconnect", name)
		}
	}, a
}

func await(ok func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}

type mintToken func(context.Context, string) (t3code.PairingToken, error)

func (m mintToken) Mint(ctx context.Context, id string) (t3code.PairingToken, error) {
	return m(ctx, id)
}

type pairingLogs struct {
	mu   sync.Mutex
	body bytes.Buffer
}

func (l *pairingLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.body.Write(p)
}

func (l *pairingLogs) printf(format string, args ...any) { fmt.Fprintf(l, format, args...) }

func capturePairingLogs(t *testing.T) *pairingLogs {
	t.Helper()
	logs := &pairingLogs{}
	old := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(old) })
	return logs
}

func pairingAudit(t *testing.T, f *fixture, logs *pairingLogs) func(...[]byte) {
	t.Helper()
	if resp, body := f.do(t, http.MethodPost, "/api/jobs", `{"operation":"stop","workspace":"alpha"}`); resp.StatusCode != 202 {
		t.Fatalf("start the existing job: %d %s", resp.StatusCode, body)
	}
	// Its events are read with the host away, so the controller must have its end.
	f.settle(t)
	return func(otherResponses ...[]byte) {
		t.Helper()
		jobs := f.manager.List()
		if len(jobs) != 1 {
			t.Fatalf("minting created a job: got %d jobs", len(jobs))
		}
		resp, events := f.do(t, http.MethodGet, "/api/jobs/"+jobs[0].JobID+"/events", "")
		if resp.StatusCode != 200 || !bytes.Contains(events, []byte("event:")) {
			t.Fatalf("the job events did not stream: %d", resp.StatusCode)
		}
		logs.mu.Lock()
		logged := bytes.Contains(logs.body.Bytes(), []byte(sampleToken))
		logs.mu.Unlock()
		if logged || bytes.Contains(events, []byte(sampleToken)) {
			t.Fatal("the token appeared in a log or job event")
		}
		for _, response := range otherResponses {
			if bytes.Contains(response, []byte(sampleToken)) {
				t.Fatal("the token appeared in another HTTP response")
			}
		}
		paths, err := filepath.Glob(f.data.Path() + "*")
		if err != nil || len(paths) == 0 {
			t.Fatalf("locating SQLite files: %v", err)
		}
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(data, []byte(sampleToken)) {
				t.Fatal("the token appeared in the database")
			}
		}
	}
}

func TestPairingThroughSessionKeepsTheTokenOnlyInTheResponse(t *testing.T) {
	f := newFixture(t, nil)
	logs := capturePairingLogs(t)
	hostController(t, f, logs.printf)
	stop := f.connect(t, "local", nil, logs.printf)
	audit := pairingAudit(t, f, logs)
	resp, body := f.do(t, http.MethodPost, pairingURL("alpha"), "")
	issued := decode[t3code.PairingToken](t, body)
	if resp.StatusCode != 201 || resp.Header.Get("Cache-Control") != "no-store" || issued.Token != sampleToken || issued.ExpiresAt == "" {
		t.Fatalf("pairing response was %d (token issued: %t)", resp.StatusCode, issued.Token == sampleToken)
	}
	stop()
	audit()
}

func TestPairingWithALostReplyReturnsHostOfflineWithoutMintingAgain(t *testing.T) {
	f := newFixture(t, nil)
	logs := capturePairingLogs(t)
	c := hostController(t, f, logs.printf)
	var wire atomic.Pointer[io.ReadWriteCloser]
	var connections, mints atomic.Int32
	dial := func(ctx context.Context) (io.ReadWriteCloser, error) {
		conn, err := c.Pipe("local")(ctx)
		if err == nil {
			wire.Store(&conn)
			connections.Add(1)
		}
		return conn, err
	}
	f.hostOptions.PairingTokens = mintToken(func(context.Context, string) (t3code.PairingToken, error) {
		if mints.Add(1) == 1 {
			_ = (*wire.Load()).Close()
		}
		return t3code.PairingToken{Token: sampleToken, ExpiresAt: "2030-01-02T03:04:05Z"}, nil
	})
	stop := f.connect(t, "local", dial, logs.printf)
	audit := pairingAudit(t, f, logs)
	resp, data := f.do(t, http.MethodPost, pairingURL("alpha"), "")
	if err := decode[checkBody](t, data); resp.StatusCode != 503 || err.Error.Kind != "host-offline" {
		t.Fatalf("lost reply: %d %s", resp.StatusCode, err.Error.Kind)
	}
	if !await(func() bool { return connections.Load() == 2 && slices.Contains(c.Hosts(), "local") }) || mints.Load() != 1 {
		t.Fatalf("after reconnect: %d connections, %d mints", connections.Load(), mints.Load())
	}
	audit(data)
	resp, data = f.do(t, http.MethodPost, pairingURL("alpha"), "")
	if resp.StatusCode != 201 || decode[t3code.PairingToken](t, data).Token != sampleToken || mints.Load() != 2 {
		t.Fatalf("manual request after reconnect: %d, %d mints", resp.StatusCode, mints.Load())
	}
	stop()
	audit()
}

func TestPairingFailureDoesNotExposeTheToken(t *testing.T) {
	f := newFixture(t, nil)
	logs := capturePairingLogs(t)
	hostController(t, f, logs.printf)
	f.hostOptions.PairingTokens = mintToken(func(context.Context, string) (t3code.PairingToken, error) {
		return t3code.PairingToken{Token: sampleToken}, fmt.Errorf("%w: its command exited with code 7 (%s)", t3code.ErrFailed, sampleToken)
	})
	stop := f.connect(t, "local", nil, logs.printf)
	audit := pairingAudit(t, f, logs)
	resp, data := f.do(t, http.MethodPost, pairingURL("alpha"), "")
	got := decode[checkBody](t, data).Error
	if resp.StatusCode != 502 || got.Kind != "pairing-token-failed" || !strings.HasPrefix(got.Message, "T3 Code in this workspace's container did not issue a pairing token: its command exited with code 7") {
		t.Fatalf("mint failure: %d %s", resp.StatusCode, got.Kind)
	}
	stop()
	audit(data)
}

type pairingReplyObserver struct {
	io.ReadWriteCloser
	wrote chan struct{}
}

func (o pairingReplyObserver) Write(p []byte) (int, error) {
	n, err := o.ReadWriteCloser.Write(p)
	if err == nil && bytes.Contains(p, []byte(`"method":"pairing-token"`)) {
		close(o.wrote)
	}
	return n, err
}

func TestPairingDiscardsAReplyAfterTheHTTPClientLeaves(t *testing.T) {
	f := newFixture(t, nil)
	logs := capturePairingLogs(t)
	c := hostController(t, f, logs.printf)
	entered, release, wrote := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	f.hostOptions.PairingTokens = mintToken(func(ctx context.Context, _ string) (t3code.PairingToken, error) {
		close(entered)
		select {
		case <-release:
			return t3code.PairingToken{Token: sampleToken, ExpiresAt: "2030-01-02T03:04:05Z"}, nil
		case <-ctx.Done():
			return t3code.PairingToken{}, ctx.Err()
		}
	})
	dial := func(ctx context.Context) (io.ReadWriteCloser, error) {
		conn, err := c.Pipe("local")(ctx)
		return pairingReplyObserver{conn, wrote}, err
	}
	stop := f.connect(t, "local", dial, logs.printf)
	audit := pairingAudit(t, f, logs)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.http.URL+pairingURL("alpha"), nil)
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		response, err := http.DefaultClient.Do(req)
		if response != nil {
			response.Body.Close()
		}
		finished <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the mint did not start")
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("client: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the HTTP client did not stop waiting")
	}
	once.Do(func() { close(release) })
	select {
	case <-wrote:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not send the late reply")
	}
	resp, data := f.do(t, http.MethodGet, "/api/policies", "")
	if resp.StatusCode != 200 {
		t.Fatalf("the late reply ended the session: %d", resp.StatusCode)
	}
	stop()
	audit(data)
}

type agentTemplateFixture struct {
	templateService
	version                 string
	listErr                 *templates.Error
	checkErr                *templates.Error
	lastListed, lastChecked store.Credential
	lists                   atomic.Int32
}

func (s *agentTemplateFixture) ListVersions(_ context.Context, _ string, credential *templates.Credential) (*templates.Versions, error) {
	if credential != nil {
		s.lastListed = store.Credential{App: credential.GitHubApp, Key: credential.SSHKey}
	}
	s.lists.Add(1)
	if s.listErr != nil {
		return nil, s.listErr
	}
	if s.version == "" {
		return &templates.Versions{Source: kitAddress}, nil
	}
	return &templates.Versions{Source: kitAddress, Versions: []templates.Version{{Version: s.version, Tag: s.version, Commit: commitOf(s.version)}}}, nil
}

func (s *agentTemplateFixture) Check(ctx context.Context, address, ref string, credential *templates.Credential) (*templates.Checked, error) {
	if credential != nil {
		s.lastChecked = store.Credential{App: credential.GitHubApp, Key: credential.SSHKey}
	}
	if s.checkErr != nil {
		return nil, s.checkErr
	}
	return s.templateService.Check(ctx, address, ref, credential)
}

func (s *agentTemplateFixture) CheckSince(ctx context.Context, address, ref, since string, credential *templates.Credential) (*templates.Checked, error) {
	checked, err := s.Check(ctx, address, ref, credential)
	if err != nil {
		return nil, err
	}
	descends := since == checked.Commit
	checked.Descends = &descends
	return checked, nil
}

func agentTemplates(version string) *agentTemplateFixture {
	return &agentTemplateFixture{version: version, templateService: templateService{definition: map[string]bool{version: true}}}
}

type offeredCredentials struct {
	apps []gitcreds.App
	keys []gitcreds.Key
}

func (o offeredCredentials) AppChoices() []gitcreds.App                   { return o.apps }
func (o offeredCredentials) Keys(context.Context) ([]gitcreds.Key, error) { return o.keys, nil }

func TestTemplateRequestsSelectTheFirstHostOfferingTheCredential(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil)
	f.server.opts.Registry = &registry.Registry{Data: f.data, Hosts: c}
	a, b, z := agentTemplates("1.0.0"), agentTemplates("1.1.0"), agentTemplates("1.2.0")
	connect := func(name string, svc *agentTemplateFixture, app string) {
		connectHost(t, c, name, agent.HostRequests{Templates: templatecheck.Checks{Templates: svc, Credentials: acceptAll{}}, Credentials: offeredCredentials{apps: []gitcreds.App{{Name: app}}}}, nil, nil, nil)
	}
	connect("z-host", z, "kit-app")
	connect("a-host", a, "different")
	connect("b-host", b, "KIT-APP")
	resp, body := f.do(t, http.MethodPost, "/api/templates/addresses", `{"address":"`+kitAddress+`@1.1.0"}`)
	if resp.StatusCode != 200 || strings.TrimSpace(string(body)) != `{"url":"`+kitAddress+`"}` || a.lists.Load() != 0 {
		t.Fatalf("read address only: %d %s", resp.StatusCode, body)
	}
	resp, body = f.do(t, http.MethodPost, "/api/templates", `{"name":"Kit","address":"`+kitAddress+`","credential":{"githubApp":"kit-app"}}`)
	if resp.StatusCode != 201 || decode[Template](t, body).CurrentVersion != "1.1.0" || a.lists.Load() != 0 || z.lists.Load() != 0 {
		t.Fatalf("selected host: %d %s (list calls a=%d b=%d z=%d)", resp.StatusCode, body, a.lists.Load(), b.lists.Load(), z.lists.Load())
	}
	resp, body = f.do(t, http.MethodPut, "/api/templates/kit/credential", `{"credential":{"githubApp":"missing"}}`)
	assertRefusal(t, resp.StatusCode, body, 503, "host-unavailable", "", "no connected host offers GitHub App missing")
	resp, body = f.do(t, http.MethodPost, "/api/templates", `{"name":"Kit again","address":"`+kitAddress+`","credential":{"githubApp":"kit-app"}}`)
	if resp.StatusCode != 409 || b.lists.Load() != 1 {
		t.Fatalf("duplicate was not refused before listing: %d %s", resp.StatusCode, body)
	}
}

type unusedSigner struct{}

func (unusedSigner) Sign(context.Context, []byte) ([]byte, error) {
	return nil, errors.New("the fixture makes no GitHub requests")
}

func TestNullTemplateCredentialDistinguishesNewAndEarlierRegistrations(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil)
	f.server.opts.Registry = &registry.Registry{Data: f.data, Hosts: c}
	service := agentTemplates("1.1.0")
	app, err := githubapp.New(githubapp.Options{Server: "https://git.example.invalid", AppID: 1, Signer: unusedSigner{}})
	if err != nil {
		t.Fatal(err)
	}
	creds := &gitcreds.Source{Apps: githubapp.Apps{{Name: "kit-app", Server: "https://git.example.invalid", Minter: app}}}
	connectHost(t, c, "local", agent.HostRequests{Templates: templatecheck.Checks{Templates: service, Credentials: creds}}, []agentprotocol.Credential{{GitHubApp: "kit-app"}}, nil, nil)
	resp, body := f.do(t, http.MethodPost, "/api/templates", `{"name":"Kit","address":"`+kitAddress+`"}`)
	assertRefusal(t, resp.StatusCode, body, 422, "template-check-failed", "credential", "choose the GitHub App for the repository: kit-app, or another App on its server")
	if service.lists.Load() != 0 {
		t.Fatal("the registration tried to list versions without a required credential")
	}
	if _, err := f.data.RegisterTemplate(t.Context(), store.Template{Name: "Earlier", Address: kitAddress, Source: kitAddress, CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	resp, body = f.do(t, http.MethodPost, "/api/templates/earlier/version-checks", "")
	if got := decode[Template](t, body); resp.StatusCode != 200 || got.NewestVersion == nil || *got.NewestVersion != "1.1.0" || got.LastCheck == nil || got.LastCheck.Failure != nil {
		t.Fatalf("earlier template without an explicit credential: %d %s", resp.StatusCode, body)
	}
	resp, body = f.do(t, http.MethodPost, "/api/templates/earlier/upgrades", `{"version":"1.1.0"}`)
	if got := decode[Template](t, body); resp.StatusCode != 200 || got.CurrentVersion != "1.1.0" {
		t.Fatalf("upgrade of earlier template without an explicit credential: %d %s", resp.StatusCode, body)
	}
}

func TestTemplateVersionCheckRecordsTheAgentRefusalKind(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil)
	f.server.opts.Registry = &registry.Registry{Data: f.data, Hosts: c}
	service := agentTemplates("1.1.0")
	service.listErr = &templates.Error{Status: 422, Kind: "template-not-found", Message: "private Git URL"}
	connectHost(t, c, "local", agent.HostRequests{Templates: templatecheck.Checks{Templates: service}}, nil, nil, nil)
	resp, body := f.do(t, http.MethodPost, "/api/templates", `{"name":"Kit","address":"`+kitAddress+`"}`)
	if got := decode[checkBody](t, body).Error; resp.StatusCode != 422 || got.Kind != "template-check-failed" || got.Check != "fetch" || strings.Contains(got.Message, "private Git URL") {
		t.Fatalf("registration refusal: %d %s", resp.StatusCode, body)
	}
	if _, err := f.data.RegisterTemplate(t.Context(), store.Template{Name: "Earlier", Address: kitAddress, Source: kitAddress, CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	resp, body = f.do(t, http.MethodPost, "/api/templates/earlier/version-checks", "")
	if check := decode[Template](t, body).LastCheck; resp.StatusCode != 200 || check == nil || check.Failure == nil || *check.Failure != store.CheckTemplateNotFound {
		t.Fatalf("version check refusal: %d %s", resp.StatusCode, body)
	}
}

func TestTemplateScheduleWaitsForAHostAndUsesTheWorkspaceHost(t *testing.T) {
	f := newFixture(t, nil)
	f.stopLocal()
	f.moves(t, "alpha", "z-host")
	c := hostController(t, f, nil)
	r := &registry.Registry{Data: f.data, Hosts: c}
	if err := f.data.Update(t.Context(), func(tx *store.Tx) error { return tx.ReadRecord("alpha", applied.Record{Source: kitAddress}) }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.RegisterTemplate(t.Context(), store.Template{Name: "Earlier", Address: kitAddress, Source: kitAddress, CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	f.server.opts.Registry = r
	resp, body := f.do(t, http.MethodPost, "/api/templates/addresses", `{"address":"`+kitAddress+`"}`)
	if resp.StatusCode != 503 || decode[checkBody](t, body).Error.Kind != "host-unavailable" {
		t.Fatalf("without any host: %d %s", resp.StatusCode, body)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ticks, done := make(chan time.Time), make(chan struct{})
	go func() { defer close(done); r.Schedule(ctx, ticks, nil) }()
	defer func() { cancel(); <-done }()
	tick := func() {
		t.Helper()
		select {
		case ticks <- time.Now():
		case <-time.After(5 * time.Second):
			t.Fatal("the schedule did not reach its next tick")
		}
	}
	read := func() store.Template {
		t.Helper()
		tpl, err := f.data.Template(t.Context(), "earlier")
		if err != nil {
			t.Fatal(err)
		}
		return tpl
	}
	tick()
	if tpl := read(); !tpl.CheckedAt.IsZero() || tpl.CheckFailure != "" {
		t.Fatalf("the schedule recorded a check with no host: %+v", tpl)
	}
	a, z := agentTemplates("1.1.0"), agentTemplates("1.2.0")
	connectHost(t, c, "z-host", agent.HostRequests{Root: f.hostOptions.Root, Status: f.rt, Templates: templatecheck.Checks{Templates: z}}, nil, nil, nil)
	connectHost(t, c, "a-host", agent.HostRequests{Templates: templatecheck.Checks{Templates: a}}, nil, nil, nil)
	tick()
	if !await(func() bool { return read().Newest() == "1.2.0" }) || a.lists.Load() != 0 {
		t.Fatalf("the schedule did not use the workspace host: a=%d z=%d", a.lists.Load(), z.lists.Load())
	}
}

func TestPolicyAndCredentialRequestsReadTheConnectedHosts(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil)
	policiesA := &policyFixture{policies: []operator.Policy{{Name: "alpha", ValueNames: []string{"identity"}}}}
	policiesB := &policyFixture{policies: []operator.Policy{{Name: "beta"}}}
	creds := &gitcreds.Source{Apps: githubapp.Apps{{Name: "git-app", Server: "https://git.example.invalid"}}, Socket: filepath.Join(t.TempDir(), "absent.sock")}
	connectHost(t, c, "a-host", agent.HostRequests{Policies: policiesA, Credentials: creds}, nil, nil, nil)
	stop := connectHost(t, c, "b-host", agent.HostRequests{Policies: policiesB, Credentials: creds}, nil, nil, nil)
	resp, body := f.do(t, http.MethodGet, "/api/policies", "")
	got := decode[struct{ Policies []policyRow }](t, body)
	if resp.StatusCode != 200 || len(got.Policies) != 2 || !got.Policies[0].InGrant || got.Policies[0].Name != "alpha" || got.Policies[0].NotGrantedOn == nil || !slices.Equal(got.Policies[0].NotGrantedOn, []string{"b-host"}) {
		t.Fatalf("policies across hosts: %d %s", resp.StatusCode, body)
	}
	resp, body = f.do(t, http.MethodPut, "/api/policies/settings", `{"required":["beta"],"groups":[],"revision":0}`)
	if resp.StatusCode != 200 {
		t.Fatalf("policy granted on one host: %d %s", resp.StatusCode, body)
	}
	resp, body = f.do(t, http.MethodGet, "/api/credentials", "")
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"name":"git-app","server":"https://git.example.invalid","hosts":["a-host","b-host"]`) || !strings.Contains(string(body), `"sshAgent":"the SSH agent could not be reached"`) {
		t.Fatalf("credential choices from both agents: %d %s", resp.StatusCode, body)
	}
	stop()
	resp, body = f.do(t, http.MethodGet, "/api/credentials", "")
	if resp.StatusCode != 200 || strings.Contains(string(body), "b-host") || !strings.Contains(string(body), `"hosts":["a-host"]`) {
		t.Fatalf("credential choices after disconnect: %d %s", resp.StatusCode, body)
	}
}

type liveChoices struct {
	list  atomic.Pointer[[]gitcreds.Key]
	reads atomic.Int32
}

func (*liveChoices) AppChoices() []gitcreds.App { return nil }

func (s *liveChoices) Keys(context.Context) ([]gitcreds.Key, error) {
	s.reads.Add(1)
	if keys := s.list.Load(); keys != nil {
		return *keys, nil
	}
	return nil, nil
}

type credentialLookup struct {
	offeredCredentials
	readKeys func(context.Context) ([]gitcreds.Key, error)
}

func (s credentialLookup) Keys(ctx context.Context) ([]gitcreds.Key, error) {
	return s.readKeys(ctx)
}

// once has an SSH agent list its keys as read does from the second time on. The first time, as
// a session opens, it has none.
func once(read func(context.Context) ([]gitcreds.Key, error)) func(context.Context) ([]gitcreds.Key, error) {
	var opened atomic.Bool
	return func(ctx context.Context) ([]gitcreds.Key, error) {
		if !opened.Swap(true) {
			return nil, nil
		}
		return read(ctx)
	}
}

func TestSSHOffersChangeDuringAnOpenSession(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil)
	f.server.opts.Registry = &registry.Registry{Data: f.data, Hosts: c}
	service := agentTemplates("1.1.0")
	choices := &liveChoices{}
	wrongKey := "ssh-ed25519 OTHER-KEY"
	connectHost(t, c, "a-host", agent.HostRequests{Credentials: offeredCredentials{keys: []gitcreds.Key{{PublicKey: wrongKey}}}, Templates: templatecheck.Checks{Templates: agentTemplates("2.0.0")}}, nil, nil, nil)
	stop := connectHost(t, c, "local", agent.HostRequests{Credentials: choices, Templates: templatecheck.Checks{Templates: service, Credentials: acceptAll{}}}, nil, nil, nil)
	request := `{"name":"Kit","address":"` + kitAddress + `","credential":{"sshKey":"` + sampleTemplateKey + `"},"check":true}`
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(sampleTemplateKey))
	if err != nil {
		t.Fatal(err)
	}
	want := "no connected host offers SSH key " + ssh.FingerprintSHA256(key)
	refused := func() {
		t.Helper()
		resp, body := f.do(t, http.MethodPost, "/api/templates", request)
		got := decode[checkBody](t, body).Error
		if resp.StatusCode != 503 || got.Kind != "host-unavailable" || got.Message != want || got.Check != "" {
			t.Fatalf("unoffered key: %d %s", resp.StatusCode, body)
		}
	}
	// The first host offers a different key. Its parser serves address reads.
	// A real check with this key can only run on local.
	refused()
	choices.list.Store(&[]gitcreds.Key{{PublicKey: sampleTemplateKey}})
	resp, body := f.do(t, http.MethodPost, "/api/templates", request)
	if resp.StatusCode != 200 || service.lists.Load() != 1 {
		t.Fatalf("new key was not usable in the open session: %d %s", resp.StatusCode, body)
	}
	choices.list.Store(nil)
	refused()
	choices.list.Store(&[]gitcreds.Key{{PublicKey: sampleTemplateKey}})
	if resp, _ := f.do(t, http.MethodGet, "/api/credentials", ""); resp.StatusCode != 200 {
		t.Fatalf("read live choices: %d", resp.StatusCode)
	}
	stop()
	if last, known := c.LastCredentials("local"); !known || len(last.SSHKeys) != 1 || last.SSHKeys[0].PublicKey != sampleTemplateKey {
		t.Fatal("the controller did not retain the disconnected host's last answer")
	}
	refused()
}

func TestScheduledChecksReadLiveCredentialsOnceForTheRound(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil)
	service := agentTemplates("1.1.0")
	choices := &liveChoices{}
	choices.list.Store(&[]gitcreds.Key{{PublicKey: sampleTemplateKey}})
	var wire atomic.Pointer[io.ReadWriteCloser]
	dial := func(ctx context.Context) (io.ReadWriteCloser, error) {
		conn, err := c.Pipe("a-host")(ctx)
		if err == nil {
			wire.Store(&conn)
		}
		return conn, err
	}
	connectHost(t, c, "a-host", agent.HostRequests{Credentials: credentialLookup{readKeys: once(func(context.Context) ([]gitcreds.Key, error) {
		_ = (*wire.Load()).Close()
		return nil, nil
	})}}, nil, dial, nil)
	connectHost(t, c, "z-host", agent.HostRequests{Credentials: choices, Templates: templatecheck.Checks{Templates: service}}, nil, nil, nil)
	for _, name := range []string{"One", "Two"} {
		if _, err := f.data.RegisterTemplate(t.Context(), store.Template{Name: name, Address: kitAddress, Source: name, Credential: store.Credential{Key: sampleTemplateKey}, CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}); err != nil {
			t.Fatal(err)
		}
	}
	r := &registry.Registry{Data: f.data, Hosts: c}
	logs := &pairingLogs{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	before := choices.reads.Load()
	go func() { defer close(done); r.Schedule(ctx, nil, logs.printf) }()
	defer func() { cancel(); <-done }()
	if !await(func() bool {
		for _, id := range []string{"one", "two"} {
			tpl, err := f.data.Template(ctx, id)
			if err != nil || tpl.Newest() != "1.1.0" {
				return false
			}
		}
		return true
	}) {
		t.Fatal("a lost host kept the round from checking both templates on the ready host")
	}
	if got := choices.reads.Load() - before; got != 1 {
		t.Fatalf("the scheduled round asked for credentials %d times", got)
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	if got := strings.Count(logs.body.String(), "host a-host did not say in time which credentials it offers; try again"); got != 1 {
		t.Fatalf("wanted one diagnostic for the unanswered host, got %d in %q", got, logs.body.String())
	}
}

func TestStoredTemplateCredentialGoesToItsHostWithoutARegistrationFit(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "public", true: "private"}[remote], func(t *testing.T) {
			f := newFixture(t, nil)
			c := hostController(t, f, nil)
			f.server.opts.Registry = &registry.Registry{Data: f.data, Hosts: c}
			first := agentTemplates("2.0.0")
			right := agentTemplates("1.1.0")
			app, err := githubapp.New(githubapp.Options{Server: "https://git.example.invalid", AppID: 1, Signer: unusedSigner{}})
			if err != nil {
				t.Fatal(err)
			}
			credentials := &gitcreds.Source{Apps: githubapp.Apps{{Name: "kit-app", Server: "https://git.example.invalid", Minter: app}}}
			if remote {
				right.listErr = &templates.Error{Status: 422, Kind: "template-resolve-failed"}
				right.checkErr = right.listErr
			}
			connectHost(t, c, "a-host", agent.HostRequests{Templates: templatecheck.Checks{Templates: first}}, nil, nil, nil)
			connectHost(t, c, "b-host", agent.HostRequests{Credentials: credentials, Templates: templatecheck.Checks{Templates: right, Credentials: credentials}}, nil, nil, nil)
			if _, err := f.data.RegisterTemplate(t.Context(), store.Template{Name: "Kit", Address: kitAddress, Source: kitAddress, Credential: store.Credential{App: "kit-app"}, CurrentVersion: "1.0.0", CurrentTag: "1.0.0", CheckedAt: time.Now(), Versions: []store.Version{{Version: "1.1.0", Tag: "1.1.0", Commit: commitOf("1.1.0")}}}); err != nil {
				t.Fatal(err)
			}
			resp, body := f.do(t, http.MethodPost, "/api/templates/kit/version-checks", "")
			tpl := decode[Template](t, body)
			if resp.StatusCode != 200 || tpl.LastCheck == nil || tpl.NewestVersion == nil || *tpl.NewestVersion != "1.1.0" {
				t.Fatalf("version check: %d %s", resp.StatusCode, body)
			}
			if remote && (tpl.LastCheck.Failure == nil || *tpl.LastCheck.Failure != "template-resolve-failed") || !remote && tpl.LastCheck.Failure != nil {
				t.Fatalf("version check changed its outcome: %d %s", resp.StatusCode, body)
			}
			resp, body = f.do(t, http.MethodPost, "/api/templates/kit/upgrades", `{"version":"1.1.0"}`)
			if remote {
				assertRefusal(t, resp.StatusCode, body, 422, "template-check-failed", "fetch", "the template could not be fetched with GitHub App kit-app: the Git host refused or failed the request (template-resolve-failed)")
			} else if resp.StatusCode != 200 || decode[Template](t, body).CurrentVersion != "1.1.0" {
				t.Fatalf("upgrade: %d %s", resp.StatusCode, body)
			}
			if right.lastListed.App != "kit-app" || right.lastChecked.App != "kit-app" || first.lists.Load() != 0 {
				t.Fatal("the selected host did not pass both calls and the stored credential to the template service")
			}
		})
	}
}

func assertRefusal(t *testing.T, status int, body []byte, want int, kind, check, message string) {
	t.Helper()
	got := decode[checkBody](t, body).Error
	if status != want || got.Kind != kind || got.Check != check || got.Message != message {
		t.Fatalf("got %d %s, want %d %s %q %q", status, body, want, kind, check, message)
	}
}

type policiesFunc func(context.Context) (operator.Grant, []operator.Policy, error)

func (p policiesFunc) Policies(ctx context.Context) (operator.Grant, []operator.Policy, error) {
	return p(ctx)
}

func TestPolicyRoutesDistinguishAnOfflineHostFromNoGrant(t *testing.T) {
	settings := `{"required":[],"groups":[],"revision":0}`
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/policies", ""},
		{http.MethodPut, "/api/policies/settings", settings},
	} {
		t.Run(tc.method, func(t *testing.T) {
			f := newFixture(t, nil)
			f.stopLocal()
			resp, body := f.do(t, tc.method, tc.path, tc.body)
			assertRefusal(t, resp.StatusCode, body, 503, "host-offline", "", "the host is not connected")
			c := f.server.opts.Hosts
			var wire atomic.Pointer[io.ReadWriteCloser]
			dial := func(ctx context.Context) (io.ReadWriteCloser, error) {
				conn, err := c.Pipe("local")(ctx)
				if err == nil {
					wire.Store(&conn)
				}
				return conn, err
			}
			stop := connectHost(t, c, "local", agent.HostRequests{Policies: policiesFunc(func(context.Context) (operator.Grant, []operator.Policy, error) {
				_ = (*wire.Load()).Close()
				return operator.Grant{}, nil, nil
			})}, nil, dial, nil)
			resp, body = f.do(t, tc.method, tc.path, tc.body)
			assertRefusal(t, resp.StatusCode, body, 503, "host-offline", "", "the host is not connected")
			stop()
			connectHost(t, c, "local", agent.HostRequests{}, nil, nil, nil)
			resp, body = f.do(t, tc.method, tc.path, tc.body)
			if tc.method == http.MethodGet {
				if resp.StatusCode != 200 || !strings.Contains(string(body), `"grant":null`) {
					t.Fatalf("host without grant: %d %s", resp.StatusCode, body)
				}
			} else {
				assertRefusal(t, resp.StatusCode, body, 409, "provisioning-unavailable", "", "Configure provisioning.wyrwood before changing policy settings.")
			}
		})
	}
}

func TestWorkspacePolicySelectionUsesItsOwnHostsGrant(t *testing.T) {
	f := newFixture(t, nil)
	f.stopLocal()
	f.moves(t, "alpha", "z-host")
	c := hostController(t, f, nil)
	connectHost(t, c, "a-host", agent.HostRequests{Policies: &policyFixture{policies: []operator.Policy{{Name: "only-a"}}}}, nil, nil, nil)
	f.hostOptions.Policies = &policyFixture{policies: []operator.Policy{{Name: "only-z"}}}
	f.connect(t, "z-host", nil, nil)
	app := &selectionApplication{applied: make(chan string, 1)}
	f.application = app
	resp, body := f.do(t, http.MethodPut, "/api/workspaces/alpha/policies", `{"policies":["only-a"],"revision":0}`)
	assertRefusal(t, resp.StatusCode, body, 422, "policy-outside-grant", "", "Policies outside the operator key's grant or missing in Wyrwood: only-a")
	resp, body = f.do(t, http.MethodPut, "/api/workspaces/alpha/policies", `{"policies":["only-z"],"revision":0}`)
	if resp.StatusCode != 200 {
		t.Fatalf("policy granted by the workspace's host: %d %s", resp.StatusCode, body)
	}
	f.manager.Wait()
	select {
	case folder := <-app.applied:
		if folder != filepath.Join(f.root, "alpha") {
			t.Fatalf("applied to %q", folder)
		}
	default:
		t.Fatal("the policy edit did not start an apply job")
	}
}

// TestACreateIsForTheHostThatItNames has two hosts with agents and one that is away. Each
// request for a create is for the host that it names, whose grant decides its policies, and
// one that names none is refused as long as there are several.
func TestACreateIsForTheHostThatItNames(t *testing.T) {
	f := newFixture(t, nil)
	f.register(t)
	release := make(chan struct{})
	creates := func(on string) agent.Operations {
		return agent.Operations{agentprotocol.OperationCreate: func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
			return func(_ context.Context, run *jobs.Run) error {
				fmt.Fprintf(run.Log(""), "%s on %s\n", command.Assignment.Workspace, on)
				<-release
				return nil
			}, nil
		}}
	}
	f.operations[agentprotocol.OperationCreate] = creates("local")[agentprotocol.OperationCreate]
	f.usePolicies(t, &policyFixture{policies: []operator.Policy{{Name: "only-local"}}})
	c := f.server.opts.Hosts

	create := func(name, members string) (*http.Response, []byte) {
		t.Helper()
		return f.do(t, http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"`+name+`","templateId":"sample"`+members+`}`)
	}
	// starts creates a workspace, and compares where that is and which agent has the job.
	starts := func(name, members, on string) {
		t.Helper()
		resp, body := create(name, members)
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("the create of %s%s: %d %s", name, members, resp.StatusCode, body)
		}
		if host, err := f.data.Host(t.Context(), name); err != nil || host != on {
			t.Errorf("%s is on %q, %v, not on %s", name, host, err, on)
		}
		job, ok := c.Get(decode[jobs.Snapshot](t, body).JobID)
		if !ok || !await(func() bool {
			events, _, _ := job.EventsAfter(0)
			return slices.ContainsFunc(events, func(e jobs.Event) bool { return strings.Contains(string(e.Data), name+" on "+on) })
		}) {
			t.Errorf("the agent of %s does not have the job of %s", on, name)
		}
	}
	refuses := func(name, members string, status int, kind, message string) {
		t.Helper()
		before := len(c.List())
		resp, body := create(name, members)
		assertRefusal(t, resp.StatusCode, body, status, kind, "", message)
		if len(c.List()) != before {
			t.Errorf("the refused create of %s%s has a job", name, members)
		}
	}

	starts("first", "", "local")
	starts("second", `,"host":"local"`, "local")
	refuses("third", `,"host":"z-host"`, 404, "unknown-host", `no approved host is called "z-host"`)

	other := jobs.NewManager(context.Background(), jobs.Options{})
	stop, _ := connectAgent(t, c, "z-host", agent.Options{HostRequests: agent.HostRequests{Credentials: fixtureJobCredentials(), Policies: &policyFixture{policies: []operator.Policy{{Name: "only-z"}}}}, Jobs: other, Operations: creates("z-host")}, nil, nil)
	if err := f.data.AddHost(t.Context(), "away"); err != nil {
		t.Fatal(err)
	}
	refuses("third", "", 400, "invalid-request", "host is required: name one of the approved hosts, away, local, z-host")
	refuses("third", `,"host":"LOCAL"`, 404, "unknown-host", `no approved host is called "LOCAL"`)
	refuses("third", `,"host":"away"`, 503, "host-offline", "the host is not connected")
	refuses("third", `,"host":"z-host","policies":["only-local"]`, 422, "policy-outside-grant", "Policies outside the operator key's grant or missing in Wyrwood: only-local")
	starts("third", `,"host":"z-host","policies":["only-z"]`, "z-host")
	starts("fourth", `,"host":"local","policies":["only-local"]`, "local")
	// A name is that of one workspace, on whichever host it is.
	refuses("first", `,"host":"z-host"`, 409, "workspace-exists", "workspace first already exists on host local")
	refuses("third", `,"host":"z-host"`, 409, "workspace-exists", "workspace third already exists in Menagerie's data: it is being created, or its folder is gone and it still holds a binding or a key, which its delete removes")

	resp, body := f.do(t, http.MethodPost, "/api/jobs", `{"operation":"stop","workspace":"alpha","host":"local"}`)
	assertRefusal(t, resp.StatusCode, body, 400, "invalid-request", "", "host is only accepted for create, move and remove-copy.")

	close(release)
	f.settle(t)
	controllertest.Settle(t, c, other)
	stop()
	refuses("fifth", `,"host":"z-host"`, 503, "host-offline", "the host is not connected")
}

// TestAHostsOwnWyrwoodDecidesForIt has a controller whose own host has no Wyrwood, one other host
// with one and one without. What a create may be called, and what a manager is told to configure,
// follow from the host that is asked for, and never from the controller's.
func TestAHostsOwnWyrwoodDecidesForIt(t *testing.T) {
	f := newFixture(t, nil)
	f.register(t)
	runs := func() agent.Operations {
		return agent.Operations{agentprotocol.OperationCreate: func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
			return func(context.Context, *jobs.Run) error { return nil }, nil
		}}
	}
	f.operations[agentprotocol.OperationCreate] = runs()[agentprotocol.OperationCreate]
	c := f.server.opts.Hosts
	var managers []*jobs.Manager
	connect := func(name string, policies agent.PolicySource) {
		t.Helper()
		manager := jobs.NewManager(context.Background(), jobs.Options{})
		managers = append(managers, manager)
		connectAgent(t, c, name, agent.Options{HostRequests: agent.HostRequests{Credentials: fixtureJobCredentials(), Policies: policies}, Jobs: manager, Operations: runs()}, nil, nil)
	}
	create := func(name, host, policies string, status int, kind, message string) {
		t.Helper()
		resp, body := f.do(t, http.MethodPost, "/api/jobs", fmt.Sprintf(`{"operation":"create","workspace":%q,"templateId":"sample","host":%q,"policies":%s}`, name, host, policies))
		if status == http.StatusAccepted {
			if resp.StatusCode != status {
				t.Errorf("the create of %s on %s: %d %s", name, host, resp.StatusCode, body)
			}
			return
		}
		assertRefusal(t, resp.StatusCode, body, status, kind, "", message)
	}
	settings := func(message string) {
		t.Helper()
		resp, body := f.do(t, http.MethodPut, "/api/policies/settings", `{"required":[],"groups":[],"revision":0}`)
		assertRefusal(t, resp.StatusCode, body, 409, "provisioning-unavailable", "", message)
	}
	const name = "A provisioned workspace name must be 1 to 63 lowercase letters, digits, _ or -, starting with a letter or digit."

	connect("plain", nil)
	settings("Configure provisioning.wyrwood on one of the hosts local, plain before changing policy settings.")
	connect("bound", &policyFixture{policies: []operator.Policy{{Name: "one"}}})
	create("Upper", "bound", `["one"]`, 400, "invalid-workspace-name", name)
	create("Upper", "bound", `[]`, 400, "invalid-workspace-name", name)
	create("upper", "bound", `["one"]`, 202, "", "")
	create("Upper", "plain", `["one"]`, 409, "provisioning-unavailable", "Configure provisioning.wyrwood on host plain before choosing workspace policies.")
	create("Upper", "local", `["one"]`, 409, "provisioning-unavailable", "Configure provisioning.wyrwood before choosing workspace policies.")
	create("Upper", "plain", `[]`, 202, "", "")
	create("Lower", "local", `[]`, 202, "", "")
	if err := f.data.Update(t.Context(), func(tx *store.Tx) error {
		return errors.Join(tx.AddWorkspace("there", "plain"), tx.SetReport("plain", "there", store.Report{State: store.StateStopped}))
	}); err != nil {
		t.Fatal(err)
	}
	resp, body := f.do(t, http.MethodPut, "/api/workspaces/there/policies", `{"policies":[],"revision":0}`)
	assertRefusal(t, resp.StatusCode, body, 409, "provisioning-unavailable", "", "Configure provisioning.wyrwood on host plain before changing workspace policies.")

	f.settle(t)
	for _, manager := range managers {
		controllertest.Settle(t, c, manager)
	}
}

// A controller to which no host belongs yet, as one without an agent of its own, has nowhere to
// create a workspace.
func TestACreateNeedsAnApprovedHost(t *testing.T) {
	f := &fixture{server: New(Options{})}
	hostController(t, f, nil)
	data, _ := dataOf.Load(f.server.opts.Hosts)
	f.data = data.(*store.Store)
	f.server.opts.Data = f.data
	f.http = httptest.NewServer(f.server)
	defer f.http.Close()
	f.register(t)
	resp, body := f.do(t, http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"new","templateId":"sample"}`)
	assertRefusal(t, resp.StatusCode, body, 400, "invalid-request", "", "no host is approved yet, so no workspace can be created")
}

// TestACreatesPoliciesAreThoseOfItsHostsGrant creates a workspace with what the grant of its
// host covers, and with what it does not.
func TestACreatesPoliciesAreThoseOfItsHostsGrant(t *testing.T) {
	f := newFixture(t, nil)
	f.usePolicies(t, &policyFixture{policies: []operator.Policy{{Name: "only-a"}}})
	f.register(t)
	looked := make(chan struct{})
	f.operations[agentprotocol.OperationCreate] = func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
		return func(context.Context, *jobs.Run) error { <-looked; return nil }, nil
	}
	create := `{"operation":"create","workspace":"new","templateId":"sample","policies":["%s"]}`
	resp, body := f.do(t, http.MethodPost, "/api/jobs", fmt.Sprintf(create, "only-z"))
	assertRefusal(t, resp.StatusCode, body, 422, "policy-outside-grant", "", "Policies outside the operator key's grant or missing in Wyrwood: only-z")
	resp, body = f.do(t, http.MethodPost, "/api/jobs", fmt.Sprintf(create, "only-a"))
	if resp.StatusCode != 202 {
		t.Fatalf("a create with a policy of its host: %d %s", resp.StatusCode, body)
	}
	selection, err := f.data.Selection(t.Context(), "new")
	close(looked)
	f.settle(t)
	if err != nil || !slices.Equal(selection.Policies, []string{"only-a"}) {
		t.Fatalf("the create's selection: %+v %v", selection, err)
	}
}

// TestAPolicySelectionIsRefusedBeforeAnyJob has the host of a workspace refuse what is
// chosen for it, in a create and in a saved selection, as the release before the agents
// did, and has the host away and lost while it is asked.
func TestAPolicySelectionIsRefusedBeforeAnyJob(t *testing.T) {
	granted := &policyFixture{policies: []operator.Policy{{Name: "one"}}}
	const outside = "Policies outside the operator key's grant or missing in Wyrwood: outside, unknown"
	for _, request := range []struct{ name, method, path, body, unconfigured string }{
		{"create", http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"new","templateId":"sample","policies":["unknown","one","outside"]}`,
			"Configure provisioning.wyrwood before choosing workspace policies."},
		{"saved selection", http.MethodPut, "/api/workspaces/alpha/policies", `{"policies":["unknown","one","outside"],"revision":0}`,
			"Configure provisioning.wyrwood before changing workspace policies."},
	} {
		for _, tc := range []struct {
			name    string
			source  agent.PolicySource
			arrange func(f *fixture)
			status  int
			kind    string
			message string
		}{
			{"outside the grant", granted, func(*fixture) {}, 422, "policy-outside-grant", outside},
			{"Wyrwood fails", &policyFixture{fail: errors.New("Wyrwood did not answer")}, func(*fixture) {}, 503, "wyrwood-unavailable", "Wyrwood did not answer"},
			{"no Wyrwood", nil, func(*fixture) {}, 409, "provisioning-unavailable", request.unconfigured},
			{"no host", granted, func(f *fixture) { f.stopLocal() }, 503, "host-offline", "the host is not connected"},
			{"host lost before it is asked", granted, func(f *fixture) { f.network.Lose(agentprotocol.Controller, `"method":"policies"`) }, 503, "host-offline", "the host is not connected"},
			{"host lost before it is heard", granted, func(f *fixture) { f.network.Lose(agentprotocol.Agent, `"method":"policies"`) }, 503, "host-offline", "the host is not connected"},
		} {
			t.Run(request.name+", "+tc.name, func(t *testing.T) {
				f := newFixture(t, nil)
				f.register(t)
				f.usePolicies(t, tc.source)
				tc.arrange(f)
				resp, body := f.do(t, request.method, request.path, request.body)
				assertRefusal(t, resp.StatusCode, body, tc.status, tc.kind, "", tc.message)
				if exists, err := f.data.Exists(t.Context(), "new"); err != nil || exists {
					t.Errorf("the create took the name: %v", err)
				}
				if selection, err := f.data.Selection(t.Context(), "alpha"); err == nil && len(selection.Policies) > 0 {
					t.Errorf("the selection was saved: %+v", selection)
				}
				if ran, listed := f.manager.List(), f.server.opts.Hosts.List(); len(ran)+len(listed) > 0 {
					t.Errorf("a job was made: %+v %+v", ran, listed)
				}
			})
		}
	}
}

// TestAJobAndAHostRequestShareASession has the agent answer a request that is no job
// while its jobs run: a job that ran before goes on and another starts while the answer
// is outstanding, and the answer comes while both run. All of it passes one connection.
func TestAJobAndAHostRequestShareASession(t *testing.T) {
	f := newFixture(t, nil)
	f.stopLocal()
	lines, ends := map[string]chan string{"alpha": make(chan string), "beta": make(chan string)}, make(chan struct{})
	f.operations[agentprotocol.OperationRebuild] = func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
		return func(ctx context.Context, run *jobs.Run) error {
			for {
				select {
				case line := <-lines[command.Assignment.Workspace]:
					fmt.Fprintln(run.Log(""), line)
				case <-ends:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}, nil
	}
	asked, answer := make(chan struct{}), make(chan struct{})
	f.hostOptions.Policies = policiesFunc(func(ctx context.Context) (operator.Grant, []operator.Policy, error) {
		close(asked)
		select {
		case <-answer:
		case <-ctx.Done():
		}
		return operator.Grant{}, []operator.Policy{{Name: "one"}}, nil
	})
	var connections atomic.Int32
	f.connect(t, "local", func(ctx context.Context) (io.ReadWriteCloser, error) {
		connections.Add(1)
		return f.server.opts.Hosts.Pipe("local")(ctx)
	}, nil)

	rebuild := func(name string) string {
		t.Helper()
		resp, body := f.do(t, http.MethodPost, "/api/jobs", `{"operation":"rebuild","workspace":"`+name+`"}`)
		if resp.StatusCode != 202 {
			t.Fatalf("rebuild %s: %d %s", name, resp.StatusCode, body)
		}
		return decode[jobs.Snapshot](t, body).JobID
	}
	// says has the running job of a workspace write a line, and waits until the
	// controller shows it.
	says := func(name, id, line string) {
		t.Helper()
		job, ok := f.server.opts.Hosts.Get(id)
		if !ok {
			t.Fatalf("the job on %s is not shown", name)
		}
		before := job.Snapshot().LastEventID
		lines[name] <- line
		if !await(func() bool {
			events, _, _ := job.EventsAfter(before)
			return slices.ContainsFunc(events, func(e jobs.Event) bool { return strings.Contains(string(e.Data), line) })
		}) {
			t.Fatalf("the controller did not get %q of the job on %s", line, name)
		}
	}

	first := rebuild("alpha")
	says("alpha", first, "before the request")
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- policyCall(f.server, http.MethodGet, "/api/policies", "") }()
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Fatal("the agent was not asked while its job ran")
	}
	says("alpha", first, "during the request")
	second := rebuild("beta")
	says("beta", second, "started during the request")
	select {
	case r := <-answered:
		t.Fatalf("answered before the agent did: %d %s", r.Code, r.Body.String())
	default:
	}
	close(answer)
	select {
	case r := <-answered:
		if r.Code != 200 || !strings.Contains(r.Body.String(), `"name":"one"`) {
			t.Fatalf("the answer: %d %s", r.Code, r.Body.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no answer while the jobs run")
	}
	says("alpha", first, "after the request")
	says("beta", second, "after the request")
	close(ends)
	f.settle(t)
	for _, id := range []string{first, second} {
		if job, _ := f.server.opts.Hosts.Get(id); job.Snapshot().State != jobs.Succeeded {
			t.Errorf("a job ended %s", job.Snapshot().State)
		}
	}
	if n := connections.Load(); n != 1 {
		t.Errorf("%d connections", n)
	}
}

type testBackupFit string

func (f testBackupFit) Fit(context.Context, string, store.Credential) error {
	return &gitcreds.FitError{Message: string(f)}
}
func (testBackupFit) Auth(store.Credential) backup.Auth { return nil }

func TestEarlierBackupCheckPrefersItsWorkspaceHostThenTheFirstConnectedHost(t *testing.T) {
	f := newFixture(t, nil)
	f.stopLocal()
	f.moves(t, "alpha", "z-host")
	c := hostController(t, f, nil)
	connect := func(host string) func() {
		return connectHost(t, c, host, agent.HostRequests{Root: f.hostOptions.Root, Status: f.rt, Backups: &backups.Repositories{Credentials: testBackupFit(host)}}, nil, nil, nil)
	}
	stop := connect("z-host")
	connect("a-host")
	repo := store.BackupRepository{URL: "https://git.example.invalid/example-org/backups", Workspaces: []string{"alpha"}}
	check := func(want string) {
		t.Helper()
		var refused *agentprotocol.Error
		err := c.CheckBackupRepository(t.Context(), repo)
		if !errors.As(err, &refused) || refused.Kind != "backup-repository-check-failed" || refused.Check != "credential" || refused.Message != want {
			t.Fatalf("%v, want refusal from %s", err, want)
		}
	}
	check("z-host")
	stop()
	check("a-host")
	connect("z-host")
	repo.Workspaces = nil
	check("a-host")
}

func TestHostRequestRoutesPreserveInternalDatabaseRefusals(t *testing.T) {
	f, _ := templateFixture(t)
	f.server.opts.Backups = &backuprepos.Registry{Data: f.data, HostCheck: f.server.opts.Hosts.CheckBackupRepository}
	f.usePolicies(t, &policyFixture{})
	if err := f.data.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/policies", ""},
		{"PUT", "/api/policies/settings", `{"required":[],"groups":[],"revision":0}`},
		{"PUT", "/api/workspaces/alpha/policies", `{"policies":[],"revision":0}`},
		{"GET", "/api/templates", ""},
		{"POST", "/api/templates", `{"name":"Kit","address":"` + kitAddress + `"}`},
		{"GET", "/api/backup-repositories", ""},
		{"POST", "/api/backup-repositories", `{"name":"Backups","url":"https://git.example.invalid/backups.git"}`},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			resp, body := f.do(t, tc.method, tc.path, tc.body)
			assertRefusal(t, resp.StatusCode, body, 500, "internal-error", "", "Menagerie's data: sql: database is closed")
		})
	}
}
