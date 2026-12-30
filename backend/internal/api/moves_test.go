// ---
// relationships:
//   validates: [workspace-api, workspace-moves]
// ---

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// movingHosts are two hosts that do each step of a move at once, unless it is held. The first has
// the workspace alpha.
type movingHosts struct {
	*fixture
	mu    sync.Mutex
	gates map[string]chan struct{}
	// reached are the operations that a gate holds now.
	reached  map[string]bool
	refusals []agentprotocol.Error
	leaves   map[string]func()
}

func newMovingHosts(t *testing.T) *movingHosts {
	t.Helper()
	f := &fixture{server: New(Options{})}
	c := hostController(t, f, nil)
	v, _ := dataOf.Load(c)
	f.data = v.(*store.Store)
	f.server.opts.Data = f.data
	f.http = httptest.NewServer(f.server)
	t.Cleanup(f.http.Close)
	h := &movingHosts{fixture: f, gates: map[string]chan struct{}{}, reached: map[string]bool{}, leaves: map[string]func(){}}
	if err := errors.Join(f.data.AddHost(t.Context(), "site-a"), f.data.AddHost(t.Context(), "site-b"), f.data.Update(t.Context(), func(tx *store.Tx) error {
		repository, err := tx.RegisterBackupRepository(store.BackupRepository{Name: "Backups", URL: "https://github.com/example-org/backups.git"})
		return errors.Join(err, tx.AddWorkspace("alpha", "site-a"), tx.SetWorkspaceBackupRepository("alpha", repository.ID))
	})); err != nil {
		t.Fatal(err)
	}
	h.connects(t, "site-a", agentprotocol.ReportedWorkspace{Workspace: "alpha", State: agentprotocol.StateRunning, BoundNames: []string{}, Values: map[string]string{}, AppliedRevision: new(int64)})
	h.connects(t, "site-b", agentprotocol.ReportedWorkspace{Workspace: "beta", State: agentprotocol.StateNoContainer, BoundNames: []string{}, Values: map[string]string{},
		Copy: &agentprotocol.Copy{State: agentprotocol.CopyOld, Bytes: 7, Volumes: []string{"data"}, At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}})
	return h
}

func (h *movingHosts) connects(t *testing.T, name string, has agentprotocol.ReportedWorkspace) {
	t.Helper()
	ctx, leave := context.WithCancel(t.Context())
	var working sync.WaitGroup
	host := agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: map[string]string{"site-a": "amd64", "site-b": "arm64"}[name], WorkspaceRoot: "/srv/workspaces"}
	working.Go(func() {
		agentsession.Run(ctx, agentsession.AgentOptions{Dial: h.server.opts.Hosts.Pipe(name),
			Hello: func() agentprotocol.Hello {
				return agentprotocol.Hello{At: time.Now(), ProcessID: agentprotocol.NewID(), Host: host}
			},
			Handler: agentsession.Handler{
				Started: func(ctx context.Context, s *agentsession.Session) {
					_ = s.Send(ctx, agentprotocol.Inventory{Host: host, Workspaces: []agentprotocol.ReportedWorkspace{has}})
				},
				Answer: func(_ context.Context, s *agentsession.Session, params agentprotocol.Params) (agentprotocol.Result, error) {
					switch p := params.(type) {
					case agentprotocol.Assign:
						return agentprotocol.AssignResult{Revision: p.Revision}, nil
					case agentprotocol.PlanMove:
						h.mu.Lock()
						defer h.mu.Unlock()
						out := agentprotocol.PlanMoveResult{Refusals: []agentprotocol.Error{}}
						if p.Side == agentprotocol.SideDestination {
							out.Refusals, out.HasCopy = append(out.Refusals, h.refusals...), true
							return out, nil
						}
						out.Needs = &agentprotocol.Needs{Bytes: 1000, Files: 10, Running: true, ContainerNames: []string{}, Volumes: []agentprotocol.Volume{{Name: "data", Bytes: 300}},
							ExternalVolumes: []string{"shared"}, BindSources: []string{"/srv/keys"}, Networks: []string{}}
						return out, nil
					case agentprotocol.StartJob:
						working.Go(func() { h.does(ctx, s, p) })
						return agentprotocol.StartJobResult{JobID: p.JobID}, nil
					}
					return nil, errors.New("not answered in this test")
				},
			}})
	})
	h.leaves[name] = sync.OnceFunc(func() { leave(); working.Wait() })
	t.Cleanup(h.leaves[name])
	if !await(func() bool {
		var there bool
		_ = h.data.Update(t.Context(), func(tx *store.Tx) (err error) { _, there, err = tx.Report(name, has.Workspace); return err })
		return there
	}) {
		t.Fatalf("host %s did not report", name)
	}
}

