package controller_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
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
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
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
	// moveLimit is how long a move can take, 0 for ever.
	moveLimit time.Duration

	// own is the data of the agent, root where its workspaces are and records what its
	// jobs have the controller record. They are nil in a rig of peers alone.
	own     *agentstore.Store
	root    *workspace.Root
	records *agent.Records
	// several says that the data has more hosts than one, so that a create names its own.
	several bool

	hosts         *controller.Controller
	stopping      context.CancelFunc
	jobs          *jobs.Manager
	stopAgent     func()
	controllerOff bool

	// holds has the webhook's address answer once it is closed, nil for at once.
	holds chan struct{}
	// webhook sends the alerts, whichever controller runs.
	webhook *alerts.Webhook

	mu sync.Mutex
	// heard is what a webhook would hear, "event job".
	heard []string
	// context is that of the job that began last.
	context context.Context
	// begun are the jobs whose runner began, by any process of the agent.
	begun []string
	// scripts has a workspace's running job do what the test says.
	scripts map[string]chan func(*jobs.Run) (ended bool, err error)
	// runs has the last job of each workspace.
	runs    map[string]*jobs.Run
	refusal error
	// logged are the controller's lines.
	logged []string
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
	attempts   []func(context.Context)
	// backups is the backup repository of each create, "" for none.
	backups string
	// commit is that of the template of each create, nil for none.
	commit *string
	// prepares is called while a command is prepared, nil for nothing.
	prepares func(job string)
	// looks is called before the host of a workspace is told, nil for nothing.
	looks func(workspace string)
	// found is called once, when the next one is told, nil for nothing.
	found func()
	// unlocated is why the host of a workspace cannot be told, nil when it can.
	unlocated error
	// mute has no peer say which credentials its host offers.
	mute bool
	// stopPeers disconnect the peers of the test.
	stopPeers []func()
}

// otherHost is where the workspaces whose names begin with "other" are.
const otherHost = "host-b"

// looking is called before the data is asked for the host of a workspace.
func (r *rig) looking(workspace string) (func(), error) {
	r.mu.Lock()
	looks := r.looks
	r.mu.Unlock()
	if looks != nil {
		looks(workspace)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	found := r.found
	if r.found = nil; found == nil {
		found = func() {}
	}
	return found, r.unlocated
}

func hostOf(workspace string) string {
	if strings.HasPrefix(workspace, "other") {
		return otherHost
	}
	return controllertest.Host
}

// has gives a workspace its data on its host, as one that is there. The folder of one of
// the agent's host is there too.
func (r *rig) has(workspaces ...string) {
	r.Helper()
	for _, name := range workspaces {
		if hostOf(name) == controllertest.Host && r.root != nil {
			r.makes(name)
		}
		if err := errors.Join(r.data.AddHost(r.Context(), hostOf(name)), r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.AddWorkspace(name, hostOf(name)) })); err != nil {
			r.Fatal(err)
		}
	}
	// The hosts have their assignments by then.
	synctest.Wait()
}

// makes makes the folder of a workspace on the agent's host, as its create does while it runs.
func (r *rig) makes(workspace string) {
	r.Helper()
	var id string
	var creating bool
	if err := r.data.Update(context.Background(), func(tx *store.Tx) (err error) {
		if _, creating, err = tx.Creating(workspace); err == nil {
			id, err = tx.WorkspaceID(workspace)
		}
		return err
	}); err != nil {
		r.Fatal(err)
	}
	r.mu.Lock()
	run := r.runs[workspace]
	r.mu.Unlock()
	err := error(nil)
	if creating && run != nil {
		err = run.Make(context.Background(), id)
	} else {
		err = os.MkdirAll(filepath.Join(r.root.Path(), workspace), 0o755)
	}
	if err != nil {
		r.Fatal(err)
	}
}

// exists says whether the data has a workspace of that name.
func (r *rig) exists(workspace string) bool {
	r.Helper()
	exists, err := r.data.Exists(r.Context(), workspace)
	if err != nil {
		r.Fatal(err)
	}
	return exists
}

