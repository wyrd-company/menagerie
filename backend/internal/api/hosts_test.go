package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/backuprepos"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// testKey is a new SSH key, whose fingerprint has a slash when slashed says so.
func testKey(t *testing.T, slashed bool) (key ssh.Signer, fingerprint string) {
	t.Helper()
	for i := range 1000 {
		key, _, err := agentsession.LoadOrCreateKey(filepath.Join(t.TempDir(), fmt.Sprint(i)))
		if err != nil {
			t.Fatal(err)
		}
		if fingerprint := ssh.FingerprintSHA256(key.PublicKey()); strings.Contains(fingerprint, "/") == slashed {
			return key, fingerprint
		}
	}
	t.Fatal("no such key")
	return nil, ""
}

// members are those of a JSON object, sorted.
func members(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var of map[string]json.RawMessage
	if err := json.Unmarshal(raw, &of); err != nil {
		t.Fatal(err)
	}
	return joinSorted(slices.Collect(maps.Keys(of)))
}

// TestAHostIsApprovedReplacedAndRemovedThroughTheAPI follows a host from the first dial of its
// agent, over a real SSH connection, until it is removed, with each refusal on the way.
func TestAHostIsApprovedReplacedAndRemovedThroughTheAPI(t *testing.T) {
	data, err := store.Open(filepath.Join(t.TempDir(), "menagerie.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	if _, err := data.NameOwnHost(t.Context(), "own"); err != nil {
		t.Fatal(err)
	}
	hostKey, _ := testKey(t, false)
	ctx, stop := context.WithCancel(context.Background())
	hosts, err := controller.New(ctx, controller.Options{Version: "1.0.0", Data: data, HostKey: hostKey, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- hosts.Serve(listener) }()
	defer func() { stop(); hosts.Wait(); <-served }()
	web := httptest.NewServer(New(Options{Data: data, Hosts: hosts}))
	defer web.Close()
	f := &fixture{http: web}

	list := func() (out struct {
		ControllerHostKey string
		Hosts, Pending    []json.RawMessage
	}) {
		t.Helper()
		resp, body := f.do(t, http.MethodGet, "/api/hosts", "")
		if resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, body)
		}
		if got := members(t, body); got != "controllerHostKey\nhosts\npending" {
			t.Errorf("the answer has the members %q", got)
		}
		return decode[struct {
			ControllerHostKey string
			Hosts, Pending    []json.RawMessage
		}](t, body)
	}
	// is compares the hosts and the pending keys of the list with these.
	is := func(what string, wantHosts, wantPending string) {
		t.Helper()
		got := list()
		var hosts, pending []string
		for _, h := range got.Hosts {
			hosts = append(hosts, string(h))
		}
		for _, p := range got.Pending {
			pending = append(pending, string(p))
		}
		if strings.Join(hosts, "\n") != wantHosts || strings.Join(pending, "\n") != wantPending {
			t.Fatalf("%s: the hosts are\n%s\nnot\n%s\nand pending are\n%s\nnot\n%s", what, strings.Join(hosts, "\n"), wantHosts, strings.Join(pending, "\n"), wantPending)
		}
	}
	answers := func(method, path, body string, status int, kind, message string) {
		t.Helper()
		resp, got := f.do(t, method, path, body)
		if kind == "" {
			if resp.StatusCode != status || len(got) != 0 {
				t.Errorf("%s %s: %d %s, not %d", method, path, resp.StatusCode, got, status)
			}
			return
		}
		if e := decode[checkBody](t, got).Error; resp.StatusCode != status || e.Kind != kind || !strings.Contains(e.Message, message) {
			t.Errorf("%s %s: %d %s, not %d %s with %q", method, path, resp.StatusCode, got, status, kind, message)
		}
	}
	const own = `{"name":"own","fingerprint":null,"connected":false,"reportedAt":null,"updateNeeded":false,"menagerieVersion":null,"architecture":null,"freeBytes":null,"credentials":null,"workspaces":[],"nameTaken":[],"copies":[],"takeover":null}`
	silent := func(fingerprint string, workspaces string) string {
		return own + "\n" + `{"name":"site-b","fingerprint":"` + fingerprint + `","connected":false,"reportedAt":null,"updateNeeded":false,"menagerieVersion":null,"architecture":null,"freeBytes":null,"credentials":null,"workspaces":[` + workspaces + `],"nameTaken":[],"copies":[],"takeover":null}`
	}
	waits := func(name, fingerprint string, replaces bool) string {
		return fmt.Sprintf(`{"name":%q,"fingerprint":%q,"address":"127.0.0.1","replaces":%t}`, name, fingerprint, replaces)
	}

	if got := list().ControllerHostKey; got != ssh.FingerprintSHA256(hostKey.PublicKey()) {
		t.Errorf("the controller's key is %q", got)
	}
	is("nobody dialed", own, "")

	first, one := testKey(t, true)
	second, two := testKey(t, false)
	dial := func(name string, key ssh.Signer) (io.ReadWriteCloser, error) {
		return agentsession.SSH{Address: listener.Addr().String(), HostKey: hosts.HostKey(), Name: name, Key: key}.Dial(t.Context())
	}
	refused := func(name string, key ssh.Signer) {
		t.Helper()
		if _, err := dial(name, key); !errors.Is(err, agentsession.ErrNotApproved) {
			t.Fatalf("the agent gets %v", err)
		}
	}
	const approvals = "/api/hosts/site-b/approvals"
	key := func(fingerprint string) string { return `{"fingerprint":"` + fingerprint + `"}` }

	refused("site-b", first)
	is("a key is pending", own, waits("site-b", one, false))
	for _, body := range []string{``, `{}`, `{"fingerprint":""}`, `{"fingerprint":1}`, `{"key":"x"}`, key(one) + key(one)} {
		answers(http.MethodPost, approvals, body, 400, "invalid-request", "")
	}
	answers(http.MethodPost, approvals, key(two), 404, "unknown-host", "")
	answers(http.MethodPost, "/api/hosts/site-c/approvals", key(one), 404, "unknown-host", "")
	is("nothing was approved", own, waits("site-b", one, false))

	// A rejection, and the same once more. The agent dials again.
	reject := approvals + "/" + url.PathEscape(one)
	answers(http.MethodDelete, reject, "", 204, "", "")
	is("it is rejected", own, "")
	answers(http.MethodDelete, reject, "", 204, "", "")
	refused("site-b", first)
	is("it dials again", own, waits("site-b", one, false))

	answers(http.MethodPost, approvals, key(one), 204, "", "")
	is("it is approved", silent(one, ""), "")
	answers(http.MethodPost, approvals, key(one), 204, "", "")
	answers(http.MethodDelete, reject, "", 404, "unknown-host", "")
	is("and asked for again", silent(one, ""), "")
	conn, err := dial("site-b", first)
	if err != nil {
		t.Fatalf("the approved agent gets %v", err)
	}
	conn.Close()

	// Another key takes its place, with the workspaces.
	if err := data.Update(t.Context(), func(tx *store.Tx) error { return tx.AddWorkspace("alpha", "site-b") }); err != nil {
		t.Fatal(err)
	}
	refused("site-b", second)
	is("another key has the name", silent(one, `"alpha"`), waits("site-b", two, true))
	answers(http.MethodPost, approvals, key(two), 204, "", "")
	is("it replaced the first", silent(two, `"alpha"`), "")
	refused("site-b", first)
	is("which is unknown", silent(two, `"alpha"`), waits("site-b", one, true))

	answers(http.MethodDelete, "/api/hosts/site-b", "", 409, "host-in-use", "alpha")
	if err := data.Update(t.Context(), func(tx *store.Tx) error {
		return errors.Join(tx.RemoveWorkspace("alpha"), tx.BeginCreate(store.Create{Workspace: "beta", Host: "site-b", Job: "job", Process: "process"}, "", ""))
	}); err != nil {
		t.Fatal(err)
	}
	answers(http.MethodDelete, "/api/hosts/site-b", "", 409, "host-in-use", "beta")
	if err := data.Update(t.Context(), func(tx *store.Tx) error { return tx.RemoveWorkspace("beta") }); err != nil {
		t.Fatal(err)
	}
	answers(http.MethodDelete, "/api/hosts/site-b", "", 204, "", "")
	is("it is removed", own, waits("site-b", one, false))
	answers(http.MethodDelete, "/api/hosts/site-b", "", 204, "", "")
	refused("site-b", second)
	is("its key is unknown", own, waits("site-b", one, false)+"\n"+waits("site-b", two, false))

	// Nobody takes the place of the controller's own host.
	refused("own", second)
	is("a key has the own name", own, waits("own", two, true)+"\n"+waits("site-b", one, false)+"\n"+waits("site-b", two, false))
	answers(http.MethodPost, "/api/hosts/own/approvals", key(two), 409, "host-in-use", "another name")
	answers(http.MethodDelete, "/api/hosts/own", "", 409, "host-in-use", "own")
	answers(http.MethodDelete, "/api/hosts/own/approvals/"+url.PathEscape(two), "", 204, "", "")
	is("as before", own, waits("site-b", one, false)+"\n"+waits("site-b", two, false))
}

