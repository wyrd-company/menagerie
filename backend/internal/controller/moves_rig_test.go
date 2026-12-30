package controller_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// world is a controller with hosts that move workspaces. A host does each step at once, on a model
// of what it would have, unless the test holds the step or has it fail. The model takes the worst
// moment of each step: a container runs as soon as its start begins, and until its stop has ended.
// After every change it checks that no workspace runs on two hosts.
type world struct {
	*rig
	mu    sync.Mutex
	hosts map[string]*simulated
	// gates hold a step, such as "move-stop site-a", until they are closed.
	gates map[string]chan struct{}
	// faults are what a step fails with, one each time, and refusals what its command is refused with.
	faults, refusals map[string][]error
	// commands are those of the steps, in the order in which they came, as "move-stop site-a".
	commands []string
	started  []agentprotocol.StartJob
	// others are those of every other job.
	others []string
	// deaf are the steps that end by themselves when they are cancelled.
	deaf map[string]bool
	// confirmed are the workspaces for which a manager said that a host is off that is not.
	confirmed map[string]bool
}

// simulated is a host and its agent.
type simulated struct {
	w       *world
	name    string
	network *controllertest.Network

	// What it keeps, also when its agent restarts.
	folders  map[string]*folder
	assigned map[string]agentprotocol.Assignment
	revision int64
	plan     func(agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error)
	planned  []agentprotocol.PlanMove

	// What its agent's process has.
	process string
	ctx     context.Context
	kill    context.CancelFunc
	working *sync.WaitGroup
	known   []*simulatedJob
	session *agentsession.Session
	// connected ends with the session.
	connected context.Context
	off       bool
}

type folder struct {
	id      string
	running bool
	ran     bool
	held    string
	copy    *agentprotocol.Copy
	bytes   int
}

type simulatedJob struct {
	command agentprotocol.StartJob
	events  []agentprotocol.Event
	ended   bool
	cancel  context.CancelFunc
}

const (
	siteA, siteB, siteC = "site-a", "site-b", "site-c"
	// subject is the workspace that is moved.
	subject = "alpha"
)

// inWorld runs a test in a world with three hosts, on the first of which is the workspace alpha,
// which runs and has a backup repository.
func inWorld(t *testing.T, test func(w *world)) { inWorldWith(t, 0, 0, test) }

func inWorldWith(t *testing.T, watch, limit time.Duration, test func(w *world)) {
	t.Helper()
	amongPeersWith(t, watch, func(r *rig) {
		w := &world{rig: r, hosts: map[string]*simulated{}, gates: map[string]chan struct{}{}, faults: map[string][]error{}, refusals: map[string][]error{}, confirmed: map[string]bool{}, deaf: map[string]bool{}}
		if limit > 0 {
			r.moveLimit = limit
			r.stopController()
			r.startController()
		}
		w.populates()
		for _, name := range []string{siteA, siteB, siteC} {
			w.arrives(name)
		}
		synctest.Wait()
		test(w)
	})
}

func (w *world) populates() {
	w.Helper()
	w.has(siteA, subject)
}

// has gives a host a workspace that runs.
func (w *world) has(host, name string) {
	w.Helper()
	if err := w.data.AddHost(w.Context(), host); err != nil {
		w.Fatal(err)
	}
	var id string
	if err := w.data.Update(w.Context(), func(tx *store.Tx) (err error) {
		if err = tx.AddWorkspace(name, host); err != nil {
			return err
		}
		if _, err := tx.BackupRepository("sample"); errors.Is(err, store.ErrNoBackupRepository) {
			if _, err := tx.RegisterBackupRepository(store.BackupRepository{ID: "sample", Name: "Sample", URL: "https://git.example.test/sample.git"}); err != nil {
				return err
			}
		}
		if err = tx.SetWorkspaceBackupRepository(name, "sample"); err != nil {
			return err
		}
		id, err = tx.WorkspaceID(name)
		return err
	}); err != nil {
		w.Fatal(err)
	}
	h := w.host(host)
	w.mu.Lock()
	defer w.mu.Unlock()
	h.folders[name] = &folder{id: id, running: true, bytes: 3 << 20}
}