// locate has the host of every workspace unknown for a reason, or known again.
func (r *rig) locate(unlocated error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unlocated = unlocated
}

// lingers keeps back until over is called what host these workspaces are on. A session
// in which someone waits for that is over with a cut, and its host is still told to be
// there.
func (r *rig) lingers(of func(workspace string) bool) (over func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	held := make(chan struct{})
	r.looks = func(workspace string) {
		if of(workspace) {
			<-held
		}
	}
	return func() { close(held) }
}

// empty are the databases of a controller and of an agent with nothing in them. To make
// them takes longer than most tests.
var empty = sync.OnceValues(func() (out [2][]byte, err error) {
	folder, err := os.MkdirTemp("", "menagerie")
	if err != nil {
		return out, err
	}
	defer os.RemoveAll(folder)
	for i, open := range []func(path string) (interface{ Close() error }, error){
		func(path string) (interface{ Close() error }, error) { return store.Open(path) },
		func(path string) (interface{ Close() error }, error) { return agentstore.Open(path) },
	} {
		path := filepath.Join(folder, fmt.Sprint(i))
		data, err := open(path)
		if err != nil {
			return out, err
		}
		if err := data.Close(); err != nil {
			return out, err
		}
		if out[i], err = os.ReadFile(path); err != nil {
			return out, err
		}
	}
	return out, nil
})

// inBubble runs a test on a rig whose controller and agent are connected.
func inBubble(t *testing.T, test func(r *rig)) { inBubbleWith(t, 0, test) }

// inBubbleWith is inBubble with alerts of jobs that ran for watch.
func inBubbleWith(t *testing.T, watch time.Duration, test func(r *rig)) {
	t.Helper()
	inRig(t, watch, true, test)
}

// amongPeers runs a test on a rig with a controller and no agent but the peers that the
// test connects.
func amongPeers(t *testing.T, test func(r *rig)) { amongPeersWith(t, 0, test) }

// amongPeersWith is amongPeers with alerts of jobs that ran for watch.
func amongPeersWith(t *testing.T, watch time.Duration, test func(r *rig)) {
	t.Helper()
	inRig(t, watch, false, test)
}

func inRig(t *testing.T, watch time.Duration, withAgent bool, test func(r *rig)) {
	t.Helper()
	t.Parallel()
	databases, err := empty()
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "menagerie.db")
		if err := os.WriteFile(path, databases[0], 0o600); err != nil {
			t.Fatal(err)
		}
		data, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		r := &rig{T: t, data: data, network: &controllertest.Network{}, watch: watch, scripts: map[string]chan func(*jobs.Run) (bool, error){}, runs: map[string]*jobs.Run{}, stopAgent: func() {}}
		if r.webhook, err = alerts.New(alerts.Options{URL: "https://hook.example.test", Origin: "https://menagerie.example.test", Logf: r.logs, Transport: hearing{r}}); err != nil {
			t.Fatal(err)
		}
		defer func() {
			for _, stop := range r.stopPeers {
				stop()
			}
			r.stopController()
			r.stopAgent()
			r.webhook.Close()
			if err := data.Close(); err != nil {
				t.Error(err)
			}
			if r.own != nil {
				synctest.Wait()
				_ = r.own.Close()
			}
		}()
		if withAgent {
			root := filepath.Join(dir, "workspaces")
			if err := errors.Join(data.AddHost(t.Context(), controllertest.Host), os.Mkdir(root, 0o755), os.WriteFile(filepath.Join(dir, "agent.db"), databases[1], 0o600)); err != nil {
				t.Fatal(err)
			}
			if r.root, err = workspace.NewRoot(root); err != nil {
				t.Fatal(err)
			}
			if r.own, err = agentstore.Open(filepath.Join(dir, "agent.db")); err != nil {
				t.Fatal(err)
			}
		}
		r.startController()
		if withAgent {
			r.startAgent()
		}
		synctest.Wait()
		test(r)
	})
}

