package devcontainer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	dockerclient "github.com/docker/docker/client"

	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// startingEngine is a Docker Engine with one container of a workspace, which is there before.
type startingEngine struct {
	t      *testing.T
	folder string
	mu     sync.Mutex
	// running and starts say whether it runs, and how often it was started.
	running bool
	starts  int
	stops   int
	// starting is called as it is started, and executing as something runs in it: the reply
	// is a refusal with that text, "" for none.
	starting  func()
	executing func() string
	// asking is called as it is asked for its containers.
	asking func()
	// silent says that it lists no containers.
	silent bool
}

const startedID = "deadbeef1234567890abcdef1234567890abcdef1234567890abcdef12345678"

func (e *startingEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if body != nil {
			_ = json.NewEncoder(w).Encode(body)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	labels := map[string]string{"devcontainer.local_folder": e.folder}
	state := map[bool]string{true: "running", false: "exited"}[e.running]
	switch path := r.URL.Path[strings.Index(r.URL.Path[1:], "/")+1:]; {
	case r.Method == http.MethodGet && path == "/containers/json" && e.silent:
		reply(http.StatusInternalServerError, map[string]any{"message": "it does not answer"})
	case r.Method == http.MethodGet && path == "/containers/json":
		if e.asking != nil {
			e.asking()
		}
		if strings.Contains(r.URL.Query().Get("filters"), "com.docker.compose.project=") {
			reply(http.StatusOK, []any{})
			return
		}
		reply(http.StatusOK, []any{map[string]any{"Id": startedID, "Names": []string{"/sample"}, "Image": "sample", "State": state, "Labels": labels}})
	case r.Method == http.MethodGet && path == "/containers/"+startedID+"/json":
		reply(http.StatusOK, map[string]any{"Id": startedID, "Created": "2026-01-01T00:00:00Z",
			"Config": map[string]any{"Image": "sample", "Labels": labels},
			"State":  map[string]any{"Running": e.running, "Status": state, "StartedAt": fmt.Sprintf("2026-01-01T00:00:%02dZ", e.starts)}})
	case r.Method == http.MethodPost && path == "/containers/"+startedID+"/start":
		e.running = true
		e.starts++
		if e.starting != nil {
			e.starting()
		}
		reply(http.StatusNoContent, nil)
	case r.Method == http.MethodPost && path == "/containers/"+startedID+"/stop":
		e.running = false
		e.stops++
		reply(http.StatusNoContent, nil)
	case r.Method == http.MethodPost && path == "/containers/"+startedID+"/exec":
		message := "no command runs in this container"
		if e.executing != nil {
			message = e.executing()
		}
		reply(http.StatusInternalServerError, map[string]any{"message": message})
	default:
		reply(http.StatusNotFound, map[string]any{"message": "no such object: " + r.Method + " " + path})
	}
}

// Once Docker has started a container, a start can end in many ways, and in each of them the
// root can have gone: what was started then has another folder and is stopped, and the error
// names the root before anything else. A container that ran before has the folder that it was
// started with, and goes on.
func TestAStartThatEndsWithoutItsRootLeavesNothingRunning(t *testing.T) {
	goes := func(l *leavingRoot) {
		if err := errors.Join(os.Rename(l.path, l.away()), os.Mkdir(l.path, 0o755)); err != nil {
			l.t.Error(err)
		}
	}
	for name, c := range map[string]struct {
		ran bool
		// before is what happens as Docker is asked what runs, before anything is started.
		before func(l *leavingRoot)
		// during is what happens as the container is started, and in as something is to run in
		// it. cancel ends the job.
		during func(l *leavingRoot, cancel func())
		in     func(l *leavingRoot, cancel func())
		// gone says that the error is that of the root, and runs that the container still does.
		// silent says that Docker does not answer any more once something is to run in it.
		gone, runs, silent bool
		says               string
	}{
		"a command fails, and the root is there": {runs: true, says: "a command failed"},
		"the root goes before it is started":     {before: goes, gone: true, says: "was replaced by another folder meanwhile"},
		"the root goes as it is started, and a command fails": {during: func(l *leavingRoot, _ func()) { goes(l) },
			gone: true, says: "the container was stopped again, because it can have another folder mounted; before that, the start had failed: up: "},
		"the root goes as a command runs": {in: func(l *leavingRoot, _ func()) { goes(l) },
			gone: true, says: "the container was stopped again"},
		"the root goes, and the job is cancelled": {during: func(l *leavingRoot, cancel func()) { goes(l); cancel() },
			gone: true, says: "the container was stopped again"},
		"the root goes, and Docker does not say what runs": {during: func(l *leavingRoot, _ func()) { goes(l) }, silent: true,
			gone: true, runs: true, says: "the container can run on another folder, and stopping it failed: "},
		"it ran before, and the root goes": {ran: true, in: func(l *leavingRoot, _ func()) { goes(l) },
			gone: true, runs: true, says: "was replaced by another folder meanwhile; before that, the start had failed: up: "},
	} {
		t.Run(name, func(t *testing.T) {
			folder, _ := definitionFixture(t, `{"image": "sample", "postStartCommand": "true"}`)
			l := newLeavingRoot(t, filepath.Dir(folder), 0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			engine := &startingEngine{t: t, folder: folder, running: c.ran}
			if c.during != nil {
				engine.starting = func() { c.during(l, cancel) }
			}
			engine.executing = func() string {
				if c.in != nil {
					c.in(l, cancel)
				}
				c.in, engine.silent = nil, c.silent
				return "a command failed"
			}
			srv := httptest.NewServer(engine)
			t.Cleanup(srv.Close)
			client, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("tcp://"+srv.Listener.Addr().String()), dockerclient.WithVersion("1.45"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			rt := New(client, Options{Environ: func() []string { return nil }, BindSources: l, RunnerImage: l.image, Containers: l})
			b, err := rt.BeginStart(folder, l)
			if err != nil {
				t.Fatal(err)
			}
			if err := b.Build(ctx); err != nil {
				t.Fatal(err)
			}
			if c.before != nil {
				engine.asking = func() { c.before(l); engine.asking = nil }
			}
			err = b.Up(ctx)
			if err == nil || errors.As(err, new(*workspace.Unusable)) != c.gone || !strings.Contains(err.Error(), c.says) || c.gone && !strings.HasPrefix(err.Error(), "the workspace root ") {
				t.Errorf("the start came to %v", err)
			}
			if engine.running != c.runs || (engine.starts == 0) != (c.ran || c.before != nil) {
				t.Errorf("the container runs: %t, started %d times, stopped %d times", engine.running, engine.starts, engine.stops)
			}
		})
	}
}

// projectEngine is a Docker Engine with the containers of a Compose project, of which those run
// that have a time.
type projectEngine struct {
	folder  string
	running map[string]string
	// gone says that a container is removed by the time that it is to stop.
	gone bool
}

func (e *projectEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	labels := map[string]string{"com.docker.compose.project": "sample", "com.docker.compose.service": "one", "com.docker.compose.project.working_dir": e.folder, "devcontainer.local_folder": e.folder}
	path := strings.Split(r.URL.Path, "/")
	switch id := path[min(3, len(path)-1)]; {
	case id == "json":
		out := []any{}
		for id := range e.running {
			out = append(out, map[string]any{"Id": id, "Labels": labels, "State": "running"})
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPost && path[len(path)-1] == "stop" && e.gone:
		delete(e.running, id)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container: ` + id + `"}`))
	case r.Method == http.MethodPost && path[len(path)-1] == "stop":
		e.running[id] = ""
		w.WriteHeader(http.StatusNoContent)
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Config": map[string]any{"Labels": labels}, "State": map[string]any{"Running": e.running[id] != "", "StartedAt": e.running[id]}})
	}
}

// A service of a Compose project that ran before a start has the folder that it was started
// with. When the root goes, the start stops the one that it started, and not that one. One that
// is gone by then has stopped.
func TestAStartWithoutItsRootStopsOnlyWhatItStarted(t *testing.T) {
	for name, gone := range map[string]bool{"it runs": false, "it is gone by then": true} {
		t.Run(name, func(t *testing.T) {
			folder, _ := definitionFixture(t, `{"image": "sample"}`)
			l := newLeavingRoot(t, filepath.Dir(folder), 0)
			before, started := strings.Repeat("1", 64), strings.Repeat("2", 64)
			engine := &projectEngine{folder: folder, gone: gone, running: map[string]string{before: "2026-01-01T00:00:01Z", started: ""}}
			srv := httptest.NewServer(engine)
			t.Cleanup(srv.Close)
			client, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("tcp://"+srv.Listener.Addr().String()), dockerclient.WithVersion("1.45"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			b := &BringUp{r: New(client, Options{Environ: func() []string { return nil }}), folder: folder, p: l}
			ran, err := b.r.running(t.Context(), folder, l)
			if err != nil || len(ran) != 1 {
				t.Fatalf("%v run, %v", ran, err)
			}
			engine.running[started] = "2026-01-01T00:00:02Z"
			if err := errors.Join(os.Rename(l.path, l.away()), os.Mkdir(l.path, 0o755)); err != nil {
				t.Fatal(err)
			}
			if err := b.settled(t.Context(), ran, nil); !errors.As(err, new(*workspace.Unusable)) || !strings.HasSuffix(err.Error(), "the container was stopped again, because it can have another folder mounted") {
				t.Errorf("the start comes to %v", err)
			}
			if engine.running[started] != "" || engine.running[before] == "" {
				t.Errorf("these run: %v", engine.running)
			}
		})
	}
}

// labelledEngine is a Docker Engine with containers that only have labels. removed is called
// after each removal.
type labelledEngine struct {
	mu         sync.Mutex
	containers map[string]map[string]string
	removed    func()
}

func (e *labelledEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	path := strings.Split(r.URL.Path, "/")
	id := path[min(3, len(path)-1)]
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && id == "json":
		var filters struct {
			Label map[string]bool `json:"label"`
		}
		_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
		out := []any{}
		for id, labels := range e.containers {
			matches := true
			for filter := range filters.Label {
				name, value, valued := strings.Cut(filter, "=")
				has, there := labels[name]
				matches = matches && there && (!valued || has == value)
			}
			if matches {
				out = append(out, map[string]any{"Id": id, "Labels": labels, "State": "exited"})
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case e.containers[id] == nil:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"no such container"}`))
	case r.Method == http.MethodDelete:
		delete(e.containers, id)
		e.removed()
		w.WriteHeader(http.StatusNoContent)
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Config": map[string]any{"Labels": e.containers[id]}, "State": map[string]any{}})
	}
}

// Each container of a workspace takes Docker its time to remove. When the root goes meanwhile,
// the others stay.
func TestNoMoreContainersAreRemovedOnceTheRootHasGone(t *testing.T) {
	for name, compose := range map[string]bool{"duplicates": false, "a compose project": true} {
		t.Run(name, func(t *testing.T) {
			folder, _ := definitionFixture(t, `{"image": "sample"}`)
			l := newLeavingRoot(t, filepath.Dir(folder), 1)
			engine := &labelledEngine{containers: map[string]map[string]string{}, removed: func() { l.wait("a removal") }}
			for i := range 3 {
				labels := map[string]string{"devcontainer.local_folder": folder}
				if compose {
					labels = map[string]string{"com.docker.compose.project": "sample", "com.docker.compose.service": fmt.Sprint("service-", i), "com.docker.compose.project.working_dir": folder}
					if i == 0 {
						labels["devcontainer.local_folder"] = folder
					}
				}
				engine.containers[fmt.Sprintf("%064d", i+1)] = labels
			}
			srv := httptest.NewServer(engine)
			t.Cleanup(srv.Close)
			client, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("tcp://"+srv.Listener.Addr().String()), dockerclient.WithVersion("1.45"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			err = New(client, Options{Environ: func() []string { return nil }}).RemoveContainers(context.Background(), folder, l)
			if !errors.As(err, new(*workspace.Unusable)) {
				t.Errorf("the removal ended with %v", err)
			}
			if len(engine.containers) != 2 {
				t.Errorf("%d of 3 containers are left", len(engine.containers))
			}
		})
	}
}