func (w *world) host(name string) *simulated {
	w.mu.Lock()
	defer w.mu.Unlock()
	h := w.hosts[name]
	if h == nil {
		h = &simulated{w: w, name: name, network: &controllertest.Network{Name: name}, folders: map[string]*folder{}, assigned: map[string]agentprotocol.Assignment{}}
		w.hosts[name] = h
	}
	return h
}

// arrives starts the agent of a host.
func (w *world) arrives(name string) {
	w.Helper()
	if err := w.data.AddHost(w.Context(), name); err != nil {
		w.Fatal(err)
	}
	h := w.host(name)
	h.network.Reach(w.rig.hosts)
	h.starts()
	w.stopPeers = append(w.stopPeers, h.dies)
}

func (h *simulated) starts() {
	h.w.mu.Lock()
	h.process, h.known, h.off = agentprotocol.NewID(), nil, false
	h.ctx, h.kill = context.WithCancel(context.Background())
	h.working = &sync.WaitGroup{}
	ctx, working := h.ctx, h.working
	h.w.mu.Unlock()
	working.Go(func() {
		agentsession.Run(ctx, agentsession.AgentOptions{Dial: h.network.Dial, Logf: h.w.Logf, Hello: h.hello, Handler: agentsession.Handler{
			Started: func(ctx context.Context, s *agentsession.Session) {
				h.w.mu.Lock()
				h.session, h.connected = s, ctx
				h.w.mu.Unlock()
				_ = s.Send(ctx, h.inventory())
			},
			Answer: h.answers,
		}})
	})
}

// dies ends the agent's process, with what it did.
func (h *simulated) dies() {
	h.w.mu.Lock()
	h.off = true
	kill, working := h.kill, h.working
	h.w.mu.Unlock()
	kill()
	working.Wait()
}

func (h *simulated) restarts() { h.dies(); h.starts() }

func (h *simulated) hello() agentprotocol.Hello {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	out := agentprotocol.Hello{At: time.Now(), ProcessID: h.process, AssignmentRevision: h.revision, Host: h.is()}
	for _, j := range h.known {
		out.Jobs = append(out.Jobs, agentprotocol.Job{JobID: j.command.JobID, Workspace: j.command.Assignment.Workspace, Operation: j.command.Operation, LastEventID: int64(len(j.events)), Ended: j.ended})
	}
	return out
}

func (h *simulated) is() agentprotocol.Host {
	return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}
}

func (h *simulated) inventory() agentprotocol.Inventory {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	out := agentprotocol.Inventory{Host: h.is(), Workspaces: []agentprotocol.ReportedWorkspace{}}
	for name := range h.folders {
		out.Workspaces = append(out.Workspaces, h.reported(name))
	}
	return out
}

// reported is what the agent says of a folder. The world's lock is held.
func (h *simulated) reported(name string) agentprotocol.ReportedWorkspace {
	f := h.folders[name]
	out := agentprotocol.ReportedWorkspace{Workspace: name, State: agentprotocol.StateStopped, BoundNames: []string{}, Values: map[string]string{}, Copy: f.copy, AppliedRevision: new(int64)}
	if f.running {
		out.State = agentprotocol.StateRunning
	}
	if f.id != "" {
		out.WorkspaceID = &f.id
	}
	if f.held != "" {
		out.HeldFor = &f.held
	}
	return out
}

// reports sends what the host has of a name.
func (h *simulated) reports(name string) {
	h.w.mu.Lock()
	s, report := h.session, agentprotocol.ReportedWorkspace{Workspace: name, State: agentprotocol.StateNoFolder, BoundNames: []string{}, Values: map[string]string{}}
	if h.folders[name] != nil {
		report = h.reported(name)
	}
	h.w.mu.Unlock()
	if s != nil {
		_ = s.Send(h.ctx, agentprotocol.WorkspaceReport{Report: report})
	}
}

