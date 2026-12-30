// ---
// relationships:
//   implements: menagerie
//   references: [workspace-api, job-without-timeout-blocks-workspace]
// ---

// Package jobs runs workspace operations as in-memory jobs. A workspace has
// at most one job at a time. Jobs, their events and their logs live only in
// this process: a restart drops them. Optional time limits count a job's
// running time: a job past a limit is cancelled and fails as timed-out.
// Time spent waiting for answers is never counted.
//
// A job works in its Place, the workspace folder of the workspace root that it began in. Each
// step begins with Run.Phase, and goes on after a wait with Run.Here. Both fail once the path
// leads to another folder, and the step must stop then.
package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// State is the lifecycle state of a job.
type State string

// Job states. Terminal states release the workspace.
const (
	Running           State = "running"
	WaitingForAnswers State = "waiting-for-answers"
	Succeeded         State = "succeeded"
	Failed            State = "failed"
	Ended             State = "ended"
)

// Terminal reports whether s ends a job.
func (s State) Terminal() bool {
	return s == Succeeded || s == Failed || s == Ended
}

// Event types written to a job's event stream.
const (
	EventState  = "state"
	EventLog    = "log"
	EventResult = "result"
)

// Event is one entry in a job's event stream. IDs start at 1 and increase
// by one per event within a job. The first event is the job's first state and
// the last its result, so their times are when the job started and ended.
type Event struct {
	ID   int64
	At   time.Time
	Type string
	Data json.RawMessage
}

// Error describes why a job failed.
type Error struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// Failure is an error that names its kind. A runner returns it to choose
// the kind reported for a failed job; other errors use "operation-failed".
type Failure struct {
	Kind string
	Err  error
}

func (f *Failure) Error() string { return f.Err.Error() }
func (f *Failure) Unwrap() error { return f.Err }

// ErrEnded is returned by a runner to end its job in the terminal state
// ended, as an interview's flow stop or abort does. It is not a failure.
var ErrEnded = errors.New("job ended")

// Snapshot is the public view of a job.
type Snapshot struct {
	JobID string `json:"jobId"`
	// Host is the one that runs the job, which the controller knows. It is "" on the host.
	Host        string     `json:"host"`
	Workspace   string     `json:"workspace"`
	Operation   string     `json:"operation"`
	State       State      `json:"state"`
	Phase       string     `json:"phase"`
	CreatedAt   time.Time  `json:"createdAt"`
	FinishedAt  *time.Time `json:"finishedAt"`
	LastEventID int64      `json:"lastEventId"`
	Error       *Error     `json:"error"`
	// Deadline is when the first applying limit ends; nil when no limit
	// applies, while the job waits for answers, and once it has ended.
	Deadline *time.Time `json:"deadline"`
	// Limit is the limit that ends first; nil when none applies and once
	// the job has ended.
	Limit *Limit `json:"limit"`
	// Move is what a move does, which is a job of the controller. It is nil for every other job.
	Move *Move `json:"move"`
}

// Move is a move of a workspace from one host to another.
type Move struct {
	From string `json:"from"`
	To   string `json:"to"`
	// WaitingFor is the side whose host the move waits for, nil while it waits for none.
	WaitingFor *string `json:"waitingFor"`
}

// Runner performs a job's work. It runs on a goroutine owned by the
// Manager with the Manager's context, not a request's. Returning nil ends
// the job as succeeded, ErrEnded as ended, and any other error as failed.
type Runner func(ctx context.Context, run *Run) error

// BusyError reports that a workspace already has an unfinished job.
type BusyError struct {
	Workspace   string
	ActiveJobID string
}

func (e *BusyError) Error() string {
	return fmt.Sprintf("workspace %s already has job %s", e.Workspace, e.ActiveJobID)
}

// Manager owns all jobs of the process.
type Manager struct {
	ctx       context.Context
	now       func() time.Time
	afterFunc func(time.Duration, func()) Timer
	opts      Options

	mu     sync.Mutex
	active map[string]*Job
	// ended counts the jobs of each workspace that have given back its slot.
	ended map[string]int
	byID  map[string]*Job
	all   []*Job
	// watch is told of each job once it is listed, and ending of its workspace when what
	// it did is done.
	watch  func(*Job)
	ending func(workspace string)
	wg     sync.WaitGroup
}