func (r *rig) startController() {
	ctx, cancel := context.WithCancel(context.Background())
	hosts, err := controller.New(ctx, controller.Options{
		Version: "1.0.0", Data: r.data,
		Alerts: hearing{r}, LongRunning: r.watch, MoveLimit: r.moveLimit, Logf: r.logs,
	})
	if err != nil {
		r.Fatal(err)
	}
	controller.Looking(hosts, r.looking)
	r.hosts, r.stopping, r.controllerOff = hosts, cancel, false
	r.network.Reach(r.hosts)
}

func (r *rig) logs(format string, args ...any) {
	r.Logf(format, args...)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logged = append(r.logged, fmt.Sprintf(format, args...))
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
	r.jobs = jobs.NewManager(process, jobs.Options{Limits: r.limits, Place: agent.Places(r.own, r.root)})
	operations := agent.Operations{}
	for _, name := range []string{"create", "start", "rebuild", "upgrade", "commit", "apply-policies", "move-backup"} {
		operations[name] = r.operation
	}
	r.records = agent.NewRecords()
	a := agent.New(process, agent.Options{
		Host: func() agentprotocol.Host {
			return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}
		},
		HostRequests: agent.HostRequests{Root: r.root, Status: noContainers{}}, Data: r.own, Records: r.records,
		Jobs: r.jobs, Operations: operations, Interviews: interviews{r}, Logf: r.Logf,
	})
	ended := make(chan struct{})
	go func() { defer close(ended); a.Run(process, r.network.Dial) }()
	manager := r.jobs
	r.stopAgent = func() { end(); <-ended; manager.Wait(); a.Wait(); r.stopAgent = func() {} }
}

type noContainers struct{}

