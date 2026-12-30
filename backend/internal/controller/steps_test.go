package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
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

// inside is a controller that host-a is present at, with a process and no session. A
// process of no name is not there.
func inside(t *testing.T, process string) *Controller {
	t.Helper()
	data, err := store.Open(filepath.Join(t.TempDir(), "menagerie.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := data.AddHost(t.Context(), "host-a"); err != nil {
		t.Fatal(err)
	}
	if err := data.Update(t.Context(), func(tx *store.Tx) error { return tx.AddWorkspace("alpha", "host-a") }); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	c, err := New(ctx, Options{Version: "1.0.0", Data: data})
	if err != nil {
		t.Fatal(err)
	}
	if process != "" {
		c.hosts["host-a"] = &presence{process: process, assigner: newAssigner()}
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
	c.tell(c.ctx, "host-a", "process", id, workspace, happened{h: getsEvent, event: jobs.Event{ID: 1, At: time.Now(), Type: jobs.EventState, Data: []byte(`{"state":"running"}`)}})
}

func (c *Controller) succeeds(id, workspace string) {
	c.tell(c.ctx, "host-a", "process", id, workspace, happened{h: getsResult, event: jobs.Event{ID: 2, At: time.Now(), Type: jobs.EventResult, Data: []byte(`{"state":"succeeded"}`)}})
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
					if snap, ok := c.Active("host-a", "alpha"); !ok || snap.State.Terminal() {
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
// can be opened and has failed, or to none when its command was not sent yet.
func TestARestartFindsNoJobThatIsNotAskedFor(t *testing.T) {
	c := inside(t, "")
	_, end := connect(c)
	defer end()
	if err := c.AwaitHost(t.Context(), "host-a"); err != nil {
		t.Fatal(err)
	}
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
	parameters := func(*store.Tx, store.Create) (agentprotocol.Parameters, error) {
		return agentprotocol.CreateParameters{Template: agentprotocol.PinnedVersion{Version: "1.0.0", Tag: "1.0.0"}}, nil
	}
	limit, stopped := context.WithTimeout(t.Context(), time.Minute) // For a create that hangs.
	defer stopped()
	for i := range 500 {
		job, err := c.Start(limit, Command{Workspace: "alpha", Operation: agentprotocol.OperationCreate, Prepare: parameters})
		if errors.Is(err, ErrOffline) {
			if left := c.List(); len(left) > 0 {
				t.Fatalf("create %d is refused and leaves %+v", i, left)
			}
			continue
		}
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

// TestNothingIsSentForAJobThatEnds asks in each state whether the command can be sent, as
// its sender does right before each write, and ends with a job whose name is released.
func TestNothingIsSentForAJobThatEnds(t *testing.T) {
	c := inside(t, "process")
	for state, want := range map[state]bool{chosen: true, sent: true, shown: true, cancelling: true, cancelled: true, unanswered: false, ended: false} {
		job := c.newJob(agentprotocol.NewID(), "alpha", "host-a", "process")
		job.state = state
		if got := c.happen(job, happened{h: isSent}); got != want {
			t.Errorf("%s: it can be sent: %v", state, got)
		}
		if state == chosen && job.state != sent || state != chosen && job.state != state {
			t.Errorf("%s: it is %s then", state, job.state)
		}
	}
	job := c.newJob(agentprotocol.NewID(), "alpha", "host-a", "process")
	job.state, job.held = sent, []happened{{h: isRefused}}
	if c.happen(job, happened{h: isSent}) || len(job.held) != 1 {
		t.Errorf("it can be sent while its name is released, and %d things wait", len(job.held))
	}
	job.held = nil
	c.happen(job, happened{h: isRefused, refusal: ErrNoJob})
	if c.happen(job, happened{h: isSent}) {
		t.Error("it can be sent when it is gone")
	}
}

// TestARestartBeforeTheCommandWasSentLeavesNoJob has the hello of another process find a
// job that the end of the session before did not: it was put in the list after that.
func TestARestartBeforeTheCommandWasSentLeavesNoJob(t *testing.T) {
	c := inside(t, "process")
	job := c.newJob(agentprotocol.NewID(), "alpha", "host-a", "gone")
	job.state = chosen
	c.list(job)
	c.happen(job, happened{h: restarts})
	if err := c.settled(t.Context(), job); err != nil || job.refusal != ErrOffline || !job.stays {
		t.Errorf("who waits gets %v and %v, and policies stay queued: %v", err, job.refusal, job.stays)
	}
	if _, ok := c.job(job.id); ok {
		t.Error("the job is there")
	}
}

// TestAnOutdatedReplyComesAsTheSessionEnds has the end of the session find the job before
// the reply has made it chosen again. The same process is back by then.
func TestAnOutdatedReplyComesAsTheSessionEnds(t *testing.T) {
	c := inside(t, "")
	limit, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	process, end := connect(c)
	if err := c.AwaitHost(limit, "host-a"); err != nil {
		t.Fatal(err)
	}
	s, _ := c.sessions.Session("host-a")
	job := c.newJob(agentprotocol.NewID(), "alpha", "host-a", process)
	job.state = sent
	c.list(job)
	end()
	defer connectAs(c, process)()
	// The next session opens after the end of this one was told to its jobs.
	for now, open := c.sessions.Session("host-a"); !open || now == s; now, open = c.sessions.Session("host-a") {
		if limit.Err() != nil {
			t.Fatal("the process does not return")
		}
		time.Sleep(100 * time.Microsecond)
	}
	c.happen(job, happened{h: isOutdated, session: s, refusal: &agentprotocol.Error{Kind: agentprotocol.KindAssignmentOutdated, Message: "outdated"}})
	if err := c.settled(limit, job); err != nil || job.refusal != ErrOffline {
		t.Errorf("who waits gets %v and %v", err, job.refusal)
	}
}

// overdue counts the alerts of jobs that ran for long.
type overdue struct{ n int }

func (*overdue) JobFailed(string, jobs.Snapshot, func(context.Context))        {}
func (*overdue) WorkspaceMoved(string, jobs.Snapshot, func(context.Context))   {}
func (o *overdue) JobLongRunning(string, jobs.Snapshot, func(context.Context)) { o.n++ }

// TestATimerThatComesAsTheHostGoesDecidesNothing has the time of a job pass as its
// session ends, before the cut has stopped the timer, and again when the host is there.
func TestATimerThatComesAsTheHostGoesDecidesNothing(t *testing.T) {
	c := inside(t, "")
	alerts := &overdue{}
	c.opts.Alerts = alerts
	job := c.newJob(agentprotocol.NewID(), "alpha", "host-a", "process")
	job.state, job.limit, job.since, job.open = shown, time.Minute, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)
	c.list(job)
	c.happen(job, happened{h: runsLong})
	if alerts.n != 0 {
		t.Error("a job of a host that is away is told to run for long")
	}
	c.hosts["host-a"] = &presence{process: "process", assigner: newAssigner()}
	c.happen(job, happened{h: runsLong})
	if alerts.n != 1 {
		t.Errorf("%d alerts when the host is there", alerts.n)
	}
}

// connect opens a session of another process of host-a, which connects once and answers
// nothing. It returns that process and what ends it.
func connect(c *Controller) (process string, end func()) {
	process = agentprotocol.NewID()
	return process, connectAs(c, process)
}

func connectAs(c *Controller, process string) (end func()) {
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
	return func() { stop(); <-ended }
}

// TestAnAgentIsReplacedWhileACreateIsAdmitted has the agent's process end while a
// create is prepared, and the session of another open before the create's job is in the
// list. What the controller knows is kept from both until both wait for it. No agent
// was sent the command, so nothing is left of it.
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
		if err := c.AwaitHost(limit, "host-a"); err != nil {
			t.Fatal(err)
		}
		prepared := make(chan struct{})
		type started struct {
			job *Job
			err error
		}
		starting := make(chan started, 1)
		go func() {
			job, err := c.Start(limit, Command{Workspace: name, Operation: agentprotocol.OperationCreate, Prepare: func(tx *store.Tx, asked store.Create) (agentprotocol.Parameters, error) {
				err := tx.BeginCreate(asked, "", "")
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
		if !errors.Is(s.err, ErrOffline) {
			t.Fatalf("create %d gets %+v", i, s)
		}
		present(second)
		if left := c.List(); len(left) > 0 {
			t.Errorf("create %d leaves %+v", i, left)
		}
		if exists, err := c.opts.Data.Exists(limit, name); err != nil || exists {
			t.Errorf("the name of create %d is reserved: %v, %v", i, exists, err)
		}
		endSecond()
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
	go func() { snap, _ := c.Active("host-a", workspaces[0]); found <- snap.JobID }()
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