// NewManager returns a Manager whose jobs run with a context derived from
// ctx. Cancelling ctx stops every job (process shutdown); a job past one of
// opts.Limits is cancelled alone.
func NewManager(ctx context.Context, opts Options) *Manager {
	m := &Manager{ctx: ctx, now: opts.Now, afterFunc: opts.AfterFunc, opts: opts, active: map[string]*Job{}, ended: map[string]int{}, byID: map[string]*Job{}}
	if m.now == nil {
		m.now = time.Now
	}
	if m.afterFunc == nil {
		m.afterFunc = func(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }
	}
	return m
}

// Watch has started called with each job that starts from here on, after All
// has it, and ending with the workspace of each whose runner has returned. How the
// job ends is decided by then. It keeps the workspace's slot until ending returns.
// It replaces an earlier call's.
func (m *Manager) Watch(started func(*Job), ending func(workspace string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.watch, m.ending = started, ending
}

// Start acquires the workspace's job slot and runs runner as a job with a new
// ID. It returns a *BusyError, without running anything, when the workspace has
// an unfinished job.
func (m *Manager) Start(workspace, operation string, runner Runner) (*Job, error) {
	return m.StartAs(agentprotocol.NewID(), workspace, operation, runner)
}

// StartAs is Start for a job whose ID the caller chose, which no other job has.
func (m *Manager) StartAs(id, workspace, operation string, runner Runner) (*Job, error) {
	return m.start(nil, id, workspace, operation, runner)
}

// ErrMoved means that a job of the workspace has ended since its caller looked.
var ErrMoved = errors.New("another job of the workspace has ended meanwhile")

// Ended counts the jobs of a workspace that have given back its slot. Nothing that
// a job of it changes is changed while the count stays and the slot is free.
func (m *Manager) Ended(workspace string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ended[workspace]
}

// StartAfter is StartAs for a job that rests on what its caller found when Ended
// gave ended. It is ErrMoved, and nothing starts, when that has changed.
func (m *Manager) StartAfter(ended int, id, workspace, operation string, runner Runner) (*Job, error) {
	return m.start(&ended, id, workspace, operation, runner)
}

// start takes the workspace's slot, when it is free and, unless after is nil, no job
// has given it back since after of them had, and runs a job in it.
func (m *Manager) start(after *int, id, workspace, operation string, runner Runner) (*Job, error) {
	m.mu.Lock()
	if current, ok := m.active[workspace]; ok {
		m.mu.Unlock()
		return nil, &BusyError{Workspace: workspace, ActiveJobID: current.id}
	}
	if after != nil && m.ended[workspace] != *after {
		m.mu.Unlock()
		return nil, ErrMoved
	}
	ctx, cancel := context.WithCancelCause(m.ctx)
	job := &Job{
		manager:   m,
		id:        id,
		workspace: workspace,
		operation: operation,
		state:     Running,
		created:   m.now(),
		changed:   make(chan struct{}),
		done:      make(chan struct{}),
		cancel:    cancel,
		jobLimit:  m.opts.Limits.forOperation(operation),
	}
	m.active[workspace] = job
	m.byID[job.id] = job
	m.all = append(m.all, job)
	m.wg.Add(1)
	watch := m.watch
	m.mu.Unlock()

	job.begin()
	if watch != nil {
		watch(job)
	}
	go m.run(ctx, job, runner)
	return job, nil
}

func (m *Manager) run(ctx context.Context, job *Job, runner Runner) {
	defer m.wg.Done()
	defer job.cancel(nil)
	run := &Run{job: job}
	var err error
	func() {
		defer func() {
			if p := recover(); p != nil {
				err = &Failure{Kind: "internal-error", Err: fmt.Errorf("operation panicked: %v", p)}
			}
		}()
		if err = run.enter(ctx); err == nil {
			err = runner(ctx, run)
		}
	}()
	run.flush()
	err = run.leave(err)
	outcome := job.decide(err)
	m.mu.Lock()
	ending := m.ending
	m.mu.Unlock()
	if ending != nil {
		ending(job.workspace)
	}
	job.finish(outcome)
}

func toError(err error) *Error {
	kind := "operation-failed"
	var f *Failure
	if errors.As(err, &f) {
		kind = f.Kind
	}
	return &Error{Kind: kind, Message: err.Error()}
}

// Get returns the job with id.
func (m *Manager) Get(id string) (*Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.byID[id]
	return job, ok
}

// Active returns the workspace's unfinished job.
func (m *Manager) Active(workspace string) (*Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.active[workspace]
	return job, ok
}

// Stop cancels the workspace's unfinished job of this operation, and gives what is closed once it
// has ended, with all that it was doing, and has given back the workspace's slot. It fails with why,
// unless it succeeds nevertheless because it had done its work by then, or had passed a time limit
// before. It is nil without such a job.
func (m *Manager) Stop(workspace, operation string, why Error) (ended <-chan struct{}) {
	job, ok := m.Active(workspace)
	if !ok || job.operation != operation {
		return nil
	}
	job.mu.Lock()
	job.stopped = &why
	job.mu.Unlock()
	job.cancel(errors.New(why.Message))
	return job.done
}

// Cancel cancels the job with this ID, and no other of its workspace, and gives what is closed once it
// has ended and given back the slot. It ends as Ended, unless it succeeds nevertheless because it had
// done its work by then, or had passed a time limit before. One that has ended stays as it is, and
// nil is for a job that is not there.
func (m *Manager) Cancel(id, why string) (ended <-chan struct{}) {
	job, ok := m.Get(id)
	if !ok {
		return nil
	}
	job.mu.Lock()
	job.cancelled = true
	job.mu.Unlock()
	job.cancel(errors.New(why))
	return job.done
}

// All returns every job of this process, in the order they started.
func (m *Manager) All() []*Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*Job(nil), m.all...)
}

