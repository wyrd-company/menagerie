package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/registrycreds"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// fakeRuntime records the folders it is asked about and can hold an
// operation until released.
type fakeRuntime struct {
	mu        sync.Mutex
	statuses  map[string]devcontainer.Status
	statusErr error
	asked     []string
	hold      chan struct{}
	entered   chan string
	ctxErr    chan error
	fail      error
}

func (f *fakeRuntime) Status(_ context.Context, folder string) (devcontainer.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, folder)
	if f.statusErr != nil {
		return devcontainer.Status{}, f.statusErr
	}
	if s, ok := f.statuses[folder]; ok {
		return s, nil
	}
	return devcontainer.Status{State: devcontainer.StateNoContainer}, nil
}

// fails has each question for a status fail from now on, which the agent asks too.
func (f *fakeRuntime) fails(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusErr = err
}

func (f *fakeRuntime) op(name string) func(context.Context, string, devcontainer.Progress) error {
	return func(ctx context.Context, folder string, p devcontainer.Progress) error {
		p.Phase(name)
		fmt.Fprintf(p.Log(""), "%s %s\n", name, filepath.Base(folder))
		if f.entered != nil {
			f.entered <- folder
		}
		if f.hold != nil {
			<-f.hold
		}
		if f.ctxErr != nil {
			f.ctxErr <- ctx.Err()
		}
		return f.fail
	}
}

func (f *fakeRuntime) Start(ctx context.Context, folder string, p devcontainer.Progress) error {
	return f.op("start")(ctx, folder, p)
}
func (f *fakeRuntime) Stop(ctx context.Context, folder string, p devcontainer.Progress) error {
	return f.op("stop")(ctx, folder, p)
}
func (f *fakeRuntime) Rebuild(ctx context.Context, folder string, p devcontainer.Progress) error {
	return f.op("rebuild")(ctx, folder, p)
}

// fakeInterviews answers with reply or refusal, and takes a cancellation when
// waiting.
type fakeInterviews struct {
	mu      sync.Mutex
	reply   json.RawMessage
	refusal error
	waiting bool
	// cancelled ends the job that waits.
	cancelled chan struct{}
}

func (i *fakeInterviews) Answer(context.Context, string, json.RawMessage, json.RawMessage) (json.RawMessage, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.reply, i.refusal
}

func (i *fakeInterviews) Cancel(string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.waiting {
		return false
	}
	i.waiting = false
	close(i.cancelled)
	return true
}

type fixture struct {
	// own is the data of the agent, and binding what it reads of a workspace's binding.
	own     *agentstore.Store
	binding func(context.Context, string) (agentprotocol.Binding, error)
	// application applies the policies of a workspace.
	application *selectionApplication
	agent       *agent.Agent
	root        string
	rt          *fakeRuntime
	manager     *jobs.Manager
	server      *Server
	http        *httptest.Server
	tokens      *fakeMinter
	data        *store.Store
	// hostOptions, operations and interviews are those of the agent, and stopLocal
	// ends it.
	hostOptions agent.HostRequests
	operations  agent.Operations
	interviews  *fakeInterviews
	stopLocal   func()
	// network is what the agent of this host reaches the controller over.
	network *controllertest.Network
}

func fixtureJobCredentials() gitcreds.ChoiceSource {
	return offeredCredentials{
		apps: []gitcreds.App{{Name: "example-org", Server: "https://github.com"}},
		keys: []gitcreds.Key{{PublicKey: "ssh-ed25519 AAAA"}},
	}
}

