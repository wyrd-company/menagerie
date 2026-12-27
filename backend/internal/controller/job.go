// ---
// relationships:
//   implements: [controller-and-agents, workspace-api]
// ---

package controller

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// Job is the controller's copy of a job of an agent. The package documentation
// says what it goes through, and Controller.happen is where it does.
type Job struct {
	id, workspace string
	host          string
	// process is that of the agent that runs the job.
	process string

	// decided is closed when the job leaves asked, told or told-ended, and done
	// when it has ended.
	decided, done chan struct{}

	// turn is held while something happens to the job.
	turn sync.Mutex

	mu      sync.Mutex
	state   state
	events  []jobs.Event
	changed chan struct{}
	// operation is "" until an event says it, of a job that a refusal named.
	operation string
	// refusal is why a command was refused.
	refusal error
	// unreleased is why the name of a create that ended is still reserved.
	unreleased error
	// cancelling says that someone's request to cancel the job is under way.
	cancelling bool

	// what the events say. created is when the command was made until the first
	// event says when the job started.
	created  time.Time
	view     jobs.StateData
	finished *time.Time
	failure  *jobs.Error

	// ran is the running time of the intervals that are over, by the agent's
	// clock. since is when the open one began by the agent's clock, and open by
	// the controller's. Both are zero while the job does not run.
	ran         time.Duration
	since, open time.Time
	// limit is how long the job may run before someone is warned, 0 for ever.
	limit  time.Duration
	warned bool
	timer  *time.Timer
}

// newJob returns a job of an agent's process in the state in, which no event has
// told of.
func (c *Controller) newJob(in state, id, workspace, operation, host, process string) *Job {
	return &Job{
		limit: c.opts.LongRunning,
		id:    id, workspace: workspace, operation: operation, host: host, process: process, state: in,
		decided: make(chan struct{}), done: make(chan struct{}), changed: make(chan struct{}),
		view: jobs.StateData{State: jobs.Running},
	}
}

// ID returns the job's identifier.
func (j *Job) ID() string { return j.id }

// Operation returns the job's operation.
func (j *Job) Operation() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.operation
}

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
		State: j.view.State, Phase: j.view.Phase, Deadline: j.view.Deadline, Limit: j.view.Limit,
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
	return append([]jobs.Event(nil), j.events[after:]...), j.state == ended, j.changed
}

// at returns the job's state and the number of its next event.
func (j *Job) at() (state, int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.state, int64(len(j.events)) + 1
}

// become makes the job what Controller.happen decided, with the event when there
// is one, and returns the alerts that are due in their order. opened is when the
// interval that the event opens began, by the controller's clock.
func (j *Job) become(to state, event jobs.Event, opened time.Time, refusal, unreleased error) (alerts []due) {
	j.mu.Lock()
	defer j.mu.Unlock()
	from := j.state
	j.state = to
	if event.ID != 0 {
		alerts = j.appendLocked(event, opened)
	}
	// Both are read without the lock once decided or done is closed, so nothing
	// writes them after that.
	if refusal != nil {
		j.refusal = refusal
	}
	if to == ended {
		j.unreleased = unreleased
	}
	if to.known() && !from.known() || to == gone && from != gone {
		close(j.decided)
	}
	if to == ended {
		close(j.done)
	}
	return alerts
}

// stand forgets the open interval, which nothing will end.
func (j *Job) stand() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.since, j.open = time.Time{}, time.Time{}
}

func (j *Job) appendLocked(event jobs.Event, opened time.Time) (raised []due) {
	if len(j.events) == 0 && (event.Type != jobs.EventResult || j.created.IsZero()) {
		j.created = event.At
	}
	j.events = append(j.events, event)
	if event.Type == jobs.EventState || event.Type == jobs.EventResult {
		// What ran up to the event did so in the state before it.
		if !j.since.IsZero() {
			j.ran += max(event.At.Sub(j.since), 0)
			raised = append(raised, j.warnLocked(j.ran)...)
		}
		j.since, j.open = time.Time{}, time.Time{}
	}
	switch event.Type {
	case jobs.EventState:
		var data jobs.StateData
		_ = json.Unmarshal(event.Data, &data)
		j.view = data
		if data.State == jobs.Running {
			j.since, j.open = event.At, opened
		}
	case jobs.EventResult:
		var data jobs.ResultData
		_ = json.Unmarshal(event.Data, &data)
		j.view = jobs.StateData{State: data.State, Phase: j.view.Phase}
		at := event.At
		j.failure, j.finished = data.Error, &at
		if data.State == jobs.Failed {
			raised = append(raised, due{alerts.EventJobFailed, j.snapshotLocked()})
		}
	}
	close(j.changed)
	j.changed = make(chan struct{})
	return raised
}