// List returns every job of this process, newest first.
func (m *Manager) List() []Snapshot {
	jobs := m.All()
	out := make([]Snapshot, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.Snapshot())
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].CreatedAt.After(out[b].CreatedAt) })
	return out
}

// Wait blocks until every started job has finished.
func (m *Manager) Wait() { m.wg.Wait() }

// Job is one operation on one workspace.
type Job struct {
	manager   *Manager
	id        string
	workspace string
	operation string
	created   time.Time

	mu       sync.Mutex
	state    State
	phase    string
	finished *time.Time
	err      *Error
	apply    json.RawMessage
	events   []Event
	changed  chan struct{}
	done     chan struct{}

	cancel   context.CancelCauseFunc
	jobLimit time.Duration
	clock    clock
	deadline *time.Time
	limit    *Limit
	timedOut *Error
	// stopped is why someone stopped it (Manager.Stop), nil while nobody has.
	stopped *Error
	// cancelled says that someone cancelled it (Manager.Cancel).
	cancelled bool
	// final says that the runner's final step has begun (Run.Final), or the runner has
	// returned: no time limit counts from then on, so the outcome is the step's.
	final bool
}

// ID returns the job's identifier.
func (j *Job) ID() string { return j.id }

// Done is closed after the runner has returned and the workspace slot is released.
func (j *Job) Done() <-chan struct{} { return j.done }

// Snapshot returns the job's current public view.
func (j *Job) Snapshot() Snapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.snapshotLocked()
}

func (j *Job) snapshotLocked() Snapshot {
	return Snapshot{
		JobID:       j.id,
		Workspace:   j.workspace,
		Operation:   j.operation,
		State:       j.state,
		Phase:       j.phase,
		CreatedAt:   j.created,
		FinishedAt:  j.finished,
		LastEventID: int64(len(j.events)),
		Error:       j.err,
		Deadline:    j.deadline,
		Limit:       j.limit,
	}
}

// EventsAfter returns the events whose ID is greater than after, whether
// the job has ended (so no event follows the returned ones), and a channel
// closed when the next event is appended.
func (j *Job) EventsAfter(after int64) ([]Event, bool, <-chan struct{}) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if after < 0 {
		after = 0
	}
	var events []Event
	if after < int64(len(j.events)) {
		events = append(events, j.events[after:]...)
	}
	return events, j.state.Terminal(), j.changed
}

