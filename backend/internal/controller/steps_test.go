package controller

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// These tests are inside the package, because they are about what happens between two
// steps, or what is not read, which nobody outside can arrange.

// inside is a controller that host-a is present at, with a process and no session.
func inside(t *testing.T, process string) *Controller {
	t.Helper()
	data, err := store.Open(filepath.Join(t.TempDir(), "menagerie.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	c := New(ctx, Options{Version: "1.0.0", HostOf: func(string) string { return "host-a" }, Data: data})
	c.hosts["host-a"] = &presence{process: process}
	t.Cleanup(func() {
		stop()
		c.Wait()
		if err := data.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}

// TestARestartFindsNoJobThatIsNotAskedFor has the agent's process end again and again
// while creates are asked for, as starting settles it. Each create comes to a job that
// can be opened and has failed.
func TestARestartFindsNoJobThatIsNotAskedFor(t *testing.T) {
	c := inside(t, "gone")
	stop := make(chan struct{})
	var restarting sync.WaitGroup
	for range 4 {
		restarting.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, job := range c.those(func(*Job) bool { return true }) {
					if _, known := job.look(); !known {
						c.happen(job, happened{h: restarts})
					}
				}
			}
		})
	}
	defer func() { close(stop); restarting.Wait() }()
	for i := range 500 {
		job, err := c.Start(t.Context(), Command{Workspace: "alpha", Operation: agentprotocol.OperationCreate})
		if err != nil {
			t.Fatal(err)
		}
		snap := job.Snapshot()
		if _, ok := c.Get(job.ID()); !ok || snap.State != jobs.Failed || snap.Error.Kind != KindAgentRestarted {
			t.Fatalf("create %d is answered with %+v, which can be opened: %v", i, snap, ok)
		}
		// So that the next has no more to look through.
		c.mu.Lock()
		delete(c.jobs, job.id)
		c.mu.Unlock()
	}
}

// TestTheActiveJobIsLookedForInItsWorkspaceAlone keeps every job of 39 workspaces from
// being read while the jobs of one of them are.
func TestTheActiveJobIsLookedForInItsWorkspaceAlone(t *testing.T) {
	c := inside(t, "process")
	event := func(id string, number int64, kind, data string) jobs.Event {
		return jobs.Event{ID: number, At: time.Now(), Type: kind, Data: []byte(data)}
	}
	workspaces := make([]string, 40)
	for i := range workspaces {
		workspaces[i] = "workspace-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		for range 100 {
			id := agentprotocol.NewID()
			c.tell("host-a", "process", id, workspaces[i], happened{h: getsEvent, event: event(id, 1, jobs.EventState, `{"state":"running"}`)})
			c.tell("host-a", "process", id, workspaces[i], happened{h: getsResult, event: event(id, 2, jobs.EventResult, `{"state":"succeeded"}`)})
		}
	}
	active := agentprotocol.NewID()
	c.tell("host-a", "process", active, workspaces[0], happened{h: getsEvent, event: event(active, 1, jobs.EventState, `{"state":"running"}`)})
	others := c.those(func(job *Job) bool { return job.workspace != workspaces[0] })
	if len(others) != 3900 {
		t.Fatalf("%d jobs", len(others))
	}
	for _, job := range others {
		job.mu.Lock()
	}
	found := make(chan string, 1)
	go func() { snap, _ := c.Active(workspaces[0]); found <- snap.JobID }()
	select {
	case id := <-found:
		if id != active {
			t.Errorf("the workspace's job is %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Error("it waits for a job of another workspace")
	}
	for _, job := range others {
		job.mu.Unlock()
	}
}