func (h *simulated) answers(ctx context.Context, s *agentsession.Session, params agentprotocol.Params) (agentprotocol.Result, error) {
	switch p := params.(type) {
	case agentprotocol.Assign:
		h.w.mu.Lock()
		h.revision, h.assigned = p.Revision, map[string]agentprotocol.Assignment{}
		var became []string
		for _, a := range p.Assignments {
			h.assigned[a.Workspace] = a
			if f := h.folders[a.Workspace]; f != nil && f.copy != nil {
				f.copy, f.id = nil, a.WorkspaceID
				became = append(became, a.Workspace)
			}
		}
		h.w.mu.Unlock()
		for _, name := range became {
			h.reports(name)
		}
		return agentprotocol.AssignResult{Revision: p.Revision}, nil
	case agentprotocol.Credentials:
		return agentprotocol.CredentialsResult{GitHubApps: []agentprotocol.GitHubAppChoice{}, SSHKeys: []agentprotocol.SSHKeyChoice{}}, nil
	case agentprotocol.PlanMove:
		return h.plans(p)
	case agentprotocol.JobEvents:
		h.w.mu.Lock()
		j := h.job(p.JobID)
		var events []agentprotocol.Event
		if j != nil {
			events = slices.Clone(j.events)
		}
		h.w.mu.Unlock()
		for _, e := range events {
			if e.ID > p.After {
				_ = s.Send(ctx, agentprotocol.JobEvent{JobID: p.JobID, Workspace: j.command.Assignment.Workspace, Operation: j.command.Operation, Event: e})
			}
		}
		return agentprotocol.JobEventsResult{LastEventID: int64(len(events))}, nil
	case agentprotocol.StartJob:
		return h.takes(p)
	case agentprotocol.CancelJob:
		h.w.mu.Lock()
		defer h.w.mu.Unlock()
		if j := h.job(p.JobID); j != nil && !j.ended && slices.Contains([]string{"move-build", "move-copy", "move-start"}, j.command.Operation) && !h.w.deaf[j.command.Operation+" "+h.name] {
			j.cancel()
			return agentprotocol.CancelJobResult{}, nil
		}
		return nil, &agentprotocol.Error{Kind: "job-not-waiting", Message: "it cannot be cancelled"}
	}
	return nil, fmt.Errorf("%s is not answered in this test", params.Method())
}

func (h *simulated) plans(p agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error) {
	h.w.mu.Lock()
	h.planned = append(h.planned, p)
	plan, f := h.plan, h.folders[p.Assignment.Workspace]
	h.w.mu.Unlock()
	if plan != nil {
		return plan(p)
	}
	out := agentprotocol.PlanMoveResult{Refusals: []agentprotocol.Error{}, HasCopy: p.Side == agentprotocol.SideDestination && f != nil}
	if p.Side == agentprotocol.SideSource {
		out.Needs = &agentprotocol.Needs{Bytes: 1000, Files: 10, Running: f.running, ContainerNames: []string{}, Volumes: []agentprotocol.Volume{{Name: "cache", Bytes: 20}, {Name: "data", Bytes: 300}},
			ExternalVolumes: []string{"shared"}, BindSources: []string{"/srv/keys"}, Networks: []string{}}
	}
	return out, nil
}

// job is one that the process knows. The world's lock is held.
func (h *simulated) job(id string) *simulatedJob {
	for _, j := range h.known {
		if j.command.JobID == id {
			return j
		}
	}
	return nil
}

