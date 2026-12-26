// ---
// relationships:
//   implements: [controller-and-agents, workspace-api]
// ---

package controller

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// KindAgentRestarted is the error kind of a job whose agent's process ended.
const KindAgentRestarted = "agent-restarted"

// Job is the controller's copy of a job of an agent; the package documentation
// says what it goes through.
type Job struct {
	id, workspace, operation string
	host                     string
	// process is that of the agent that runs the job.
	process string
	// watch says how long the job may run before it is alerted, 0 for ever.
	watch time.Duration
	// alert sends an alert once. It is called with mu held.
	alert func(event string, snap jobs.Snapshot)

	// shown is closed with the first event, done with the last, and refused
	// when the agent refused the job, for the reason refusal.
	shown, done, refused chan struct{}
	refusal              error

	mu      sync.Mutex
	events  []jobs.Event
	changed chan struct{}
	ended   bool
	// what the events say. created is when the command was made until the first
	// event says when the job started.
	created  time.Time
	state    jobs.StateData
	finished *time.Time
	failure  *jobs.Error
	// unreleased is why the workspace of a create that ended keeps its name.
	unreleased error
	// cancelling says that a request to cancel the job is under way.
	cancelling bool

	// total is the running time up to since, and since the start of the running
	// stretch, zero while the job waits.
	total time.Duration
	since time.Time
	// awaited is the last event the agent had when its session began, over that
	// it was the job's last, and connected that the session is there.
	awaited   int64
	over      bool
	connected bool
	warned    bool
	timer     *time.Timer
}

// ID returns the job's identifier.
func (j *Job) ID() string { return j.id }

// Operation returns the job's operation.
func (j *Job) Operation() string { return j.operation }

// Done is closed when the job has ended and its workspace can take another.
func (j *Job) Done() <-chan struct{} { return j.done }

// Snapshot returns the job's current public view.
func (j *Job) Snapshot() jobs.Snapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.snapshotLocked()
}

func (j *Job) snapshotLocked() jobs.Snapshot {
	return jobs.Snapshot{
		JobID: j.id, Workspace: j.workspace, Operation: j.operation,
		State: j.state.State, Phase: j.state.Phase, Deadline: j.state.Deadline, Limit: j.state.Limit,
		CreatedAt: j.created, FinishedAt: j.finished, LastEventID: int64(len(j.events)), Error: j.failure,
	}
}

// EventsAfter returns the events whose ID is greater than after, whether the job
// has ended (so no event follows the returned ones), and a channel closed when
// the next event is appended.
func (j *Job) EventsAfter(after int64) ([]jobs.Event, bool, <-chan struct{}) {
	j.mu.Lock()
	defer j.mu.Unlock()
	after = min(max(after, 0), int64(len(j.events)))
	return append([]jobs.Event(nil), j.events[after:]...), j.ended, j.changed
}

// last is the number of the last event the copy has.
func (j *Job) last() int64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return int64(len(j.events))
}

// view says whether the job is shown and whether it has ended.
func (j *Job) view() (shown, ended bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.events) > 0, j.ended
}

// next says that the copy takes the event with this number.
func (j *Job) next(id int64) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.nextLocked(id)
}

func (j *Job) nextLocked(id int64) bool { return !j.ended && id == int64(len(j.events))+1 }

// add appends the event if it is the next, and says whether it was.
func (j *Job) add(event jobs.Event) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.nextLocked(event.ID) {
		return false
	}
	if len(j.events) == 0 {
		j.created = event.At
	}
	// What ran up to the event did so in the state before it.
	j.runLocked(event.At)
	j.appendLocked(event)
	j.watchLocked()
	return true
}

func (j *Job) appendLocked(event jobs.Event) {
	j.events = append(j.events, event)
	switch event.Type {
	case jobs.EventState:
		var data jobs.StateData
		_ = json.Unmarshal(event.Data, &data)
		j.state = data
		j.since = time.Time{}
		if data.State == jobs.Running {
			j.since = event.At
		}
	case jobs.EventResult:
		var data jobs.ResultData
		_ = json.Unmarshal(event.Data, &data)
		j.state = jobs.StateData{State: data.State, Phase: j.state.Phase}
		at := event.At
		j.failure, j.finished, j.ended, j.since = data.Error, &at, true, time.Time{}
	}
	if len(j.events) == 1 {
		close(j.shown)
	}
	close(j.changed)
	j.changed = make(chan struct{})
	if j.ended {
		close(j.done)
		if j.state.State == jobs.Failed {
			j.alert(alerts.EventJobFailed, j.snapshotLocked())
		}
	}
}

