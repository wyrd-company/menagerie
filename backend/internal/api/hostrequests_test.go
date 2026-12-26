package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wyrd-company/wyrwood/operator"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/githubapp"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/t3code"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

func hostController(t *testing.T, f *fixture, locate func(context.Context, string) (string, error), logf func(string, ...any)) *controller.Controller {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	if locate == nil {
		locate = func(context.Context, string) (string, error) { return "local", nil }
	}
	c := controller.New(ctx, controller.Options{Version: "1.0.0", WorkspaceHost: locate, Logf: logf})
	t.Cleanup(func() { cancel(); c.Wait() })
	f.server.opts.Hosts = c
	return c
}

func connectHost(t *testing.T, c *controller.Controller, name string, opts agent.HostRequests, advertised []agentprotocol.Credential, dial agentsession.Dial, logf func(string, ...any)) func() {
	t.Helper()
	if dial == nil {
		dial = c.Pipe(name)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan struct{})
	a := agent.New(agent.Options{HostRequests: opts, Logf: logf, Host: func() agentprotocol.Host {
		return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces", Credentials: advertised}
	}})
	go func() { defer close(ended); a.Run(ctx, dial) }()
	stop := func() { cancel(); <-ended }
	t.Cleanup(stop)
	connected := func() bool { return slices.Contains(c.Hosts(), name) }
	if !await(connected) {
		t.Fatalf("host %s did not connect", name)
	}
	return func() {
		stop()
		if !await(func() bool { return !connected() }) {
			t.Fatalf("host %s did not disconnect", name)
		}
	}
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

func TestPairingThroughSessionKeepsTheTokenOnlyInTheResponse(t *testing.T) {
	f := newFixture(t, nil)
	var logs bytes.Buffer
	var logMu sync.Mutex
	logf := func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		fmt.Fprintf(&logs, format, args...)
	}
	c := hostController(t, f, nil, logf)
	stop := connectHost(t, c, "local", agent.HostRequests{Root: f.server.opts.Root, Status: f.rt, PairingTokens: f.tokens}, nil, nil, logf)
	if resp, body := f.do(t, http.MethodPost, "/api/jobs", `{"operation":"stop","workspace":"alpha"}`); resp.StatusCode != 202 {
		t.Fatalf("start the existing job: %d %s", resp.StatusCode, body)
	}
	resp, body := f.do(t, http.MethodPost, pairingURL("alpha"), "")
	issued := decode[t3code.PairingToken](t, body)
	if resp.StatusCode != 201 || resp.Header.Get("Cache-Control") != "no-store" || issued.Token != sampleToken || issued.ExpiresAt == "" {
		t.Fatalf("pairing response was %d (token issued: %t)", resp.StatusCode, issued.Token == sampleToken)
	}
	stop()
	jobs := f.manager.List()
	if len(jobs) != 1 {
		t.Fatalf("minting created a job: got %d jobs", len(jobs))
	}
	resp, events := f.do(t, http.MethodGet, "/api/jobs/"+jobs[0].JobID+"/events", "")
	if resp.StatusCode != 200 || !bytes.Contains(events, []byte("event:")) {
		t.Fatalf("the job events did not stream: %d %s", resp.StatusCode, events)
	}

	logMu.Lock()
	logged := bytes.Contains(logs.Bytes(), []byte(sampleToken))
	logMu.Unlock()
	if bytes.Contains(events, []byte(sampleToken)) || logged {
		t.Fatal("the token appeared in job events or in a log")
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

func TestPairingWithALostReplyReturnsHostOfflineWithoutMintingAgain(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil, nil)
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
	minter := mintToken(func(context.Context, string) (t3code.PairingToken, error) {
		if mints.Add(1) == 1 {
			_ = (*wire.Load()).Close()
		}
		return t3code.PairingToken{Token: sampleToken, ExpiresAt: "2030-01-02T03:04:05Z"}, nil
	})
	connectHost(t, c, "local", agent.HostRequests{Root: f.server.opts.Root, Status: f.rt, PairingTokens: minter}, nil, dial, nil)
	resp, data := f.do(t, http.MethodPost, pairingURL("alpha"), "")
	if err := decode[checkBody](t, data); resp.StatusCode != 503 || err.Error.Kind != "host-offline" || bytes.Contains(data, []byte(sampleToken)) {
		t.Fatalf("lost reply: %d %s", resp.StatusCode, err.Error.Kind)
	}
	if !await(func() bool { return connections.Load() == 2 && slices.Contains(c.Hosts(), "local") }) || mints.Load() != 1 {
		t.Fatalf("after reconnect: %d connections, %d mints", connections.Load(), mints.Load())
	}
	resp, data = f.do(t, http.MethodPost, pairingURL("alpha"), "")
	if resp.StatusCode != 201 || decode[t3code.PairingToken](t, data).Token != sampleToken || mints.Load() != 2 {
		t.Fatalf("manual request after reconnect: %d, %d mints", resp.StatusCode, mints.Load())
	}
}

type agentTemplateFixture struct {
	templateService
	version string
	listErr *templates.Error
	lists   atomic.Int32
}

func (s *agentTemplateFixture) ListVersions(context.Context, string, *templates.Credential) (*templates.Versions, error) {
	s.lists.Add(1)
	if s.listErr != nil {
		return nil, s.listErr
	}
	return &templates.Versions{Source: kitAddress, Versions: []templates.Version{{Version: s.version, Tag: s.version, Commit: commitOf(s.version)}}}, nil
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

func TestTemplateRequestsSelectTheFirstHostOfferingTheCredential(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil, nil)
	f.server.opts.Registry = &registry.Registry{Data: f.data, Hosts: c, Root: f.server.opts.Root}
	a, b, z := agentTemplates("1.0.0"), agentTemplates("1.1.0"), agentTemplates("1.2.0")
	connect := func(name string, svc *agentTemplateFixture, apps ...agentprotocol.Credential) {
		connectHost(t, c, name, agent.HostRequests{Templates: registry.AgentChecks{Templates: svc, Credentials: acceptAll{}}}, apps, nil, nil)
	}
	connect("z-host", z, agentprotocol.Credential{GitHubApp: "kit-app"})
	connect("a-host", a, agentprotocol.Credential{GitHubApp: "different"})
	connect("b-host", b, agentprotocol.Credential{GitHubApp: "KIT-APP"})
	resp, body := f.do(t, http.MethodPost, "/api/templates/addresses", `{"address":"`+kitAddress+`@1.1.0"}`)
	if resp.StatusCode != 200 || strings.TrimSpace(string(body)) != `{"url":"`+kitAddress+`"}` || a.lists.Load() != 0 {
		t.Fatalf("read address only: %d %s", resp.StatusCode, body)
	}
	resp, body = f.do(t, http.MethodPost, "/api/templates", `{"name":"Kit","address":"`+kitAddress+`","credential":{"githubApp":"kit-app"}}`)
	if resp.StatusCode != 201 || decode[Template](t, body).CurrentVersion != "1.1.0" || a.lists.Load() != 0 || z.lists.Load() != 0 {
		t.Fatalf("selected host: %d %s (list calls a=%d b=%d z=%d)", resp.StatusCode, body, a.lists.Load(), b.lists.Load(), z.lists.Load())
	}
	resp, body = f.do(t, http.MethodPut, "/api/templates/kit/credential", `{"credential":{"githubApp":"missing"}}`)
	if resp.StatusCode != 503 || decode[checkBody](t, body).Error.Kind != "host-unavailable" {
		t.Fatalf("unavailable credential: %d %s", resp.StatusCode, body)
	}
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
	c := hostController(t, f, nil, nil)
	f.server.opts.Registry = &registry.Registry{Data: f.data, Hosts: c, Root: f.server.opts.Root}
	service := agentTemplates("1.1.0")
	app, err := githubapp.New(githubapp.Options{Server: "https://git.example.invalid", AppID: 1, Signer: unusedSigner{}})
	if err != nil {
		t.Fatal(err)
	}
	creds := &gitcreds.Source{Apps: githubapp.Apps{{Name: "kit-app", Server: "https://git.example.invalid", Minter: app}}}
	connectHost(t, c, "local", agent.HostRequests{Templates: registry.AgentChecks{Templates: service, Credentials: creds}}, []agentprotocol.Credential{{GitHubApp: "kit-app"}}, nil, nil)
	resp, body := f.do(t, http.MethodPost, "/api/templates", `{"name":"Kit","address":"`+kitAddress+`"}`)
	if got := decode[checkBody](t, body); resp.StatusCode != 422 || got.Error.Kind != "template-check-failed" || got.Error.Check != "credential" || service.lists.Load() != 0 {
		t.Fatalf("new registration without required App: %d %s", resp.StatusCode, body)
	}
	if _, err := f.data.RegisterTemplate(t.Context(), store.Template{Name: "Earlier", Address: kitAddress, Source: kitAddress, CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}, nil); err != nil {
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
	c := hostController(t, f, nil, nil)
	f.server.opts.Registry = &registry.Registry{Data: f.data, Hosts: c, Root: f.server.opts.Root}
	service := agentTemplates("1.1.0")
	service.listErr = &templates.Error{Status: 422, Kind: "template-not-found", Message: "private Git URL"}
	connectHost(t, c, "local", agent.HostRequests{Templates: registry.AgentChecks{Templates: service}}, nil, nil, nil)
	resp, body := f.do(t, http.MethodPost, "/api/templates", `{"name":"Kit","address":"`+kitAddress+`"}`)
	if got := decode[checkBody](t, body).Error; resp.StatusCode != 422 || got.Kind != "template-check-failed" || got.Check != "fetch" || strings.Contains(got.Message, "private Git URL") {
		t.Fatalf("registration refusal: %d %s", resp.StatusCode, body)
	}
	if _, err := f.data.RegisterTemplate(t.Context(), store.Template{Name: "Earlier", Address: kitAddress, Source: kitAddress, CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}, nil); err != nil {
		t.Fatal(err)
	}
	resp, body = f.do(t, http.MethodPost, "/api/templates/earlier/version-checks", "")
	if check := decode[Template](t, body).LastCheck; resp.StatusCode != 200 || check == nil || check.Failure == nil || *check.Failure != store.CheckTemplateNotFound {
		t.Fatalf("version check refusal: %d %s", resp.StatusCode, body)
	}
}

func TestTemplateScheduleWaitsForAHostAndUsesTheWorkspaceHost(t *testing.T) {
	f := newFixture(t, nil)
	locate := func(_ context.Context, name string) (string, error) {
		if name != "alpha" {
			return "", errors.New("unexpected workspace")
		}
		return "z-host", nil
	}
	c := hostController(t, f, locate, nil)
	r := &registry.Registry{Data: f.data, Hosts: c, Root: f.server.opts.Root}
	if err := f.data.Update(t.Context(), func(tx *store.Tx) error { return tx.AddWorkspace("alpha") }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.RegisterTemplate(t.Context(), store.Template{Name: "Earlier", Address: kitAddress, Source: kitAddress, CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}, map[string]store.AppliedVersion{"alpha": {}}); err != nil {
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
	connectHost(t, c, "z-host", agent.HostRequests{Templates: registry.AgentChecks{Templates: z}}, nil, nil, nil)
	connectHost(t, c, "a-host", agent.HostRequests{Templates: registry.AgentChecks{Templates: a}}, nil, nil, nil)
	tick()
	if !await(func() bool { return read().Newest() == "1.2.0" }) || a.lists.Load() != 0 {
		t.Fatalf("the schedule did not use the workspace host: a=%d z=%d", a.lists.Load(), z.lists.Load())
	}
}

func TestPolicyAndCredentialRequestsReadTheConnectedHosts(t *testing.T) {
	f := newFixture(t, nil)
	c := hostController(t, f, nil, nil)
	policiesA := &policyFixture{policies: []operator.Policy{{Name: "alpha", ValueNames: []string{"identity"}}}}
	policiesB := &policyFixture{policies: []operator.Policy{{Name: "beta"}}}
	creds := &gitcreds.Source{Apps: githubapp.Apps{{Name: "git-app", Server: "https://git.example.invalid"}}, Socket: filepath.Join(t.TempDir(), "absent.sock")}
	connectHost(t, c, "a-host", agent.HostRequests{Policies: policiesA, Credentials: creds}, nil, nil, nil)
	stop := connectHost(t, c, "b-host", agent.HostRequests{Policies: policiesB, Credentials: creds}, nil, nil, nil)
	resp, body := f.do(t, http.MethodGet, "/api/policies", "")
	got := decode[struct{ Policies []policyRow }](t, body)
	if resp.StatusCode != 200 || len(got.Policies) != 2 || !got.Policies[0].InGrant || got.Policies[0].Name != "alpha" || got.Policies[0].NotGrantedOn == nil || !slices.Equal(*got.Policies[0].NotGrantedOn, []string{"b-host"}) {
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