func (h *simulated) takes(command agentprotocol.StartJob) (agentprotocol.Result, error) {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	if h.job(command.JobID) != nil {
		return agentprotocol.StartJobResult{JobID: command.JobID}, nil
	}
	name := command.Operation + " " + h.name
	for _, j := range h.known {
		if !j.ended && j.command.Assignment.Workspace == command.Assignment.Workspace {
			return nil, &agentprotocol.Error{Kind: "workspace-busy", Message: "another job runs", ActiveJobID: j.command.JobID}
		}
	}
	if refusals := h.w.refusals[name]; len(refusals) > 0 {
		h.w.refusals[name] = refusals[1:]
		return nil, refusals[0]
	}
	if h.off {
		return nil, errors.New("the agent stops")
	}
	if command.MoveID == "" {
		h.w.others = append(h.w.others, name)
	} else {
		h.w.commands, h.w.started = append(h.w.commands, name), append(h.w.started, command)
	}
	ctx, cancel := context.WithCancel(h.ctx)
	j := &simulatedJob{command: command, cancel: cancel}
	h.known = append(h.known, j)
	process := h.ctx
	h.working.Go(func() {
		defer cancel()
		h.emits(j, jobs.EventState, jobs.StateData{State: jobs.Running})
		h.emits(j, jobs.EventLog, map[string]string{"text": name})
		err := h.does(ctx, j, name)
		if process.Err() != nil {
			return // It is killed, and says nothing more.
		}
		result := jobs.ResultData{State: jobs.Succeeded}
		if ctx.Err() != nil {
			result.State = jobs.Ended
		} else if err != nil {
			result.State = jobs.Failed
			result.Error = &jobs.Error{Kind: "operation-failed", Message: err.Error()}
			var failure *jobs.Failure
			if errors.As(err, &failure) {
				result.Error.Kind = failure.Kind
			}
		}
		h.reports(command.Assignment.Workspace)
		h.emits(j, jobs.EventResult, result)
	})
	return agentprotocol.StartJobResult{JobID: command.JobID}, nil
}

func (h *simulated) emits(j *simulatedJob, kind string, data any) {
	raw, _ := json.Marshal(data)
	h.w.mu.Lock()
	e := agentprotocol.Event{ID: int64(len(j.events)) + 1, At: time.Now(), Type: kind, Data: raw}
	j.events = append(j.events, e)
	if kind == jobs.EventResult {
		j.ended = true
	}
	s := h.session
	h.w.mu.Unlock()
	if s != nil {
		_ = s.Send(h.ctx, agentprotocol.JobEvent{JobID: j.command.JobID, Workspace: j.command.Assignment.Workspace, Operation: j.command.Operation, Event: e})
	}
}

// waits waits for the gate of a step, and says what it fails with.
func (h *simulated) waits(ctx context.Context, name string) error {
	h.w.mu.Lock()
	gate := h.w.gates[name]
	h.w.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	if faults := h.w.faults[name]; len(faults) > 0 {
		h.w.faults[name] = faults[1:]
		return faults[0]
	}
	return ctx.Err()
}