// TestAHostOfTheListHasItsDocumentedMembers compares the list with the OpenAPI definition.
func TestAHostOfTheListHasItsDocumentedMembers(t *testing.T) {
	doc := loadOpenAPI(t)
	for schema, row := range map[string]any{"Host": hostRow{}, "PendingHost": pendingRow{}} {
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		if a, b := joinSorted(slices.Collect(maps.Keys(doc.Components.Schemas[schema].Properties))), members(t, raw); a != b {
			t.Errorf("%s documented:\n%s\n\nencoded:\n%s", schema, a, b)
		}
	}
}

// TestAHostThatDoesNotAnswerIsShownAtOnce lists the hosts while one says nothing of what it
// is asked.
func TestAHostThatDoesNotAnswerIsShownAtOnce(t *testing.T) {
	f := newFixture(t, nil)
	word := newWord(t, f, "site-b")
	word.hangs = true
	word.connect()
	began := time.Now()
	resp, body := f.do(t, http.MethodGet, "/api/hosts", "")
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"name":"site-b","fingerprint":null,"connected":true`) || time.Since(began) > 5*time.Second {
		t.Errorf("after %v: %d %s", time.Since(began), resp.StatusCode, body)
	}
}

// word is an agent that says what each request needs, and whose key can be retired in the
// moment before the controller gets its word.
type word struct {
	*testing.T
	f    *fixture
	host string
	// retires has the key of the host be another by the time that the answer arrives.
	retires, hangs bool
	mu             sync.Mutex
	asked          []string
}

func newWord(t *testing.T, f *fixture, host string) *word { return &word{T: t, f: f, host: host} }

func (w *word) connect() {
	w.Helper()
	if err := w.f.data.AddHost(w.Context(), w.host); err != nil {
		w.Fatal(err)
	}
	hosts := w.f.server.opts.Hosts
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		agentsession.Run(ctx, agentsession.AgentOptions{
			Dial: hosts.Pipe(w.host), Handler: agentsession.Handler{Answer: w.answer},
			Hello: func() agentprotocol.Hello {
				return agentprotocol.Hello{At: time.Now(), ProcessID: agentprotocol.NewID(), Host: agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces", Credentials: []agentprotocol.Credential{{GitHubApp: "app"}}}}
			},
		})
	}()
	w.Cleanup(func() { stop(); <-done })
	opened, cancel := context.WithTimeout(w.Context(), 10*time.Second)
	defer cancel()
	if err := hosts.AwaitHost(opened, w.host); err != nil {
		w.Fatal(err)
	}
}

func (w *word) answer(ctx context.Context, _ *agentsession.Session, params agentprotocol.Params) (agentprotocol.Result, error) {
	if p, ok := params.(agentprotocol.Assign); ok {
		return agentprotocol.AssignResult{Revision: p.Revision}, nil
	}
	if w.hangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if _, ok := params.(agentprotocol.Credentials); ok {
		return agentprotocol.CredentialsResult{}, nil
	}
	w.mu.Lock()
	w.asked = append(w.asked, params.Method())
	w.mu.Unlock()
	if w.retires {
		if err := w.f.data.Update(ctx, func(tx *store.Tx) error { return tx.SetKey(w.host, "SHA256:another") }); err != nil {
			w.Error(err)
		}
	}
	const commit = "c110000000000000000000000000000000000000"
	switch p := params.(type) {
	case agentprotocol.Policies:
		return agentprotocol.PoliciesResult{Grant: &agentprotocol.Grant{Agents: []string{w.host}, Policies: []string{"*"}, Actions: []string{"read"}}, Policies: []agentprotocol.Policy{{Name: "read", ValueNames: []string{}}}}, nil
	case agentprotocol.ReadTemplateAddress:
		return agentprotocol.ReadTemplateAddressResult{Source: p.Address, Base: p.Address, URL: p.Address}, nil
	case agentprotocol.CheckTemplate:
		out := agentprotocol.CheckTemplateResult{Source: p.Address, Versions: []agentprotocol.FoundVersion{{Version: "1.1.0", Tag: "1.1.0", Commit: commit}}}
		if p.Ref != nil {
			out.Check = &agentprotocol.VersionCheck{Commit: commit, Definition: true}
		}
		return out, nil
	case agentprotocol.CheckBackupRepository:
		return agentprotocol.CheckBackupRepositoryResult{}, nil
	case agentprotocol.StartJob:
		return nil, &agentprotocol.Error{Kind: "workspace-busy", Message: "busy"}
	}
	return nil, errors.New("not asked in this test")
}

// decided is all that managers have decided, as the data have it.
func decided(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var out strings.Builder
	for _, table := range []string{"policy_settings", "workspace_policies", "templates", "template_versions", "backup_repositories", "workspaces"} {
		rows, err := db.Query(`SELECT * FROM ` + table + ` ORDER BY 1, 2`)
		if err != nil {
			t.Fatal(err)
		}
		names, _ := rows.Columns()
		for rows.Next() {
			row := make([]any, len(names))
			into := make([]any, len(names))
			for i := range row {
				into[i] = &row[i]
			}
			if err := rows.Scan(into...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&out, table, row)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
	return out.String()
}

// TestNothingIsStoredOnTheWordOfARetiredAgent makes each request that asks an agent and stores
// what follows from the answer. Once it does so in vain: between the answer and the change
// the agent's key is retired. The manager hears that the host is lost, and nothing is stored.
func TestNothingIsStoredOnTheWordOfARetiredAgent(t *testing.T) {
	for name, c := range map[string]struct{ method, path, body, asks string }{
		"the policies of a workspace":           {http.MethodPut, "/api/workspaces/sample/policies", `{"policies":["read"],"revision":0}`, "policies"},
		"the policy settings":                   {http.MethodPut, "/api/policies/settings", `{"required":["read"],"groups":[],"revision":0}`, "policies"},
		"a create":                              {http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"fresh","templateId":"earlier","backupRepositoryId":"one","policies":["read"]}`, "policies"},
		"a template":                            {http.MethodPost, "/api/templates", `{"name":"Kit","address":"https://git.example.invalid/kit","credential":null}`, "check-template"},
		"a new version of a template":           {http.MethodPost, "/api/templates/earlier/upgrades", `{"version":"1.1.0"}`, "check-template"},
		"the credential of a template":          {http.MethodPut, "/api/templates/checked/credential", `{"credential":{"githubApp":"app"}}`, "check-template"},
		"a version check":                       {http.MethodPost, "/api/templates/earlier/version-checks", ``, "check-template"},
		"a backup repository":                   {http.MethodPost, "/api/backup-repositories", `{"name":"Two","url":"https://git.example.invalid/two.git","credential":null}`, "check-backup-repository"},
		"the credential of a backup repository": {http.MethodPut, "/api/backup-repositories/one/credential", `{"credential":{"githubApp":"app"}}`, "check-backup-repository"},
	} {
		for how, retires := range map[string]bool{"while it speaks for its host": false, "once it is retired": true} {
			t.Run(name+"/"+how, func(t *testing.T) {
				t.Parallel()
				data, err := store.Open(filepath.Join(t.TempDir(), "menagerie.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = data.Close() })
				f := &fixture{server: New(Options{Data: data}), data: data}
				hosts := hostController(t, f, nil)
				f.server.opts.Registry = &registry.Registry{Data: data, Hosts: hosts}
				f.server.opts.Backups = &backuprepos.Registry{Data: data, HostCheck: hosts.CheckBackupRepository}
				w := newWord(t, f, "site-b")
				w.retires = retires
				w.connect()
				version := store.Version{Version: "1.1.0", Tag: "1.1.0", Commit: "c110000000000000000000000000000000000000"}
				for _, tpl := range []store.Template{
					{Name: "Earlier", CurrentVersion: "1.0.0", CurrentTag: "1.0.0"},
					{Name: "Checked", CurrentVersion: "1.1.0", CurrentTag: "1.1.0", CurrentCommit: version.Commit},
				} {
					tpl.Address, tpl.Source, tpl.Versions, tpl.CheckedAt = "https://git.example.invalid/"+tpl.Name, "https://git.example.invalid/"+tpl.Name, []store.Version{version}, time.Unix(1, 0)
					if _, err := data.RegisterTemplate(t.Context(), tpl); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := data.RegisterBackupRepository(t.Context(), store.BackupRepository{Name: "One", URL: "https://git.example.invalid/one.git"}); err != nil {
					t.Fatal(err)
				}
				if err := data.Update(t.Context(), func(tx *store.Tx) error {
					return errors.Join(tx.AddWorkspace("sample", "site-b"), tx.SetReport("site-b", "sample", store.Report{State: store.StateStopped}))
				}); err != nil {
					t.Fatal(err)
				}
				before := decided(t, data.Path())
				got := policyCall(f.server, c.method, c.path, c.body)
				after := decided(t, data.Path())
				w.mu.Lock()
				defer w.mu.Unlock()
				if !slices.Contains(w.asked, c.asks) {
					t.Fatalf("the agent is asked for %v: %d %s", w.asked, got.Code, got.Body)
				}
				if !retires {
					if after == before && name != "a create" {
						t.Errorf("nothing was stored: %d %s", got.Code, got.Body)
					}
					if got.Code >= 300 && name != "a create" {
						t.Errorf("%d %s", got.Code, got.Body)
					}
					if name == "a create" && !slices.Contains(w.asked, "start-job") {
						t.Errorf("the create did not begin: %d %s", got.Code, got.Body)
					}
					return
				}
				if e := decode[checkBody](t, got.Body.Bytes()).Error; got.Code != http.StatusServiceUnavailable || e.Kind != KindHostOffline {
					t.Errorf("the manager gets %d %s", got.Code, got.Body)
				}
				if after != before {
					t.Errorf("on the word of a retired agent the data has\n%s\nand before\n%s", after, before)
				}
			})
		}
	}
}
