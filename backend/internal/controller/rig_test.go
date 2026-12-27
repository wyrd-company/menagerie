package controller_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// rig is a controller and an agent on a network that a test cuts. Each can be
// stopped and started again, as a process is: the data stays, and what was in
// memory is gone. It runs in a bubble of testing/synctest, whose clock moves
// only when nothing else does.
type rig struct {
	*testing.T
	data    *store.Store
	network *controllertest.Network
	watch   time.Duration
	limits  jobs.Limits

	hosts         *controller.Controller
	stopping      context.CancelFunc
	jobs          *jobs.Manager
	stopAgent     func()
	controllerOff bool

	mu sync.Mutex
	// alerts are what a webhook would hear, "event job".
	alerts []string
	// begun are the jobs whose runner began, by any process of the agent.
	begun []string
	// folders are the workspaces a create has made the folder of.
	folders map[string]bool
	// scripts has a workspace's running job do what the test says.
	scripts map[string]chan func(*jobs.Run) (ended bool, err error)
	refusal error
	// failing is called as the alert of a failed job is raised, which is while
	// its end is shown.
	failing func()
	// ending holds the end of a cancelled job until it is closed, nil for none.
	ending chan struct{}
	// deaf drops each alert before anyone is told, as a webhook does that shuts
	// down.
	deaf bool
	// unrecorded keeps back that an alert was attempted, in attempts.
	unrecorded bool
	attempts   []func()
	// stopPeers disconnect the peers of the test.
	stopPeers []func()
}

// otherHost is where the workspaces whose names begin with "other" are.
const otherHost = "host-b"

func hostOf(workspace string) string {
	if strings.HasPrefix(workspace, "other") {
		return otherHost
	}
	return controllertest.Host
}

// inBubble runs a test on a rig whose controller and agent are connected.
func inBubble(t *testing.T, test func(r *rig)) { inBubbleWith(t, 0, test) }

// inBubbleWith is inBubble with alerts of jobs that ran for watch.
func inBubbleWith(t *testing.T, watch time.Duration, test func(r *rig)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		data, err := store.Open(filepath.Join(t.TempDir(), "menagerie.db"))
		if err != nil {
			t.Fatal(err)
		}
		r := &rig{T: t, data: data, network: &controllertest.Network{}, watch: watch, folders: map[string]bool{}, scripts: map[string]chan func(*jobs.Run) (bool, error){}}
		defer func() {
			for _, stop := range r.stopPeers {
				stop()
			}
			r.stopController()
			r.stopAgent()
			if err := data.Close(); err != nil {
				t.Error(err)
			}
		}()
		r.startController()
		r.startAgent()
		synctest.Wait()
		test(r)
	})
}

func (r *rig) startController() {
	ctx, cancel := context.WithCancel(context.Background())
	r.hosts, r.stopping, r.controllerOff = controller.New(ctx, controller.Options{
		Version: "1.0.0", HostOf: hostOf, Data: r.data,
		Alerts: hearing{r}, LongRunning: r.watch, Logf: r.Logf,
	}), cancel, false
	r.network.Reach(r.hosts)
}

func (r *rig) stopController() {
	if r.controllerOff {
		return
	}
	r.controllerOff = true
	r.network.Reach(nil)
	r.stopping()
	r.hosts.Wait()
}

func (r *rig) startAgent() {
	process, end := context.WithCancel(context.Background())
	r.jobs = jobs.NewManager(process, jobs.Options{Limits: r.limits})
	operations := agent.Operations{}
	for _, name := range []string{"create", "start", "rebuild", "upgrade", "commit", "apply-policies"} {
		operations[name] = r.operation
	}
	a := agent.New(process, agent.Options{
		Host: func() agentprotocol.Host {
			return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}
		},
		Jobs: r.jobs, Operations: operations, Interviews: interviews{r}, Logf: r.Logf,
	})
	ended := make(chan struct{})
	go func() { defer close(ended); a.Run(process, r.network.Dial) }()
	manager := r.jobs
	r.stopAgent = func() { end(); <-ended; manager.Wait(); r.stopAgent = func() {} }
}

// restartAgent ends the agent's process, with its jobs, and starts another,
// which connects.
func (r *rig) restartAgent() {
	r.network.Cut()
	r.stopAgent()
	r.network.Restore()
	r.startAgent()
	r.connect()
}

// connect waits until the agent has connected again.
func (r *rig) connect() {
	r.Helper()
	// Both sides know of a cut by then.
	synctest.Wait()
	r.network.Restore()
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	if err := r.hosts.AwaitHost(ctx, controllertest.Host); err != nil {
		r.Fatal("the agent does not connect again:", err)
	}
	synctest.Wait()
}

