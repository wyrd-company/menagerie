package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/commits"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
	"github.com/wyrd-company/menagerie/backend/internal/workspacesocket"
)

// gate holds the work of a job until the test lets one through.
type gate chan struct{}

func (g gate) pass(ctx context.Context) error {
	select {
	case <-g:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Run is a throwaway container whose command ends when it is let through.
func (g gate) Run(ctx context.Context, _ throwaway.Command) (int, error) {
	return 1, g.pass(ctx)
}

// Push is a backup that ends when it is let through.
func (g gate) Push(ctx context.Context, _, _ string, _ io.Writer) (bool, error) {
	return true, g.pass(ctx)
}

// TestCommitsAndManagersShareAWorkspacesSlot has a scheduled commit, a commit of
// the workspace's socket and a manager's job hold the workspace in turn, on a host
// that is in the controller's process. Whoever comes second is refused, with the
// job that holds it where one is named, and gets in once that job has ended.
func TestCommitsAndManagersShareAWorkspacesSlot(t *testing.T) {
	dir := t.TempDir()
	folder := filepath.Join(dir, "alpha")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := backup.Init(folder, "alpha"); err != nil {
		t.Fatal(err)
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(folder, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".toha.json", "{}\n")
	write(".devcontainer/devcontainer.json", `{"image": "alpine", "initializeCommand": ["true"]}`)
	if _, err := backup.CommitRoot(folder, "alpha", backup.Output{Record: ".toha.json", Reported: []string{".devcontainer/devcontainer.json"}}, "root", io.Discard); err != nil {
		t.Fatal(err)
	}
	root, err := workspace.NewRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	manager := jobs.NewManager(ctx, jobs.Options{})
	t.Cleanup(manager.Wait)
	t.Cleanup(cancel)
	building, pushing := make(gate), make(gate)
	runtime := devcontainer.New(nil, devcontainer.Options{Containers: building, RunnerImage: func(context.Context) (string, error) { return "runner:sample", nil }})
	cfg := &config.Config{WorkspaceRoot: dir, TemplateService: config.TemplateService{Socket: filepath.Join(dir, "absent.sock")}}
	server := httptest.NewServer(composeServer(t, composition{cfg: cfg, root: root, data: testData(t), runtime: runtime, ctx: ctx, jobs: manager}))
	t.Cleanup(server.Close)

	own := commits.New(commits.Options{Root: root, Jobs: manager,
		Assigned: func(_ context.Context, workspace string) (agentprotocol.Assignment, error) {
			return agentprotocol.Assignment{Workspace: workspace}, nil
		},
		Remote: func(agentprotocol.Assignment) commits.Remote { return pushing }})
	socketFolder, err := os.MkdirTemp("", "ws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(socketFolder) })
	client := filepath.Join(t.TempDir(), workspacesocket.ClientName)
	if err := os.WriteFile(client, []byte("sample client"), 0o755); err != nil {
		t.Fatal(err)
	}
	clock := time.Now()
	sockets, err := workspacesocket.Open(workspacesocket.Options{Folder: socketFolder, WorkspaceRoot: dir, MinInterval: time.Minute, Client: client, Commits: own,
		// Each commit comes long after the one before.
		Now: func() time.Time { clock = clock.Add(time.Hour); return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sockets.Close)
	at, err := sockets.Ensure("alpha")
	if err != nil {
		t.Fatal(err)
	}
	type reply struct {
		status int
		body   string
	}
	fromSocket := func() reply {
		c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(at, devcontainer.WorkspaceSocketName))
		}}}
		resp, err := c.Post("http://workspace"+workspacesocket.CommitsPath, "application/json", bytes.NewReader([]byte(`{"message":"docs: note"}`)))
		if err != nil {
			return reply{0, err.Error()}
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return reply{resp.StatusCode, string(body)}
	}
	fromManager := func() reply {
		resp, err := http.Post(server.URL+"/api/jobs", "application/json", strings.NewReader(`{"operation":"start","workspace":"alpha"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return reply{resp.StatusCode, string(body)}
	}
	// holder is the job that has the workspace, as a browser sees it.
	holder := func(operation string) string {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			resp, err := http.Get(server.URL + "/api/jobs")
			if err != nil {
				t.Fatal(err)
			}
			var list struct{ Jobs []jobs.Snapshot }
			err = json.NewDecoder(resp.Body).Decode(&list)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if len(list.Jobs) > 0 && !list.Jobs[0].State.Terminal() && list.Jobs[0].Operation == operation {
				return list.Jobs[0].JobID
			}
		}
		t.Fatalf("no %s holds the workspace", operation)
		return ""
	}
	refused := func(who string, r reply, id string) {
		t.Helper()
		if r.status != http.StatusConflict || !strings.Contains(r.body, `"workspace-busy"`) || !strings.Contains(r.body, `"activeJobId":"`+id+`"`) {
			t.Errorf("%s: %d %s, while job %s holds the workspace", who, r.status, r.body, id)
		}
		if resp, err := http.Get(server.URL + "/api/jobs/" + id); err != nil || resp.StatusCode != http.StatusOK {
			t.Errorf("%s is sent to a job that is not shown: %v", who, err)
		}
	}
	quiet := func(string, ...any) {}

	// A manager's job holds it.
	write("notes.txt", "one\n")
	if r := fromManager(); r.status != http.StatusAccepted {
		t.Fatalf("the manager's job: %d %s", r.status, r.body)
	}
	id := holder("start")
	if started := own.Sweep(quiet); len(started) != 0 {
		t.Errorf("the schedule started %v", started)
	}
	refused("the socket", fromSocket(), id)
	building <- struct{}{}
	awaitEnd(t, server.URL, id)

	// Then a scheduled commit does.
	if started := own.Sweep(quiet); !slices.Equal(started, []string{"alpha"}) {
		t.Fatalf("the schedule started %v", started)
	}
	id = holder("commit")
	refused("the manager", fromManager(), id)
	refused("the socket", fromSocket(), id)
	pushing <- struct{}{}
	awaitEnd(t, server.URL, id)

	// Then one of the socket.
	write("notes.txt", "two\n")
	committed := make(chan reply, 1)
	go func() { committed <- fromSocket() }()
	id = holder("commit")
	refused("the manager", fromManager(), id)
	if started := own.Sweep(quiet); len(started) != 0 {
		t.Errorf("the schedule started %v", started)
	}
	pushing <- struct{}{}
	if r := <-committed; r.status != http.StatusOK || !strings.Contains(r.body, id) {
		t.Errorf("the socket's commit: %d %s", r.status, r.body)
	}
	awaitEnd(t, server.URL, id)
	if r := fromManager(); r.status != http.StatusAccepted {
		t.Errorf("the manager's job afterwards: %d %s", r.status, r.body)
	}
	building <- struct{}{}
}