// lose ends a job whose agent's process is gone, and says whether it had not
// ended before. Of a job that the agent said had ended, and that no event told
// of, there is nothing to show: unknown.
func (j *Job) lose(now time.Time) (ended, unknown bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch {
	case j.ended:
		return false, false
	case j.over && len(j.events) == 0:
		return false, true
	case j.created.IsZero():
		j.created = now
	}
	data, _ := json.Marshal(jobs.ResultData{State: jobs.Failed, Error: &jobs.Error{
		Kind:    KindAgentRestarted,
		Message: "the agent of the workspace's host restarted, so what the job had done by then is not known; look at the workspace before you run it again",
	}})
	j.appendLocked(jobs.Event{ID: int64(len(j.events)) + 1, At: now, Type: jobs.EventResult, Data: data})
	j.watchLocked()
	return true, false
}

// await says that a session with the job's agent begins, which has its events up
// to last, and says whether the job had ended by then.
func (j *Job) await(last int64, over bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.awaited, j.over, j.connected = last, over, true
	j.watchLocked()
}

// leave says that the session ended.
func (j *Job) leave() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.connected = false
	j.watchLocked()
}

// runLocked counts the running time up to at, and warns of a job that has run
// for too long by then.
func (j *Job) runLocked(at time.Time) {
	if j.since.IsZero() {
		return
	}
	if d := at.Sub(j.since); d > 0 {
		j.total, j.since = j.total+d, at
	}
	if j.watch > 0 && !j.warned && j.total >= j.watch {
		j.warned = true
		j.alert(alerts.EventJobLongRunning, j.snapshotLocked())
	}
}

// watchLocked arms the timer that finds a job running for too long, or stops it
// while nothing says that the job runs.
func (j *Job) watchLocked() {
	if j.timer != nil {
		j.timer.Stop()
		j.timer = nil
	}
	if j.watch <= 0 || j.warned || !j.currentLocked() {
		return
	}
	left := j.watch - j.total - time.Since(j.since)
	j.timer = time.AfterFunc(max(left, 0), j.tick)
}

// currentLocked says that the job runs as far as its agent can tell now.
func (j *Job) currentLocked() bool {
	return j.connected && int64(len(j.events)) >= j.awaited && !j.since.IsZero()
}

func (j *Job) tick() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.currentLocked() {
		j.runLocked(time.Now())
		j.watchLocked()
	}
}

// newJob returns the copy of a job that no event has told of.
func (c *Controller) newJob(id, workspace, operation, host, process string) *Job {
	j := &Job{
		id: id, workspace: workspace, operation: operation, host: host, process: process,
		shown: make(chan struct{}), done: make(chan struct{}), refused: make(chan struct{}), changed: make(chan struct{}),
		state: jobs.StateData{State: jobs.Running}, connected: true,
	}
	if c.opts.Alerts != nil {
		j.watch = c.opts.LongRunning
	}
	j.alert = func(event string, snap jobs.Snapshot) { c.alert(host, event, snap) }
	return j
}

// alert sends an alert the first time it is called for a job. The controller's
// context is that of the transaction: a job outlives the session that told of it.
func (c *Controller) alert(host, event string, snap jobs.Snapshot) {
	// Recorded also when nobody hears of it, so that a webhook that is configured
	// later does not hear of every job that failed before.
	first, err := c.opts.Data.RecordAlert(c.ctx, host, snap.JobID, event)
	if c.ctx.Err() != nil || c.opts.Alerts == nil {
		return
	}
	if err != nil {
		// Someone hears of it twice rather than not at all.
		c.opts.Logf("menagerie: recording the %s alert of job %s: %v", event, snap.JobID, err)
	} else if !first {
		return
	}
	switch event {
	case alerts.EventJobFailed:
		c.opts.Alerts.JobFailed(snap)
	case alerts.EventJobLongRunning:
		c.opts.Alerts.JobLongRunning(snap)
	}
}

// known is the copy of a job that the agent of s tells of, which it makes when
// there is none. An agent speaks for its own host alone: not of a job of another
// or on another's workspace, nor of one of an earlier process.
func (c *Controller) known(s *agentsession.Session, id, workspace, operation string) *Job {
	c.mu.Lock()
	defer c.mu.Unlock()
	job := c.jobs[id]
	if job == nil {
		if c.opts.HostOf(workspace) != s.Host() {
			return nil
		}
		job = c.newJob(id, workspace, operation, s.Host(), s.Hello().ProcessID)
		c.jobs[id] = job
	}
	if job.host != s.Host() || job.process != s.Hello().ProcessID {
		return nil
	}
	return job
}