func (h *movingHosts) does(ctx context.Context, s *agentsession.Session, p agentprotocol.StartJob) {
	says := func(id int64, kind string, data any) {
		raw, _ := json.Marshal(data)
		_ = s.Send(ctx, agentprotocol.JobEvent{JobID: p.JobID, Workspace: p.Assignment.Workspace, Operation: p.Operation, Event: agentprotocol.Event{ID: id, At: time.Now(), Type: kind, Data: raw}})
	}
	says(1, jobs.EventState, jobs.StateData{State: jobs.Running})
	says(2, agentprotocol.EventProgress, agentprotocol.Progress{Bytes: 5, Percent: 50})
	h.mu.Lock()
	gate := h.gates[p.Operation]
	h.reached[p.Operation] = gate != nil
	h.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return
		}
	}
	says(3, jobs.EventResult, jobs.ResultData{State: jobs.Succeeded})
}

func (h *movingHosts) holds(operation string) (lets func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	gate := make(chan struct{})
	h.gates[operation] = gate
	return sync.OnceFunc(func() {
		h.mu.Lock()
		delete(h.gates, operation)
		h.mu.Unlock()
		close(gate)
	})
}

// is waits until a job is as ok says.
func (h *movingHosts) is(t *testing.T, id string, ok func(jobs.Snapshot) bool) jobs.Snapshot {
	t.Helper()
	var snap jobs.Snapshot
	if !await(func() bool {
		job, listed := h.server.opts.Hosts.Get(id)
		if listed {
			snap = job.Snapshot()
		}
		return listed && ok(snap)
	}) {
		t.Fatalf("the move is %+v, %+v, %+v", snap, snap.Error, snap.Move)
	}
	return snap
}

func (h *movingHosts) refuses(t *testing.T, path, body string, status int, kind, message string) errorBody {
	t.Helper()
	resp, got := h.do(t, http.MethodPost, path, body)
	assertRefusal(t, resp.StatusCode, got, status, kind, "", message)
	return decode[errorBody](t, got)
}

