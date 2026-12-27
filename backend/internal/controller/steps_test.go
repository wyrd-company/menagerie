package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// These tests are inside the package, because they are about what happens between two
// steps, or what is not read, which nobody outside can arrange.

func onHostA(context.Context, string) (string, error) { return "host-a", nil }

// inside is a controller that host-a is present at, with a process and no session. A
// process of no name is not there.
func inside(t *testing.T, process string) *Controller {
	t.Helper()
	data, err := store.Open(filepath.Join(t.TempDir(), "menagerie.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	c, err := New(ctx, Options{Version: "1.0.0", WorkspaceHost: onHostA, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	if process != "" {
		c.hosts["host-a"] = &presence{process: process}
	}
	t.Cleanup(func() {
		stop()
		c.Wait()
		if err := data.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}

// begins and succeeds are the two events of a job.
func (c *Controller) begins(id, workspace string) {
	c.tell("host-a", "process", id, workspace, happened{h: getsEvent, event: jobs.Event{ID: 1, At: time.Now(), Type: jobs.EventState, Data: []byte(`{"state":"running"}`)}})
}

func (c *Controller) succeeds(id, workspace string) {
	c.tell("host-a", "process", id, workspace, happened{h: getsResult, event: jobs.Event{ID: 2, At: time.Now(), Type: jobs.EventResult, Data: []byte(`{"state":"succeeded"}`)}})
}

// TestTheActiveJobIsUnfinished looks for a workspace's job without a pause while its
// jobs end.
func TestTheActiveJobIsUnfinished(t *testing.T) {
	c := inside(t, "process")
	for range 2000 {
		id := agentprotocol.NewID()
		c.begins(id, "alpha")
		found := make(chan jobs.Snapshot, 4)
		var looking sync.WaitGroup
		for range cap(found) {
			looking.Add(1)
			go func() {
				looking.Done()
				for {
					if snap, ok := c.Active("alpha"); !ok || snap.State.Terminal() {
						found <- snap
						return
					}
				}
			}()
		}
		looking.Wait()
		c.succeeds(id, "alpha")
		for range cap(found) {
			if snap := <-found; snap.JobID != "" {
				t.Fatalf("the workspace's unfinished job is %+v", snap)
			}
		}
		c.mu.Lock()
		delete(c.jobs, id)
		c.mu.Unlock()
	}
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

// connect opens a session of another process of host-a, which connects once and answers
// nothing. It returns that process and what ends it.
func connect(c *Controller) (process string, end func()) {
	process = agentprotocol.NewID()
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	dialed := false
	dial := func(ctx context.Context) (io.ReadWriteCloser, error) {
		if dialed {
			return nil, errors.New("this process has gone")
		}
		dialed = true
		return c.Pipe("host-a")(ctx)
	}
	go func() {
		defer close(ended)
		agentsession.Run(ctx, agentsession.AgentOptions{Dial: dial, Hello: func() agentprotocol.Hello {
			return agentprotocol.Hello{At: time.Now(), ProcessID: process,
				Host: agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}}
		}, Handler: agentsession.Handler{Answer: func(ctx context.Context, _ *agentsession.Session, _ agentprotocol.Params) (agentprotocol.Result, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}})
	}()
	return process, func() { stop(); <-ended }
}

// TestAnAgentIsReplacedWhileACreateIsAdmitted has the agent's process end while a
// create is prepared, and the session of another open before the create's job is in the
// list. What the controller knows is kept from both until both wait for it.
func TestAnAgentIsReplacedWhileACreateIsAdmitted(t *testing.T) {
	c := inside(t, "")
	limit, end := context.WithTimeout(t.Context(), 20*time.Second)
	defer end()
	present := func(process string) {
		t.Helper()
		for p := c.on("host-a"); p == nil || p.process != process; p = c.on("host-a") {
			if limit.Err() != nil {
				t.Fatal("the process is not there")
			}
			time.Sleep(100 * time.Microsecond)
		}
	}
	for i := range 50 {
		name := fmt.Sprintf("workspace-%d", i)
		first, endFirst := connect(c)
		present(first)
		prepared := make(chan struct{})
		type started struct {
			job *Job
			err error
		}
		starting := make(chan started, 1)
		go func() {
			job, err := c.Start(limit, Command{Workspace: name, Operation: agentprotocol.OperationCreate, Prepare: func(tx *store.Tx, id string) (agentprotocol.Parameters, error) {
				err := tx.BeginCreateFrom(name, id, "", "")
				endFirst()
				c.mu.Lock()
				close(prepared)
				return agentprotocol.CreateParameters{Template: agentprotocol.PinnedVersion{Version: "1.0.0", Tag: "1.0.0"}}, err
			}})
			starting <- started{job, err}
		}()
		<-prepared
		second, endSecond := connect(c)
		// Until both wait, for so long that each gets it in its turn.
		time.Sleep(2 * time.Millisecond)
		c.mu.Unlock()
		s := <-starting
		if s.err != nil {
			t.Fatalf("create %d: %v", i, s.err)
		}
		snap := s.job.Snapshot()
		if _, ok := c.Get(s.job.ID()); !ok || snap.State != jobs.Failed || snap.Error.Kind != KindAgentRestarted {
			t.Errorf("create %d is answered with %+v, which can be opened: %v", i, snap, ok)
		}
		present(second)
		// Its folder may be there.
		if exists, err := c.opts.Data.Exists(limit, name); err != nil || !exists {
			t.Errorf("the name of create %d is reserved: %v, %v", i, exists, err)
		}
		endSecond()
	}
}

// TestAForgottenAlertIsNotRemembered has an agent's hello name one of two jobs whose
// alerts were attempted.
func TestAForgottenAlertIsNotRemembered(t *testing.T) {
	c := inside(t, "process")
	kept, gone, other := store.Alert{Host: "host-a", Job: "kept", Event: "job-failed"}, store.Alert{Host: "host-a", Job: "gone", Event: "job-failed"}, store.Alert{Host: "host-b", Job: "gone", Event: "job-failed"}
	for _, a := range []store.Alert{kept, gone, other} {
		if !c.raises(a) || c.raises(a) {
			t.Errorf("%+v is not raised once", a)
		}
		if err := c.opts.Data.RecordAlert(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.keepAlerts(t.Context(), "host-a", []string{"kept"}); err != nil {
		t.Fatal(err)
	}
	recorded, err := c.opts.Data.Alerts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for a, want := range map[store.Alert]bool{kept: true, gone: false, other: true} {
		if c.raised[a] != want || slices.Contains(recorded, a) != want {
			t.Errorf("%+v is remembered: %v, and recorded: %v", a, c.raised[a], slices.Contains(recorded, a))
		}
	}
}

// TestTheActiveJobIsLookedForInItsWorkspaceAlone keeps every job of 39 workspaces from
// being read while the jobs of one of them are.
func TestTheActiveJobIsLookedForInItsWorkspaceAlone(t *testing.T) {
	c := inside(t, "process")
	workspaces := make([]string, 40)
	for i := range workspaces {
		workspaces[i] = "workspace-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		for range 100 {
			id := agentprotocol.NewID()
			c.begins(id, workspaces[i])
			c.succeeds(id, workspaces[i])
		}
	}
	active := agentprotocol.NewID()
	c.begins(active, workspaces[0])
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