// does does a step on the model.
func (h *simulated) does(ctx context.Context, j *simulatedJob, name string) error {
	of, id := j.command.Assignment.Workspace, j.command.MoveID
	change := func(change func(f *folder)) {
		h.w.mu.Lock()
		defer h.w.mu.Unlock()
		f := h.folders[of]
		if f == nil {
			f = &folder{}
		}
		change(f)
		if f.id != "" || f.copy != nil {
			h.folders[of] = f
		}
		h.w.once(of)
	}
	side, bytes := "", int64(0)
	switch p := j.command.Parameters.(type) {
	case agentprotocol.MoveParameters:
		side, bytes = p.Side, p.Bytes
	case agentprotocol.MoveCopyParameters:
		side, bytes = p.Side, p.Bytes
	}
	switch j.command.Operation {
	case "move-stop":
		change(func(f *folder) {
			if f.held == "" {
				f.held, f.ran = id, f.running
			}
		})
		if err := h.waits(ctx, name); err != nil {
			return err
		}
		change(func(f *folder) { f.running = false })
	case "move-copy":
		return h.copies(ctx, j, name, side, bytes, change)
	case "move-start":
		change(func(f *folder) {
			if f.copy == nil || f.bytes == 0 {
				h.w.Errorf("host %s starts what was not copied", h.name)
			}
			f.running = true
		})
		if err := h.waits(ctx, name); err != nil {
			return err
		}
		change(func(f *folder) { f.running = !j.command.Parameters.(agentprotocol.MoveParameters).Stopped })
	case "move-release":
		if err := h.waits(ctx, name); err != nil {
			return err
		}
		h.w.mu.Lock()
		_, assigned := h.assigned[of]
		h.w.mu.Unlock()
		if assigned != (side == agentprotocol.SideDestination) {
			h.w.Errorf("host %s is to release the %s, and it is assigned is %t", h.name, side, assigned)
		}
		if side == agentprotocol.SideSource {
			change(func(f *folder) {
				f.held, f.id, f.copy = "", "", &agentprotocol.Copy{State: agentprotocol.CopyOld, Bytes: bytes, Volumes: j.command.Parameters.(agentprotocol.MoveParameters).Volumes, At: time.Now()}
			})
		}
	case "move-undo":
		if side == agentprotocol.SideDestination {
			if err := h.waits(ctx, name); err != nil {
				return err
			}
			change(func(f *folder) { f.running = false })
			return nil
		}
		change(func(f *folder) { f.running = f.running || f.held == id && f.ran })
		if err := h.waits(ctx, name); err != nil {
			return err
		}
		change(func(f *folder) { f.held = "" })
	default:
		return h.waits(ctx, name)
	}
	return nil
}

// copies has a side of a copy move the bytes through the controller.
func (h *simulated) copies(ctx context.Context, j *simulatedJob, name, side string, bytes int64, change func(func(*folder))) error {
	p := j.command.Parameters.(agentprotocol.MoveCopyParameters)
	h.w.mu.Lock()
	s, connected := h.session, h.connected
	size := 0
	if f := h.folders[j.command.Assignment.Workspace]; f != nil {
		size = f.bytes
	}
	h.w.mu.Unlock()
	if side == agentprotocol.SideDestination {
		change(func(f *folder) {
			if f.copy == nil {
				f.copy = &agentprotocol.Copy{State: agentprotocol.CopyIncomplete, Bytes: bytes, Volumes: p.Volumes, At: time.Now()}
			}
		})
	}
	// What a side says of a stream that has ended is that it has.
	cut := func(err error) error {
		if err == nil {
			return nil
		}
		return &jobs.Failure{Kind: agentprotocol.KindCopyEnded, Err: err}
	}
	stream, err := s.OpenCopy(ctx, p.CopyID)
	if err != nil {
		return cut(err)
	}
	defer func() { _ = stream.Close() }()
	defer context.AfterFunc(ctx, func() { _ = stream.Close() })()
	defer context.AfterFunc(connected, func() { _ = stream.Close() })()
	if side == agentprotocol.SideSource {
		if err := h.waits(ctx, name); err != nil {
			return err
		}
		if _, err := stream.Write(make([]byte, size)); err != nil {
			return cut(err)
		}
		if err := stream.CloseWrite(); err != nil {
			return cut(err)
		}
		_, err := io.Copy(io.Discard, stream)
		return cut(err)
	}
	h.emits(j, agentprotocol.EventProgress, agentprotocol.Progress{Bytes: 5, Percent: 50})
	if err := h.waits(ctx, name); err != nil {
		return err
	}
	n, err := io.Copy(io.Discard, stream)
	if err != nil {
		return cut(err)
	}
	if n == 0 {
		return cut(errors.New("the other side ended before it sent anything"))
	}
	change(func(f *folder) { f.bytes = int(n) })
	return nil
}

// once checks that a workspace runs on one host at most. The world's lock is held.
func (w *world) once(name string) {
	var on []string
	for _, h := range w.hosts {
		if f := h.folders[name]; f != nil && f.running {
			on = append(on, h.name)
		}
	}
	if len(on) > 1 && !w.confirmed[name] {
		w.Errorf("%s runs on %q, after %q", name, on, w.commands)
	}
}

