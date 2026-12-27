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
	case r.Method == http.MethodGet && path == "/containers/json":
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
		// during is what happens as the container is started, and in as something is to run in
		// it. cancel ends the job.
		during func(l *leavingRoot, cancel func())
		in     func(l *leavingRoot, cancel func())
		// gone says that the error is that of the root, and runs that the container still does.
		gone, runs bool
		says       string
	}{
		"a command fails, and the root is there": {runs: true, says: "a command failed"},
		"the root goes as it is started, and a command fails": {during: func(l *leavingRoot, _ func()) { goes(l) },
			gone: true, says: "the container was stopped again, because it can have another folder mounted; before that, the start had failed: up: "},
		"the root goes as a command runs": {in: func(l *leavingRoot, _ func()) { goes(l) },
			gone: true, says: "the container was stopped again"},
		"the root goes, and the job is cancelled": {during: func(l *leavingRoot, cancel func()) { goes(l); cancel() },
			gone: true, says: "the container was stopped again"},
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
				c.in = nil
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
			err = b.Up(ctx)
			if err == nil || errors.As(err, new(*workspace.Unusable)) != c.gone || !strings.Contains(err.Error(), c.says) || c.gone && !strings.HasPrefix(err.Error(), "the workspace root ") {
				t.Errorf("the start came to %v", err)
			}
			if engine.running != c.runs || (engine.starts == 0) != c.ran {
				t.Errorf("the container runs: %t, started %d times, stopped %d times", engine.running, engine.starts, engine.stops)
			}
		})
	}
}