func newFixture(t *testing.T, ui fsFS) *fixture {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"beta", "alpha", "gamma"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	root, err := workspace.NewRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{statuses: map[string]devcontainer.Status{
		dir + "/alpha": {State: devcontainer.StateRunning, ContainerID: "c-alpha"},
		dir + "/beta":  {State: devcontainer.StateStopped, ContainerID: "c-beta"},
		// A container labelled for a path outside the root is never asked for.
		"/elsewhere/outsider": {State: devcontainer.StateRunning, ContainerID: "c-outsider"},
	}}
	own := controllertest.AgentData(t)
	manager := jobs.NewManager(context.Background(), jobs.Options{Place: agent.Places(own, root)})
	tokens := &fakeMinter{}
	data, err := store.Open(filepath.Join(t.TempDir(), "menagerie.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	operations, interviews := agent.ContainerOperations(root, func(agentprotocol.Assignment) agent.ContainerRuntime { return rt }), &fakeInterviews{}
	opts := Options{Data: data}
	if ui != nil {
		opts.UI = ui
	}
	server := New(opts)
	hs := httptest.NewServer(server)
	t.Cleanup(hs.Close)
	f := &fixture{root: dir, rt: rt, manager: manager, server: server, http: hs, tokens: tokens, data: data, own: own, application: &selectionApplication{}, operations: operations, interviews: interviews,
		hostOptions: agent.HostRequests{Root: root, Status: rt, PairingTokens: tokens, Credentials: fixtureJobCredentials()}}
	operations[agentprotocol.OperationApplyPolicies] = func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
		folder, err := agent.ExistingFolder(root, command.Assignment.Workspace)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, run *jobs.Run) error {
			if err := f.application.ApplyPolicies(folder); err != nil {
				return err
			}
			return f.own.Applied(ctx, command.Assignment.Workspace, command.Assignment.SelectionRevision)
		}, nil
	}
	// The host of the agent in the controller's process, as with one host.
	if _, err := data.NameOwnHost(t.Context(), "local"); err != nil {
		t.Fatal(err)
	}
	f.network = &controllertest.Network{Name: "local"}
	f.network.Reach(hostController(t, f, nil))
	f.connectLocal(t)
	return f
}

// connectLocal connects the agent of the fixture's host, which runs its jobs. It
// replaces the one before.
func (f *fixture) connectLocal(t *testing.T) {
	t.Helper()
	if f.stopLocal != nil {
		f.stopLocal()
	}
	f.stopLocal = f.connect(t, "local", f.network.Dial, nil)
}

// connect connects the agent of a host that has the fixture's jobs and answers with
// its host options.
func (f *fixture) connect(t *testing.T, host string, dial agentsession.Dial, logf func(string, ...any)) func() {
	t.Helper()
	stop, a := connectAgent(t, f.server.opts.Hosts, host, agent.Options{HostRequests: f.hostOptions, Jobs: f.manager, Operations: f.operations, Interviews: f.interviews,
		Data: f.own, Binding: f.binding, Logf: logf}, dial, logf)
	f.agent = a
	return stop
}

// look has the agent of the fixture's host look at it, and waits until the controller
// knows what it found.
func (f *fixture) look(t *testing.T) {
	t.Helper()
	controllertest.Recorded(t, f.data, "local", f.agent, f.own)
}

func (f *fixture) usePolicies(t *testing.T, source agent.PolicySource) {
	t.Helper()
	f.hostOptions.Policies = source
	f.connectLocal(t)
}