// StateData is the data of a state event.
type StateData struct {
	State    State      `json:"state"`
	Phase    string     `json:"phase"`
	Deadline *time.Time `json:"deadline"`
	Limit    *Limit     `json:"limit"`
}

// ResultData is the data of a result event.
type ResultData struct {
	State State           `json:"state"`
	Error *Error          `json:"error"`
	Apply json.RawMessage `json:"apply,omitempty"`
}

func (j *Job) appendEvent(eventType string, data any) {
	raw, err := json.Marshal(data)
	if err != nil {
		raw, _ = json.Marshal(map[string]string{"marshalError": err.Error()})
	}
	now := j.manager.now()
	j.mu.Lock()
	defer j.mu.Unlock()
	j.appendLocked(now, eventType, raw)
}

// appendLocked appends an event that happened at at, or at the time of the event
// before it when another goroutine appended that with a later one.
func (j *Job) appendLocked(at time.Time, eventType string, raw json.RawMessage) {
	if n := len(j.events); n > 0 && at.Before(j.events[n-1].At) {
		at = j.events[n-1].At
	}
	j.events = append(j.events, Event{ID: int64(len(j.events)) + 1, At: at, Type: eventType, Data: raw})
	close(j.changed)
	j.changed = make(chan struct{})
}

// begin publishes the first state event with the job's first deadline.
func (j *Job) begin() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.clock.resume(j.created)
	j.scheduleLocked(j.created)
	j.appendStateLocked(j.created)
}

// setState records a nonterminal state or phase change. enter restarts the
// phase's running time, as entering a phase does. A limit or threshold
// that the outgoing stretch passed is settled first. It is ignored once
// the job has ended.
func (j *Job) setState(state State, phase string, enter bool) {
	now := j.manager.now()
	j.mu.Lock()
	if j.state.Terminal() {
		j.mu.Unlock()
		return
	}
	j.settleLocked(now)
	j.clock.pause(now)
	if enter {
		j.clock.phase = 0
	}
	if state == Running {
		j.clock.resume(now)
	}
	j.state, j.phase = state, phase
	j.scheduleLocked(now)
	j.appendStateLocked(now)
	j.mu.Unlock()
}

func (j *Job) appendStateLocked(now time.Time) {
	raw, _ := json.Marshal(StateData{State: j.state, Phase: j.phase, Deadline: j.deadline, Limit: j.limit})
	j.appendLocked(now, EventState, raw)
}

// decide chooses how the job ends from its runner's error, under the job lock that
// timers take, after settling what the running time passed, so a limit that passed
// before the end always wins. No limit counts from then on.
func (j *Job) decide(runErr error) ResultData {
	now := j.manager.now()
	j.mu.Lock()
	defer j.mu.Unlock()
	j.settleLocked(now)
	state, jobErr := j.outcomeLocked(runErr)
	j.final = true
	j.stopTimerLocked()
	return ResultData{State: state, Error: jobErr, Apply: j.apply}
}

// finish ends the job with its outcome. The workspace slot is released and the result
// event published under the manager lock, so no observer can see the result
// while the workspace still looks busy.
func (j *Job) finish(outcome ResultData) {
	m := j.manager
	now := m.now()
	m.mu.Lock()
	j.mu.Lock()
	j.deadline, j.limit = nil, nil
	raw, err := marshalCompact(outcome)
	if err != nil || len(raw) > agentprotocol.MaxValue {
		raw, _ = json.Marshal(ResultData{State: outcome.State, Error: outcome.Error})
	}
	if m.active[j.workspace] == j {
		delete(m.active, j.workspace)
		m.ended[j.workspace]++
	}
	j.state, j.err, j.finished = outcome.State, outcome.Error, &now
	j.appendLocked(now, EventResult, raw)
	close(j.done)
	j.mu.Unlock()
	m.mu.Unlock()
}

// marshalCompact encodes v without HTML escaping, so opaque payloads keep
// their text.
func marshalCompact(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