// operation is every operation of the agent: a job that does what the test says.
func (r *rig) operation(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refusal != nil {
		return nil, r.refusal
	}
	workspace := command.Assignment.Workspace
	return func(ctx context.Context, run *jobs.Run) error {
		script := make(chan func(*jobs.Run) (bool, error))
		r.mu.Lock()
		r.begun = append(r.begun, run.JobID())
		r.scripts[workspace] = script
		r.mu.Unlock()
		for {
			select {
			case step := <-script:
				if ended, err := step(run); ended {
					return err
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}, nil
}

// refuse has the agent refuse every start-job from here on, nil for none.
func (r *rig) refuse(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refusal = err
}

func (r *rig) script(workspace string) chan func(*jobs.Run) (bool, error) {
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.scripts[workspace]
}

// do has the workspace's job do something, and waits until nothing moves.
func (r *rig) do(workspace string, step func(run *jobs.Run)) {
	r.Helper()
	r.step(workspace, func(run *jobs.Run) (bool, error) { step(run); return false, nil })
}

// step has the workspace's running job take a step.
func (r *rig) step(workspace string, step func(*jobs.Run) (ended bool, err error)) {
	r.Helper()
	select {
	case r.script(workspace) <- step:
	case <-time.After(time.Minute):
		r.Fatalf("no job of %s runs", workspace)
	}
	synctest.Wait()
}

// build has the workspace's job write n lines.
func (r *rig) build(workspace string, n int) {
	r.do(workspace, func(run *jobs.Run) {
		run.Phase("build")
		for i := range n {
			fmt.Fprintf(run.Log(""), "step %d\n", i)
		}
	})
}

// end ends the workspace's job.
func (r *rig) end(workspace string, err error) {
	r.Helper()
	r.step(workspace, func(*jobs.Run) (bool, error) { return true, err })
}

// started is what Start returned.
type started struct {
	job *controller.Job
	err error
}

// ask starts a job beside the test, as a request does.
func (r *rig) ask(operation, workspace string) <-chan started {
	out := make(chan started, 1)
	hosts := r.hosts
	go func() {
		job, err := hosts.Start(r.Context(), r.command(operation, workspace))
		out <- started{job, err}
	}()
	synctest.Wait()
	return out
}

func (r *rig) command(operation, workspace string) controller.Command {
	return controller.Command{Workspace: workspace, Operation: operation, Prepare: func(tx *store.Tx, job string) (agentprotocol.Parameters, error) {
		switch operation {
		case "create":
			return agentprotocol.CreateParameters{Template: agentprotocol.PinnedVersion{Version: "1.0.0", Tag: "1.0.0"}}, tx.BeginCreateFrom(workspace, job, "", "")
		case "commit":
			return agentprotocol.CommitParameters{Message: "docs: note"}, nil
		}
		return agentprotocol.NoParameters{}, nil
	}}
}

// start starts a job.
func (r *rig) start(operation, workspace string) *controller.Job {
	r.Helper()
	s := <-r.ask(operation, workspace)
	if s.err != nil {
		r.Fatalf("%s %s: %v", operation, workspace, s.err)
	}
	return s.job
}

// result is what ask came to, and fails the test when it has not.
func (r *rig) result(asked <-chan started) started {
	r.Helper()
	synctest.Wait()
	select {
	case s := <-asked:
		return s
	default:
		r.Fatal("the request still waits")
		return started{}
	}
}

// whole checks that the controller shows a job as the agent's engine has it,
// with each of its events.
func (r *rig) whole(id string) {
	r.Helper()
	synctest.Wait()
	theirs, ok := r.jobs.Get(id)
	if !ok {
		r.Fatalf("the agent has no job %s", id)
	}
	ours, ok := r.hosts.Get(id)
	if !ok {
		r.Fatalf("the controller does not show job %s", id)
	}
	if a, b := text(ours.Snapshot()), text(theirs.Snapshot()); a != b {
		r.Errorf("the controller shows\n%s\nand the agent has\n%s", a, b)
	}
	copied, ended, _ := ours.EventsAfter(0)
	events, over, _ := theirs.EventsAfter(0)
	if a, b := text(copied), text(events); a != b || ended != over {
		r.Errorf("the controller has the events (ended %v)\n%s\nand the agent (ended %v)\n%s", ended, a, over, b)
	}
}

// text is v as JSON. A time that came over the network has no zone of its own.
func text(v any) string {
	switch v := v.(type) {
	case jobs.Snapshot:
		v.CreatedAt = v.CreatedAt.UTC()
		if v.FinishedAt != nil {
			at := v.FinishedAt.UTC()
			v.FinishedAt = &at
		}
		if v.Deadline != nil {
			at := v.Deadline.UTC()
			v.Deadline = &at
		}
		raw, _ := json.Marshal(v)
		return string(raw)
	case []jobs.Event:
		var out []byte
		for _, e := range v {
			out = fmt.Appendf(out, "%d %s %s %s\n", e.ID, e.At.UTC().Format(time.RFC3339Nano), e.Type, e.Data)
		}
		return string(out)
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// ran is how many jobs began to run on the host.
func (r *rig) ran() int {
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.begun)
}

// hears checks the alerts so far.
func (r *rig) hears(want ...string) {
	r.Helper()
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.alerts, want) {
		r.Errorf("the alerts are %q, not %q", r.alerts, want)
	}
}

// hearing records the alerts.
type hearing struct{ r *rig }

func (h hearing) JobFailed(s jobs.Snapshot, attempted func()) {
	if h.r.failing != nil {
		h.r.failing()
	}
	h.r.mu.Lock()
	defer h.r.mu.Unlock()
	if h.r.deaf {
		return
	}
	kind := "without an error"
	if s.Error != nil {
		kind = s.Error.Kind
	}
	h.r.alerts = append(h.r.alerts, fmt.Sprintf("failed %s %s %s", s.Operation, s.Workspace, kind))
	if h.r.unrecorded {
		h.r.attempts = append(h.r.attempts, attempted)
		return
	}
	attempted()
}

func (h hearing) JobLongRunning(s jobs.Snapshot, attempted func()) {
	h.r.mu.Lock()
	defer h.r.mu.Unlock()
	h.r.alerts = append(h.r.alerts, fmt.Sprintf("long-running %s %s in %q", s.Operation, s.Workspace, s.Phase))
	if h.r.unrecorded {
		h.r.attempts = append(h.r.attempts, attempted)
		return
	}
	attempted()
}

// interviews is the agent's: an answer is given to the job of the workspace that
// waits, which emits the next question, and a cancellation ends it.
type interviews struct{ r *rig }

func (i interviews) job(id string) (chan func(*jobs.Run) (bool, error), bool) {
	job, ok := i.r.jobs.Get(id)
	if !ok || job.Snapshot().State != jobs.WaitingForAnswers {
		return nil, false
	}
	i.r.mu.Lock()
	defer i.r.mu.Unlock()
	return i.r.scripts[job.Snapshot().Workspace], true
}

func (i interviews) Answer(ctx context.Context, id string, _, submission json.RawMessage) (json.RawMessage, error) {
	script, waits := i.job(id)
	if !waits {
		return nil, agent.ErrNotWaiting
	}
	reply := make(chan json.RawMessage, 1)
	script <- func(run *jobs.Run) (bool, error) {
		run.Phase("interview")
		next := json.RawMessage(fmt.Sprintf(`{"after":%s}`, submission))
		if err := run.Emit("interview", next); err != nil {
			return true, err
		}
		reply <- next
		return false, run.SetState(jobs.WaitingForAnswers)
	}
	return <-reply, nil
}

func (i interviews) Cancel(id string) bool {
	script, waits := i.job(id)
	if waits {
		ending := i.r.ending
		go func() {
			if ending != nil {
				<-ending
			}
			script <- func(*jobs.Run) (bool, error) { return true, jobs.ErrEnded }
		}()
	}
	return waits
}

// question has the workspace's job ask, and wait for the answer.
func (r *rig) question(workspace string) {
	r.do(workspace, func(run *jobs.Run) {
		run.Phase("interview")
		if err := run.Emit("interview", json.RawMessage(`{"question":1}`)); err != nil {
			r.Error(err)
		}
		if err := run.SetState(jobs.WaitingForAnswers); err != nil {
			r.Error(err)
		}
	})
}

// speak connects an agent of another host that says hello and then only what the
// test sends.
func (r *rig) speak(host string, hello agentprotocol.Hello) func(agentprotocol.Report) {
	r.Helper()
	hello.Host = agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}
	hello.ProcessID = agentprotocol.NewID()
	ctx, end := context.WithCancel(context.Background())
	sessions, ended := make(chan *agentsession.Session, 1), make(chan struct{})
	requests := agentsession.Requests{}
	agentsession.Answers(requests, func(_ context.Context, _ *agentsession.Session, p agentprotocol.JobEvents) (agentprotocol.JobEventsResult, error) {
		return agentprotocol.JobEventsResult{LastEventID: p.After}, nil
	})
	go func() {
		defer close(ended)
		agentsession.Run(ctx, agentsession.AgentOptions{
			Dial: r.hosts.Pipe(host), Hello: func() agentprotocol.Hello { return hello },
			Handler: agentsession.Handler{Answer: requests.Answer, Started: func(_ context.Context, s *agentsession.Session) { sessions <- s }},
		})
	}()
	r.Cleanup(func() { end(); <-ended })
	session := <-sessions
	return func(report agentprotocol.Report) {
		r.Helper()
		if err := session.Send(r.Context(), report); err != nil {
			r.Error(err)
		}
		synctest.Wait()
	}
}

// refuseDeletes has the database refuse to remove any workspace from here on.
func (r *rig) refuseDeletes() {
	r.Helper()
	db, err := sql.Open("sqlite", "file:"+r.data.Path()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		r.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER kept BEFORE DELETE ON workspaces BEGIN SELECT RAISE(ABORT, 'kept'); END`); err != nil {
		r.Fatal(err)
	}
}