// register registers what a create of a workspace names: the template sample and
// the backup repository Backups.
func (f *fixture) register(t *testing.T) {
	t.Helper()
	if _, err := f.data.RegisterTemplate(t.Context(), store.Template{Name: "Sample", Address: "gh:example-org/sample", Source: "github.com/example-org/sample",
		RunnerImage: "runner:sample", Credential: store.Credential{App: "example-org"}, CurrentVersion: "1.0.0", CurrentTag: "1.0.0", CurrentCommit: strings.Repeat("a", 40)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.RegisterBackupRepository(t.Context(), store.BackupRepository{Name: "Backups", URL: "https://github.com/example-org/backups.git", Credential: store.Credential{Key: "ssh-ed25519 AAAA"}}); err != nil {
		t.Fatal(err)
	}
}

// backsUp has the data say where a workspace backs up to.
func (f *fixture) backsUp(t *testing.T, workspace, id string) {
	t.Helper()
	if err := f.data.Update(t.Context(), func(tx *store.Tx) error { return tx.SetWorkspaceBackupRepository(workspace, id) }); err != nil {
		t.Fatal(err)
	}
}

// moves gives a workspace of the fixture's host to another, without its agent.
func (f *fixture) moves(t *testing.T, workspace, host string) {
	t.Helper()
	if err := errors.Join(f.data.AddHost(t.Context(), host), f.data.Update(t.Context(), func(tx *store.Tx) error {
		return errors.Join(tx.RemoveWorkspace(workspace), tx.AddWorkspace(workspace, host))
	})); err != nil {
		t.Fatal(err)
	}
}

// holds is what Wyrwood says of a binding.
func holds(policies ...string) func(context.Context, string) (agentprotocol.Binding, error) {
	return func(context.Context, string) (agentprotocol.Binding, error) {
		return agentprotocol.Binding{Policies: policies}, nil
	}
}

// settle waits until every job has ended, also at the controller.
func (f *fixture) settle(t *testing.T) {
	t.Helper()
	controllertest.Settle(t, f.server.opts.Hosts, f.manager)
}

type fsFS = fstest.MapFS

func (f *fixture) do(t *testing.T, method, path, body string, header ...string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, f.http.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	// What never answers fails its test, and not the package after its time.
	client := http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func decode[T any](t *testing.T, data []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return v
}

type errorBody struct {
	Error struct {
		Kind        string `json:"kind"`
		Message     string `json:"message"`
		ActiveJobID string `json:"activeJobId"`
	} `json:"error"`
}

// Report times can advance between reads while the rest of a row stays the same.
var workspaceReportTime = regexp.MustCompile(`"reportedAt":"[^"]+"`)

func withoutReportTime(data string) string {
	return workspaceReportTime.ReplaceAllString(data, `"reportedAt":null`)
}

func TestListWorkspacesJoinsFoldersOnly(t *testing.T) {
	f := newFixture(t, nil)
	if err := os.Mkdir(filepath.Join(f.root, ".shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.look(t)
	resp, data := f.do(t, "GET", "/api/workspaces", "")
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	want := `{"workspaces":[` +
		`{"host":{"name":"local","connected":true,"reportedAt":null},"policies":[],"selectionRevision":0,"appliedRevision":0,"applyFailure":null,"selectionImported":true,"xolotlKey":null,"needsChoice":[],"template":null,"backupRepository":null,"appliedVersion":null,"appliedCommit":null,"needsUpgrade":false,"name":"alpha","state":"running","containerId":"c-alpha","activeJob":null,"copies":[]},` +
		`{"host":{"name":"local","connected":true,"reportedAt":null},"policies":[],"selectionRevision":0,"appliedRevision":0,"applyFailure":null,"selectionImported":true,"xolotlKey":null,"needsChoice":[],"template":null,"backupRepository":null,"appliedVersion":null,"appliedCommit":null,"needsUpgrade":false,"name":"beta","state":"stopped","containerId":"c-beta","activeJob":null,"copies":[]},` +
		`{"host":{"name":"local","connected":true,"reportedAt":null},"policies":[],"selectionRevision":0,"appliedRevision":0,"applyFailure":null,"selectionImported":true,"xolotlKey":null,"needsChoice":[],"template":null,"backupRepository":null,"appliedVersion":null,"appliedCommit":null,"needsUpgrade":false,"name":"gamma","state":"no-container","containerId":null,"activeJob":null,"copies":[]}]}`
	if strings.TrimSpace(withoutReportTime(string(data))) != want {
		t.Fatalf("got %s", data)
	}
	f.rt.mu.Lock()
	defer f.rt.mu.Unlock()
	slices.Sort(f.rt.asked)
	if got := strings.Join(slices.Compact(f.rt.asked), ","); got != f.root+"/alpha,"+f.root+"/beta,"+f.root+"/gamma" {
		t.Fatalf("asked %s", got)
	}
}

// A workspace in Menagerie's data whose folder is gone and that still holds a
// container name or a Xolotl key is listed as no-folder, with no container, in
// name order; one that holds neither leaves the data, and a folder listed for
// the first time joins it. The policies of one that was not in the data are those of its
// binding, which nobody reads while it has no folder.
func TestListWorkspacesShowsAWorkspaceWithNoFolderThatHoldsSomething(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	if err := f.own.HoldName(ctx, "bound", "container-bound", "sample-host", true); err != nil {
		t.Fatal(err)
	}
	if err := f.own.HoldKey(ctx, "keyed", agentstore.Key{Policy: "host-sample", Name: "keyed"}); err != nil {
		t.Fatal(err)
	}
	if err := f.data.Update(ctx, func(tx *store.Tx) error { return tx.AddWorkspace("empty", "local") }); err != nil {
		t.Fatal(err)
	}
	f.binding = holds()
	f.connectLocal(t)
	resp, data := f.do(t, "GET", "/api/workspaces", "")
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	want := `{"workspaces":[` +
		`{"host":{"name":"local","connected":true,"reportedAt":null},"policies":[],"selectionRevision":0,"appliedRevision":0,"applyFailure":null,"selectionImported":true,"xolotlKey":null,"needsChoice":[],"template":null,"backupRepository":null,"appliedVersion":null,"appliedCommit":null,"needsUpgrade":false,"name":"alpha","state":"running","containerId":"c-alpha","activeJob":null,"copies":[]},` +
		`{"host":{"name":"local","connected":true,"reportedAt":null},"policies":[],"selectionRevision":0,"appliedRevision":0,"applyFailure":null,"selectionImported":true,"xolotlKey":null,"needsChoice":[],"template":null,"backupRepository":null,"appliedVersion":null,"appliedCommit":null,"needsUpgrade":false,"name":"beta","state":"stopped","containerId":"c-beta","activeJob":null,"copies":[]},` +
		`{"host":{"name":"local","connected":true,"reportedAt":null},"policies":[],"selectionRevision":0,"appliedRevision":null,"applyFailure":null,"selectionImported":false,"xolotlKey":null,"needsChoice":[],"template":null,"backupRepository":null,"appliedVersion":null,"appliedCommit":null,"needsUpgrade":false,"name":"bound","state":"no-folder","containerId":null,"activeJob":null,"copies":[]},` +
		`{"host":{"name":"local","connected":true,"reportedAt":null},"policies":[],"selectionRevision":0,"appliedRevision":0,"applyFailure":null,"selectionImported":true,"xolotlKey":null,"needsChoice":[],"template":null,"backupRepository":null,"appliedVersion":null,"appliedCommit":null,"needsUpgrade":false,"name":"gamma","state":"no-container","containerId":null,"activeJob":null,"copies":[]},` +
		`{"host":{"name":"local","connected":true,"reportedAt":null},"policies":[],"selectionRevision":0,"appliedRevision":null,"applyFailure":null,"selectionImported":true,"xolotlKey":null,"needsChoice":[],"template":null,"backupRepository":null,"appliedVersion":null,"appliedCommit":null,"needsUpgrade":false,"name":"keyed","state":"no-folder","containerId":null,"activeJob":null,"copies":[]}]}`
	if strings.TrimSpace(withoutReportTime(string(data))) != want {
		t.Fatalf("got %s", data)
	}
	for name, want := range map[string]bool{"alpha": true, "gamma": true, "empty": false} {
		if exists, _ := f.data.Exists(ctx, name); exists != want {
			t.Errorf("%s in the data: %t", name, exists)
		}
	}
	// Only a delete runs on it.
	resp, data = f.do(t, "POST", "/api/jobs", `{"operation":"start","workspace":"bound"}`)
	if body := decode[errorBody](t, data); resp.StatusCode != 404 || body.Error.Kind != KindWorkspaceNotFound {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
}

func TestListWorkspacesReportsDockerFailure(t *testing.T) {
	f := newFixture(t, nil)
	f.rt.fails(errors.New("cannot connect"))
	f.look(t)
	resp, data := f.do(t, "GET", "/api/workspaces", "")
	body := decode[errorBody](t, data)
	if resp.StatusCode != 503 || body.Error.Kind != "docker-unavailable" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
}

func TestStartJobAndStream(t *testing.T) {
	f := newFixture(t, nil)
	resp, data := f.do(t, "POST", "/api/jobs", `{"operation":"rebuild","workspace":"alpha"}`)
	if resp.StatusCode != 202 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	snap := decode[jobs.Snapshot](t, data)
	if resp.Header.Get("Location") != "/api/jobs/"+snap.JobID || snap.Workspace != "alpha" || snap.Operation != "rebuild" {
		t.Fatalf("job %+v location %s", snap, resp.Header.Get("Location"))
	}
	events := readStream(t, f, snap.JobID, "")
	got := describe(events)
	want := `state {"state":"running","phase":"","deadline":null,"limit":null}|state {"state":"running","phase":"rebuild","deadline":null,"limit":null}|log {"text":"rebuild alpha"}|result {"state":"succeeded","error":null}`
	if got != want {
		t.Fatalf("events\n%s\nwant\n%s", got, want)
	}
	// Replay after event 2 by header and by query parameter.
	if got := describe(readStream(t, f, snap.JobID, "2")); !strings.HasPrefix(got, "log ") {
		t.Fatalf("header replay %s", got)
	}
	resp, data = f.do(t, "GET", "/api/jobs/"+snap.JobID+"/events?lastEventId=3", "")
	if resp.StatusCode != 200 || !strings.HasPrefix(string(data), "id: 4\nevent: result\n") {
		t.Fatalf("query replay %d %q", resp.StatusCode, data)
	}

	_, data = f.do(t, "GET", "/api/jobs/"+snap.JobID, "")
	done := decode[jobs.Snapshot](t, data)
	if done.State != jobs.Succeeded || done.LastEventID != 4 || done.FinishedAt == nil {
		t.Fatalf("snapshot %+v", done)
	}
	_, data = f.do(t, "GET", "/api/jobs", "")
	list := decode[struct{ Jobs []jobs.Snapshot }](t, data)
	if len(list.Jobs) != 1 || list.Jobs[0].JobID != snap.JobID {
		t.Fatalf("list %s", data)
	}
}

type sseEvent struct{ id, event, data string }

func readStream(t *testing.T, f *fixture, id, last string) []sseEvent {
	t.Helper()
	req, _ := http.NewRequest("GET", f.http.URL+"/api/jobs/"+id+"/events", nil)
	if last != "" {
		req.Header.Set("Last-Event-ID", last)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var out []sseEvent
	var cur sseEvent
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			out = append(out, cur)
			cur = sseEvent{}
		case strings.HasPrefix(line, "id: "):
			cur.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			cur.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.data = strings.TrimPrefix(line, "data: ")
		default:
			t.Fatalf("unexpected line %q", line)
		}
	}
	for i, e := range out {
		if last == "" && e.id != fmt.Sprint(i+1) {
			t.Fatalf("event %d id %s", i, e.id)
		}
	}
	return out
}

func describe(events []sseEvent) string {
	var parts []string
	for _, e := range events {
		parts = append(parts, e.event+" "+e.data)
	}
	return strings.Join(parts, "|")
}

// TestHeldJobExcludesSameWorkspace holds a job inside the runtime, then
// proves a competing request for the same workspace is refused, another
// workspace runs, and the list shows the active job.
func TestHeldJobExcludesSameWorkspace(t *testing.T) {
	f := newFixture(t, nil)
	f.rt.hold = make(chan struct{})
	f.rt.entered = make(chan string, 4)
	resp, data := f.do(t, "POST", "/api/jobs", `{"operation":"start","workspace":"alpha"}`)
	if resp.StatusCode != 202 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	held := decode[jobs.Snapshot](t, data)
	if folder := <-f.rt.entered; folder != f.root+"/alpha" {
		t.Fatalf("held %s", folder)
	}

	resp, data = f.do(t, "POST", "/api/jobs", `{"operation":"stop","workspace":"alpha"}`)
	body := decode[errorBody](t, data)
	if resp.StatusCode != 409 || body.Error.Kind != "workspace-busy" || body.Error.ActiveJobID != held.JobID {
		t.Fatalf("competing %d %s", resp.StatusCode, data)
	}

	_, data = f.do(t, "GET", "/api/workspaces", "")
	if !strings.Contains(string(data), `"name":"alpha","state":"running","containerId":"c-alpha","activeJob":{"jobId":"`+held.JobID+`","operation":"start","state":"running"}`) {
		t.Fatalf("list %s", data)
	}

	resp, data = f.do(t, "POST", "/api/jobs", `{"operation":"stop","workspace":"beta"}`)
	if resp.StatusCode != 202 {
		t.Fatalf("other workspace %d %s", resp.StatusCode, data)
	}
	if folder := <-f.rt.entered; folder != f.root+"/beta" {
		t.Fatalf("entered %s", folder)
	}
	f.rt.hold <- struct{}{} // releases whichever op reads first
	f.rt.hold <- struct{}{}
	f.settle(t)
	resp, _ = f.do(t, "POST", "/api/jobs", `{"operation":"stop","workspace":"alpha"}`)
	if resp.StatusCode != 202 {
		t.Fatalf("slot not released: %d", resp.StatusCode)
	}
	<-f.rt.entered
	close(f.rt.hold)
	f.settle(t)
}

func TestJobOutlivesTheRequest(t *testing.T) {
	f := newFixture(t, nil)
	f.rt.hold = make(chan struct{})
	f.rt.ctxErr = make(chan error, 1)
	resp, _ := f.do(t, "POST", "/api/jobs", `{"operation":"rebuild","workspace":"gamma"}`)
	if resp.StatusCode != 202 {
		t.Fatal(resp.StatusCode)
	}
	// The POST has returned and its request context is done.
	close(f.rt.hold)
	if err := <-f.rt.ctxErr; err != nil {
		t.Fatalf("job context ended with the request: %v", err)
	}
	f.settle(t)
}

func TestFailureKinds(t *testing.T) {
	cases := map[string]error{
		"initialize-command-failed":        &devcontainer.InitializeError{Err: errors.New("exit status 3")},
		"registry-credentials-unavailable": fmt.Errorf("up: pull: %w", &registrycreds.Error{Registry: "registry.example.test", Reason: "the secret does not exist"}),
		"operation-failed":                 errors.New("up: boom"),
	}
	for kind, failure := range cases {
		f := newFixture(t, nil)
		f.rt.fail = failure
		_, data := f.do(t, "POST", "/api/jobs", `{"operation":"start","workspace":"alpha"}`)
		snap := decode[jobs.Snapshot](t, data)
		f.settle(t)
		_, data = f.do(t, "GET", "/api/jobs/"+snap.JobID, "")
		done := decode[jobs.Snapshot](t, data)
		if done.State != jobs.Failed || done.Error == nil || done.Error.Kind != kind {
			t.Errorf("%s: %s", kind, data)
		}
	}
}

func TestStartJobRejects(t *testing.T) {
	f := newFixture(t, nil)
	cases := []struct {
		body       string
		status     int
		kind       string
		mentionsOp string
	}{
		{`{"operation":"start","workspace":"missing"}`, 404, "workspace-not-found", ""},
		{`{"operation":"start","workspace":".."}`, 400, "invalid-workspace-name", ""},
		{`{"operation":"start","workspace":".shared"}`, 400, "invalid-workspace-name", ""},
		{`{"operation":"start","workspace":"alpha/x"}`, 400, "invalid-workspace-name", ""},
		{`{"operation":"format","workspace":"alpha"}`, 400, "unknown-operation", `"format"`},
		{`{"operation":"start","workspace":"alpha","extra":1}`, 400, "invalid-request", ""},
		{`not json`, 400, "invalid-request", ""},
		{`{"operation":"start","workspace":"alpha"} {"operation":"stop"}`, 400, "invalid-request", "exactly one JSON document"},
	}
	for _, tc := range cases {
		resp, data := f.do(t, "POST", "/api/jobs", tc.body)
		body := decode[errorBody](t, data)
		if resp.StatusCode != tc.status || body.Error.Kind != tc.kind || !strings.Contains(body.Error.Message, tc.mentionsOp) {
			t.Errorf("%s: %d %s", tc.body, resp.StatusCode, data)
		}
	}
	if len(f.manager.List()) != 0 {
		t.Fatal("a rejected request created a job")
	}
}

func TestUnknownJobAndRoutes(t *testing.T) {
	f := newFixture(t, nil)
	for _, path := range []string{"/api/jobs/unknown", "/api/jobs/unknown/events"} {
		resp, data := f.do(t, "GET", path, "")
		if body := decode[errorBody](t, data); resp.StatusCode != 404 || body.Error.Kind != "job-not-found" {
			t.Errorf("%s: %d %s", path, resp.StatusCode, data)
		}
	}
	resp, data := f.do(t, "GET", "/api/nothing", "")
	if body := decode[errorBody](t, data); resp.StatusCode != 404 || body.Error.Kind != "not-found" {
		t.Errorf("unknown route: %d %s", resp.StatusCode, data)
	}
	job, _ := f.manager.Start("alpha", "start", func(context.Context, *jobs.Run) error { return nil })
	f.settle(t)
	resp, data = f.do(t, "GET", "/api/jobs/"+job.ID()+"/events", "", "Last-Event-ID", "x")
	if body := decode[errorBody](t, data); resp.StatusCode != 400 || body.Error.Kind != "invalid-request" {
		t.Errorf("bad last event id: %d %s", resp.StatusCode, data)
	}
	resp, _ = f.do(t, "GET", "/", "")
	if resp.StatusCode != 404 {
		t.Errorf("UI route served without UI: %d", resp.StatusCode)
	}
	resp, data = f.do(t, "GET", "/healthz", "")
	if resp.StatusCode != 200 || string(data) != "ok\n" {
		t.Errorf("healthz %d %q", resp.StatusCode, data)
	}
}

func TestUIRoutes(t *testing.T) {
	ui := fstest.MapFS{
		"index.html":    {Data: []byte("<!doctype html>index")},
		"assets/app.js": {Data: []byte("console.log(1)")},
	}
	f := newFixture(t, ui)
	for _, path := range []string{"/", "/create", "/hosts", "/workspaces/alpha/upgrade"} {
		resp, data := f.do(t, "GET", path, "")
		if resp.StatusCode != 200 || string(data) != "<!doctype html>index" {
			t.Errorf("%s: %d %q", path, resp.StatusCode, data)
		}
	}
	resp, data := f.do(t, "GET", "/assets/app.js", "")
	if resp.StatusCode != 200 || string(data) != "console.log(1)" {
		t.Errorf("asset %d %q", resp.StatusCode, data)
	}
	if resp, _ := f.do(t, "GET", "/elsewhere", ""); resp.StatusCode != 404 {
		t.Errorf("unknown page %d", resp.StatusCode)
	}
}

func TestHandleAddsRoutes(t *testing.T) {
	f := newFixture(t, nil)
	f.server.Handle("POST /api/sample-extension", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	if resp, _ := f.do(t, "POST", "/api/sample-extension", "{}"); resp.StatusCode != http.StatusTeapot {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

// wrapped hides http.Flusher, as authentication middleware can.
type wrapped struct{ http.ResponseWriter }

func (w wrapped) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestEventsStreamThroughWrappingMiddleware(t *testing.T) {
	f := newFixture(t, nil)
	job, _ := f.manager.Start("alpha", "start", func(context.Context, *jobs.Run) error { return nil })
	f.settle(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/jobs/"+job.ID()+"/events", nil)
	f.server.ServeHTTP(wrapped{rec}, req)
	if rec.Code != 200 || !rec.Flushed || !strings.Contains(rec.Body.String(), "event: result") {
		t.Fatalf("%d flushed=%t %q", rec.Code, rec.Flushed, rec.Body.String())
	}
}

func TestWriteEventFramesEveryPayloadLine(t *testing.T) {
	var b strings.Builder
	err := writeEvent(&b, jobs.Event{ID: 7, Type: "interview", Data: json.RawMessage("{\r\n  \"n\": 12345678901234567890,\n  \"s\": \"a\"\n}")})
	if err != nil {
		t.Fatal(err)
	}
	want := "id: 7\nevent: interview\ndata: {\ndata:   \"n\": 12345678901234567890,\ndata:   \"s\": \"a\"\ndata: }\n\n"
	if b.String() != want {
		t.Fatalf("got %q\nwant %q", b.String(), want)
	}
}

// TestEmittedMultilinePayloadStreamsAsOneEvent sends a pretty-printed
// payload with an integer beyond float64 precision through Emit and the
// stream: it arrives as one event with its numeric text unchanged.
func TestEmittedMultilinePayloadStreamsAsOneEvent(t *testing.T) {
	f := newFixture(t, nil)
	payload := "{\n  \"session\": {\"count\": 12345678901234567890},\n  \"state\": \"questions\"\n}"
	job, _ := f.manager.Start("alpha", "create", func(_ context.Context, run *jobs.Run) error {
		return run.Emit("interview", json.RawMessage(payload))
	})
	f.settle(t)
	events := readStream(t, f, job.ID(), "")
	if len(events) != 3 || events[1].event != "interview" {
		t.Fatalf("events %+v", events)
	}
	if events[1].data != `{"session":{"count":12345678901234567890},"state":"questions"}` {
		t.Fatalf("data %q", events[1].data)
	}
}

// TestStartJobRejectsTrailingInput sends a valid job request followed by
// extra input: each must be refused before a job or runtime call exists.
func TestStartJobRejectsTrailingInput(t *testing.T) {
	f := newFixture(t, nil)
	f.rt.entered = make(chan string, 8)
	valid := `{"operation":"start","workspace":"alpha"}`
	for _, trailing := range []string{"}", "]", ` {"operation":"stop"}`, " x", ",", " 1", ` "s"`} {
		resp, data := f.do(t, "POST", "/api/jobs", valid+trailing)
		if body := decode[errorBody](t, data); resp.StatusCode != 400 || body.Error.Kind != "invalid-request" {
			t.Errorf("trailing %q: %d %s", trailing, resp.StatusCode, data)
		}
	}
	if n := len(f.manager.List()); n != 0 {
		t.Fatalf("%d jobs created from rejected bodies", n)
	}
	if len(f.rt.entered) != 0 {
		t.Fatal("runtime called for a rejected body")
	}
	// Trailing whitespace is still one document.
	resp, data := f.do(t, "POST", "/api/jobs", valid+" \n\t")
	if resp.StatusCode != 202 {
		t.Fatalf("trailing whitespace: %d %s", resp.StatusCode, data)
	}
	<-f.rt.entered
	f.settle(t)
}