// holds has a step wait until the test lets it go on.
func (w *world) holds(step string) (lets func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	gate := make(chan struct{})
	w.gates[step] = gate
	return sync.OnceFunc(func() {
		w.mu.Lock()
		delete(w.gates, step)
		w.mu.Unlock()
		close(gate)
		synctest.Wait()
	})
}

func (w *world) fails(step string, with ...error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.faults[step] = append(w.faults[step], with...)
}

// move asks for the move of a workspace, and fails the test when it is refused.
func (w *world) move(name, to string, volumes ...string) *controller.Job {
	w.Helper()
	job, err := w.rig.hosts.Move(w.Context(), name, to, volumes)
	if err != nil {
		w.Fatal(err)
	}
	synctest.Wait()
	return job
}

// again is a job at the controller that runs now.
func (w *world) again(id string) *controller.Job {
	w.Helper()
	job, ok := w.rig.hosts.Get(id)
	if !ok {
		w.Fatalf("the move %s is not there", id)
	}
	return job
}

// ends waits until a move has ended, and what it left is done.
func (w *world) ends(job *controller.Job) jobs.Snapshot {
	w.Helper()
	select {
	case <-job.Done():
	case <-time.After(time.Hour):
		w.Fatalf("the move has not ended: %+v, after %q\n%s", job.Snapshot(), w.asked(), console(job))
	}
	synctest.Wait()
	return job.Snapshot()
}

// restartController ends the controller's process and starts another, which the hosts reach.
func (w *world) restartController() {
	w.stopController()
	synctest.Wait()
	w.startController()
	w.mu.Lock()
	hosts := w.hosts
	w.mu.Unlock()
	for _, h := range hosts {
		h.network.Reach(w.rig.hosts)
	}
}

// back waits until the hosts are connected, as they are a while after anything was lost.
func (w *world) back(hosts ...string) {
	w.Helper()
	for _, name := range hosts {
		w.host(name).network.Restore()
		ctx, cancel := context.WithTimeout(w.Context(), 5*time.Minute)
		if err := w.rig.hosts.AwaitHost(ctx, name); err != nil {
			w.Fatal(name, err)
		}
		cancel()
	}
	synctest.Wait()
}

// asked are the commands of the steps so far.
func (w *world) asked() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.commands)
}

// runs checks where a workspace is by the data and the model, that it runs there alone, and that
// no host holds it.
func (w *world) runs(name, host string) {
	w.Helper()
	synctest.Wait()
	on, err := w.data.Host(w.Context(), name)
	if err != nil || on != host {
		w.Errorf("%s is on %q, %v, not on %s", name, on, err, host)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, h := range w.hosts {
		f := h.folders[name]
		if h.name == host && (f == nil || !f.running || f.copy != nil) || h.name != host && f != nil && (f.running || f.copy == nil) || f != nil && f.held != "" {
			w.Errorf("host %s has %+v of %s, which is on %s", h.name, f, name, host)
		}
	}
}

// phases are those that a job was in, with the result.
func phases(job *controller.Job) (out []string) {
	events, _, _ := job.EventsAfter(0)
	for _, e := range events {
		var data struct{ State, Phase string }
		_ = json.Unmarshal(e.Data, &data)
		switch {
		case e.Type == jobs.EventState && (len(out) == 0 || out[len(out)-1] != data.Phase):
			out = append(out, data.Phase)
		case e.Type == jobs.EventResult:
			out = append(out, data.State)
		}
	}
	return out
}

// console is what a job's console shows.
func console(job *controller.Job) string {
	var out strings.Builder
	events, _, _ := job.EventsAfter(0)
	for _, e := range events {
		var data struct{ Text string }
		_ = json.Unmarshal(e.Data, &data)
		if e.Type == jobs.EventLog {
			fmt.Fprintln(&out, data.Text)
		} else {
			fmt.Fprintf(&out, "[%s] %s\n", e.Type, e.Data)
		}
	}
	return out.String()
}