func TestAPlanOfAMoveThroughTheAPI(t *testing.T) {
	h := newMovingHosts(t)
	const plans = "/api/workspaces/alpha/move-plans"
	resp, body := h.do(t, http.MethodPost, plans, `{"host":"site-b"}`)
	if want := `{"refusals":[],"bytes":1000,"files":10,"hasCopy":true,"sourceArchitecture":"amd64","architecture":"arm64","bindSources":["/srv/keys"],"volumes":[{"name":"data","bytes":300,"selected":false}],"externalVolumes":["shared"]}`; resp.StatusCode != 200 || strings.TrimSpace(string(body)) != want {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	validateOpenAPIAnswer(t, "post", "/api/workspaces/{name}/move-plans", 200, body)
	for _, body := range []string{``, `{}`, `{"host":""}`, `{"host":"site-b","volumes":[]}`, `{"host":"site-b"}{}`} {
		if resp, got := h.do(t, http.MethodPost, plans, body); resp.StatusCode != 400 || decode[errorBody](t, got).Error.Kind != "invalid-request" {
			t.Errorf("%s: %d %s", body, resp.StatusCode, got)
		}
	}
	h.refuses(t, "/api/workspaces/nothing/move-plans", `{"host":"site-b"}`, 404, "workspace-not-found", "workspace not found: nothing")
	h.refuses(t, plans, `{"host":"nobody"}`, 404, "unknown-host", "no approved host has this name")
	h.refuses(t, plans, `{"host":"site-a"}`, 409, "host-unchanged", "workspace alpha is on host site-a already")

	h.leaves["site-a"]()
	if !await(func() bool { return !slices.Contains(h.server.opts.Hosts.Hosts(), "site-a") }) {
		t.Fatal("the host does not leave")
	}
	resp, body = h.do(t, http.MethodPost, plans, `{"host":"site-b"}`)
	if want := `{"refusals":[{"kind":"host-offline","message":"host site-a is not connected, or what it had as a Menagerie of its own is not taken over yet"}],"bytes":null,"files":null,"hasCopy":false,"sourceArchitecture":"amd64","architecture":"arm64","bindSources":[],"volumes":[],"externalVolumes":[]}`; resp.StatusCode != 200 || strings.TrimSpace(string(body)) != want {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	validateOpenAPIAnswer(t, "post", "/api/workspaces/{name}/move-plans", 200, body)
}

func TestAMoveThroughTheAPI(t *testing.T) {
	h := newMovingHosts(t)
	const form = "host and volumes are required: name the host to move the workspace to, and the workspace's own volumes to copy, or none in an empty list"
	h.refuses(t, "/api/jobs", `{"operation":"move","workspace":"alpha","host":"site-b"}`, 400, "invalid-request", form)
	h.refuses(t, "/api/jobs", `{"operation":"move","workspace":"alpha","volumes":[]}`, 400, "invalid-request", form)
	h.refuses(t, "/api/jobs", `{"operation":"start","workspace":"alpha","volumes":[]}`, 400, "invalid-request", "volumes is only accepted for move.")
	h.refuses(t, "/api/jobs", `{"operation":"move","workspace":"alpha","host":"nobody","volumes":[]}`, 404, "unknown-host", "no approved host has this name")
	h.refuses(t, "/api/jobs", `{"operation":"move","workspace":"alpha","host":"site-a","volumes":[]}`, 409, "host-unchanged", "workspace alpha is on host site-a already")
	h.refuses(t, "/api/jobs", `{"operation":"move","workspace":"alpha","host":"site-b","volumes":["shared"]}`, 409, "move-refused", "volume shared is not one of workspace alpha's own")
	h.mu.Lock()
	h.refusals = []agentprotocol.Error{{Kind: "one", Message: "the disk is full"}, {Kind: "two", Message: "a network is missing"}}
	h.mu.Unlock()
	h.refuses(t, "/api/jobs", `{"operation":"move","workspace":"alpha","host":"site-b","volumes":[]}`, 409, "move-refused", "the disk is full; a network is missing")
	h.mu.Lock()
	h.refusals = nil
	h.mu.Unlock()

	starts, releases := h.holds("move-start"), h.holds("move-release")
	const move = `{"operation":"move","workspace":"alpha","host":"site-b","volumes":["data"]}`
	resp, body := h.do(t, http.MethodPost, "/api/jobs", move)
	id := decode[jobs.Snapshot](t, body).JobID
	if resp.StatusCode != http.StatusAccepted || resp.Header.Get("Location") != "/api/jobs/"+id {
		t.Fatalf("%d %v %s", resp.StatusCode, resp.Header, body)
	}
	validateOpenAPIAnswer(t, "post", "/api/jobs", 202, body)
	h.is(t, id, func(s jobs.Snapshot) bool { return s.Phase == "start" })
	_, body = h.do(t, http.MethodGet, "/api/jobs/"+id, "")
	validateOpenAPIResponse(t, "/api/jobs/{id}", body)
	if !strings.Contains(string(body), `"host":"site-a"`) || !strings.Contains(string(body), `"move":{"from":"site-a","to":"site-b","waitingFor":null}`) {
		t.Errorf("the move is %s", body)
	}
	_, body = h.do(t, http.MethodGet, "/api/workspaces", "")
	validateOpenAPIResponse(t, "/api/workspaces", body)
	if !strings.Contains(string(body), `"activeJob":{"jobId":"`+id+`","operation":"move","state":"running"}`) {
		t.Errorf("the workspaces are %s", body)
	}
	const refusal = "workspace alpha is being moved from host site-a to host site-b"
	for path, bodies := range map[string][]string{
		"/api/jobs":                        {move, `{"operation":"rebuild","workspace":"alpha"}`, `{"operation":"delete","workspace":"alpha"}`, `{"operation":"remove-copy","workspace":"alpha","host":"site-b"}`, `{"operation":"remove-copy","workspace":"alpha","host":"site-a"}`},
		"/api/workspaces/alpha/move-plans": {`{"host":"site-b"}`},
	} {
		for _, body := range bodies {
			if got := h.refuses(t, path, body, 409, "workspace-moving", refusal); got.Error.ActiveJobID != id {
				t.Errorf("%s names the job %q", body, got.Error.ActiveJobID)
			}
		}
	}
	const off = "only a move whose undo waits for the host that it was going to can go on without that host"
	h.refuses(t, "/api/jobs/"+id+"/destination-off", "", 409, "job-not-waiting", off)
	h.refuses(t, "/api/jobs/nothing/destination-off", "", 404, "job-not-found", "no job with this id")
	if resp, body := h.do(t, http.MethodDelete, "/api/hosts/site-b", ""); resp.StatusCode != 409 || decode[errorBody](t, body).Error.Kind != "host-in-use" {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	starts()
	h.is(t, id, func(s jobs.Snapshot) bool { return s.Phase == "release" && s.Host == "site-b" })
	h.refuses(t, "/api/jobs/"+id+"/cancel", "", 409, "move-switched", controller.ErrSwitched.Error())
	releases()
	h.is(t, id, func(s jobs.Snapshot) bool { return s.State == jobs.Succeeded })
	h.refuses(t, "/api/jobs/"+id+"/cancel", "", 409, "job-not-waiting", "the move has ended, or it failed and is being undone")
	_, body = h.do(t, http.MethodGet, "/api/jobs/"+id+"/events", "")
	if !strings.Contains(string(body), "event: progress\ndata: {\"bytes\":5,\"percent\":50}\n") || !strings.Contains(string(body), `{"text":"copying volume data to host site-b"}`) {
		t.Errorf("the events are %s", body)
	}
}

func TestAMoveIsCancelledThroughTheAPI(t *testing.T) {
	h := newMovingHosts(t)
	h.holds("move-start")
	_, body := h.do(t, http.MethodPost, "/api/jobs", `{"operation":"move","workspace":"alpha","host":"site-b","volumes":[]}`)
	id := decode[jobs.Snapshot](t, body).JobID
	// Until the command has arrived the undo has nothing to wait for.
	if !await(func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.reached["move-start"] }) {
		t.Fatal("the destination is not asked to start")
	}
	h.leaves["site-b"]()
	h.is(t, id, func(s jobs.Snapshot) bool { return s.Move.WaitingFor != nil && *s.Move.WaitingFor == "destination" })
	for range 2 {
		resp, body := h.do(t, http.MethodPost, "/api/jobs/"+id+"/cancel", "")
		if resp.StatusCode != http.StatusAccepted || decode[jobs.Snapshot](t, body).JobID != id {
			t.Fatalf("%d %s", resp.StatusCode, body)
		}
		validateOpenAPIAnswer(t, "post", "/api/jobs/{id}/cancel", 202, body)
	}
	h.is(t, id, func(s jobs.Snapshot) bool {
		return s.Phase == "undo" && s.Move.WaitingFor != nil && *s.Move.WaitingFor == "destination"
	})
	if resp, body := h.do(t, http.MethodPost, "/api/jobs/"+id+"/destination-off", ""); resp.StatusCode != http.StatusNoContent || len(body) != 0 {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	h.is(t, id, func(s jobs.Snapshot) bool { return s.State == jobs.Ended })
}

func TestCopiesThroughTheAPI(t *testing.T) {
	h := newMovingHosts(t)
	const copied = `"state":"old","bytes":7,"volumes":["data"],"at":"2026-01-02T03:04:05Z"}`
	_, body := h.do(t, http.MethodGet, "/api/hosts", "")
	validateOpenAPIResponse(t, "/api/hosts", body)
	if !strings.Contains(string(body), `"nameTaken":[],"copies":[{"workspace":"beta",`+copied+`]`) {
		t.Errorf("the hosts are %s", body)
	}
	// The name is free, but not on the host of the copy.
	template, err := h.data.RegisterTemplate(t.Context(), store.Template{Name: "Sample", Address: "gh:example-org/sample", Source: "github.com/example-org/sample", CurrentVersion: "1.0.0", CurrentTag: "1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{"site-a": "", "site-b": "host site-b has a copy of a workspace beta, which a move left; remove the copy first"} {
		asked := jobRequest{JobRequest: JobRequest{Operation: "create", Workspace: "beta", TemplateID: template.ID}, asked: store.Create{Workspace: "beta", Host: host, Job: agentprotocol.NewID()}}
		var refused *RequestError
		if err := h.data.Dry(t.Context(), func(tx *store.Tx) error { _, err := create(tx, asked); return err }); (err == nil) != (want == "") || err != nil && (!errors.As(err, &refused) || refused.Kind != KindWorkspaceExists || refused.Message != want) {
			t.Errorf("a create on %s: %v", host, err)
		}
	}
	// A workspace of the name on another host shows it.
	if err := h.data.Update(t.Context(), func(tx *store.Tx) error {
		return errors.Join(tx.AddWorkspace("beta", "site-a"), tx.SetReport("site-a", "beta", store.Report{State: store.StateStopped}))
	}); err != nil {
		t.Fatal(err)
	}
	_, body = h.do(t, http.MethodGet, "/api/workspaces", "")
	validateOpenAPIResponse(t, "/api/workspaces", body)
	if !strings.Contains(string(body), `"copies":[{"host":"site-b",`+copied+`]`) {
		t.Errorf("the workspaces are %s", body)
	}
}