func (noContainers) Status(context.Context, string) (devcontainer.Status, error) {
	return devcontainer.Status{State: devcontainer.StateNoContainer}, nil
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
		r.begun, r.context = append(r.begun, run.JobID()), ctx
		r.scripts[workspace] = script
		r.runs[workspace] = run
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

// ask starts a job beside the test, as a request does. A workspace that no create makes is
// there by then.
func (r *rig) ask(operation, workspace string) <-chan started {
	r.Helper()
	if operation != "create" && !r.exists(workspace) {
		r.has(workspace)
	}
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
	host := ""
	if r.several {
		host = hostOf(workspace)
	}
	return controller.Command{Workspace: workspace, Operation: operation, Host: host, Prepare: func(tx *store.Tx, asked store.Create) (agentprotocol.Parameters, error) {
		if r.prepares != nil {
			r.prepares(asked.Job)
		}
		switch operation {
		case "create":
			return agentprotocol.CreateParameters{Template: agentprotocol.PinnedVersion{Version: "1.0.0", Tag: "1.0.0", Commit: r.commit}}, tx.BeginCreate(asked, "", r.backups)
		case "move-backup":
			return agentprotocol.MoveBackupParameters{Destination: agentprotocol.BackupRepository{ID: "new", Name: "new", URL: "https://git.example.test/new.git"}}, nil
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
// with each of its events, and names the host.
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
	has := theirs.Snapshot()
	has.Host = controllertest.Host
	if a, b := text(ours.Snapshot()), text(has); a != b {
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

// alerts are those so far.
func (r *rig) alerts() []string {
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.heard)
}

// hears checks the alerts so far.
func (r *rig) hears(want ...string) {
	r.Helper()
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.heard, want) {
		r.Errorf("the alerts are %q, not %q", r.heard, want)
	}
}

// hearing gives the alerts to the rig's webhook, but for what the test keeps back.
type hearing struct{ r *rig }

func (h hearing) JobFailed(host string, s jobs.Snapshot, attempted func(context.Context)) {
	if h.r.failing != nil {
		h.r.failing()
	}
	h.raise(h.r.webhook.JobFailed, host, s, attempted)
}

func (h hearing) JobLongRunning(host string, s jobs.Snapshot, attempted func(context.Context)) {
	h.raise(h.r.webhook.JobLongRunning, host, s, attempted)
}

func (h hearing) WorkspaceMoved(host string, s jobs.Snapshot, attempted func(context.Context)) {
	h.raise(h.r.webhook.WorkspaceMoved, host, s, attempted)
}

func (h hearing) raise(send func(string, jobs.Snapshot, func(context.Context)), host string, s jobs.Snapshot, attempted func(context.Context)) {
	h.r.mu.Lock()
	deaf, unrecorded := h.r.deaf, h.r.unrecorded
	h.r.mu.Unlock()
	if deaf {
		return
	}
	if unrecorded {
		record := attempted
		attempted = func(context.Context) {
			h.r.mu.Lock()
			defer h.r.mu.Unlock()
			h.r.attempts = append(h.r.attempts, record)
		}
	}
	send(host, s, attempted)
}

// RoundTrip is what the webhook's address hears.
func (h hearing) RoundTrip(request *http.Request) (*http.Response, error) {
	var a alerts.Payload
	if err := json.NewDecoder(request.Body).Decode(&a); err != nil {
		return nil, err
	}
	if a.Host == "" {
		h.r.Error("the alert is missing its host")
	}
	line := fmt.Sprintf("long-running %s %s in %q", a.Operation, a.Workspace, a.Phase)
	if a.Event == alerts.EventJobFailed {
		kind := "without an error"
		if a.Error != nil {
			kind = a.Error.Kind
		}
		line = fmt.Sprintf("failed %s %s %s", a.Operation, a.Workspace, kind)
	}
	if a.Event == alerts.EventWorkspaceMoved {
		line = fmt.Sprintf("moved %s from %s to %s, on %s", a.Workspace, a.From, a.To, a.Host)
	}
	h.r.mu.Lock()
	h.r.heard = append(h.r.heard, line)
	holds := h.r.holds
	h.r.mu.Unlock()
	if holds != nil {
		select {
		case <-holds:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
	}
	return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: request}, nil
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
	if err := r.data.AddHost(r.Context(), host); err != nil {
		r.Fatal(err)
	}
	r.several = true
	ctx, end := context.WithCancel(context.Background())
	sessions, ended := make(chan *agentsession.Session, 1), make(chan struct{})
	requests := agentsession.Requests{}
	agentsession.Answers(requests, func(_ context.Context, _ *agentsession.Session, p agentprotocol.JobEvents) (agentprotocol.JobEventsResult, error) {
		return agentprotocol.JobEventsResult{LastEventID: p.After}, nil
	})
	agentsession.Answers(requests, func(_ context.Context, _ *agentsession.Session, p agentprotocol.Assign) (agentprotocol.AssignResult, error) {
		return agentprotocol.AssignResult{Revision: p.Revision}, nil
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

// locked has another process hold the database, so that every look at it and every
// change of it fails, until over is called.
func (r *rig) locked() (over func()) {
	r.Helper()
	db, err := sql.Open("sqlite", "file:"+r.data.Path()+"?_txlock=immediate")
	if err != nil {
		r.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		r.Fatal(err)
	}
	return sync.OnceFunc(func() {
		if err := errors.Join(tx.Rollback(), db.Close()); err != nil {
			r.Error(err)
		}
		// Whatever is tried again has been.
		time.Sleep(11 * time.Second)
		synctest.Wait()
	})
}

// unread has the data used by something else from the moment in which what ask begins has
// found the host of its workspace, until over is called.
func (r *rig) unread(ask func()) (over func()) {
	r.Helper()
	r.found = func() { over = r.occupied() }
	ask()
	synctest.Wait()
	return over
}

// occupied has something of this process use the database, so that everything else
// waits for it, until over is called.
func (r *rig) occupied() (over func()) {
	r.Helper()
	began, release, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		ended <- r.data.Update(context.Background(), func(*store.Tx) error { close(began); <-release; return nil })
	}()
	<-began
	over = sync.OnceFunc(func() {
		close(release)
		if err := <-ended; err != nil {
			r.Error(err)
		}
	})
	// A test that ends before gives it back too.
	r.stopPeers = append([]func(){over}, r.stopPeers...)
	return over
}
