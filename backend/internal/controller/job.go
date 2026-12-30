// ---
// relationships:
//   implements: [controller-and-agents, workspace-api]
// ---

package controller

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// Job is the controller's copy of a job of an agent. The package documentation
// says what it goes through, and Controller.take is where it does.
type Job struct {
	id, workspace string
	host          string
	// process is that of the agent that runs the job.
	process string
	// session is the one that the command of a chosen job is sent on, or on none.
	session *agentsession.Session
	// parameters are those of the command, of a job that a manager asked for.
	parameters agentprotocol.Parameters
	// of is the workspace that its command was asked for, "" for whichever has the name.
	of string
	// step is the move that the job is a step of, when this controller asked for it.
	step *stepOf
	// outdated is how often its command had an assignment that was out of date.
	outdated int

	// decided is closed when the job leaves chosen, sent, told or told-ended, or
	// cannot be asked for. refusal is why it is gone then, and stays says that the
	// policies it was to apply stay queued. Both are set before.
	decided chan struct{}
	refusal error
	stays   bool
	// done is closed when the job has ended, or is shown no more.
	done chan struct{}
	// left is closed when the controller has forgotten the job.
	left chan struct{}

	mu    sync.Mutex
	state state
	// forgotten says that the controller has left the job: another with its ID
	// is another one.
	forgotten bool
	// held is what happened to the job since something of it began to wait for the data,
	// nil while nothing does. settled says that its end waits for nothing any more.
	held    []happened
	settled bool
	// canceller gets what the request to cancel the job came to.
	canceller chan<- error
	events    []jobs.Event
	changed   chan struct{}
	// operation is "" until an event says it, of a job that a refusal named.
	operation string
	// move is what a move does, whose job is the controller's own. It is in the list of moves, and
	// not among the jobs of the agents: nothing of the package documentation's table happens to it.
	// Its host is the workspace's, and changes. Nil for a job of an agent.
	move *jobs.Move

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

// newJob returns a job of an agent's process of which nothing is known.
func (c *Controller) newJob(id, workspace, host, process string) *Job {
	return &Job{
		limit: c.opts.LongRunning,
		id:    id, workspace: workspace, host: host, process: process, state: gone,
		decided: make(chan struct{}), done: make(chan struct{}), left: make(chan struct{}), changed: make(chan struct{}),
		view: jobs.StateData{State: jobs.Running},
	}
}

// ID returns the job's identifier.
func (j *Job) ID() string { return j.id }

// Operation returns the job's operation.
func (j *Job) Operation() string { return j.Snapshot().Operation }

// Done is closed when the job has ended and its workspace can take another, and when its host
// was removed before that.
func (j *Job) Done() <-chan struct{} { return j.done }

// Snapshot returns the job's current public view.
func (j *Job) Snapshot() jobs.Snapshot {
	snap, _ := j.look()
	return snap
}

// look returns the job's public view and whether the API shows it, both of one
// moment. It shows a move and none of its steps.
func (j *Job) look() (snap jobs.Snapshot, known bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.snapshot(), j.state.known() && !j.isStep()
}

// isStep says that the job is a step of a move.
func (j *Job) isStep() bool { return agentprotocol.MoveStep(j.operation) }

// snapshot is Snapshot with the lock held, as every method from here on that is
// not exported, but for lacks.
func (j *Job) snapshot() jobs.Snapshot {
	var move *jobs.Move
	if j.move != nil {
		is := *j.move
		move = &is
	}
	return jobs.Snapshot{
		Move:  move,
		JobID: j.id, Host: j.host, Workspace: j.workspace, Operation: j.operation,
		State: j.view.State, Phase: j.view.Phase, Deadline: j.view.Deadline, Limit: j.view.Limit,
		CreatedAt: j.created, FinishedAt: j.finished, LastEventID: int64(len(j.events)), Error: j.failure,
	}
}

// EventsAfter returns the events whose ID is greater than after, whether the job
// has ended or its host was removed (so no event follows the returned ones), and a
// channel closed when the next event is appended.
func (j *Job) EventsAfter(after int64) ([]jobs.Event, bool, <-chan struct{}) {
	j.mu.Lock()
	defer j.mu.Unlock()
	after = min(max(after, 0), int64(len(j.events)))
	return append([]jobs.Event(nil), j.events[after:]...), j.state.over() || j.forgotten, j.changed
}

// lacks says whether the job lacks events up to the one with this number, and
// after which.
func (j *Job) lacks(last int64) (after int64, lacks bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return int64(len(j.events)), j.next() <= last
}

// next is the number of the job's next event.
func (j *Job) next() int64 { return int64(len(j.events)) + 1 }

// append adds the job's next event and returns the alerts that are due, in their
// order. opened is when the interval that the event opens began, by the
// controller's clock.
func (j *Job) append(event jobs.Event, opened time.Time) (raised []due) {
	if len(j.events) == 0 && (event.Type != jobs.EventResult || j.created.IsZero()) {
		j.created = event.At
	}
	j.events = append(j.events, event)
	if event.Type == jobs.EventState || event.Type == jobs.EventResult {
		// What ran up to the event did so in the state before it.
		if !j.since.IsZero() {
			j.ran += max(event.At.Sub(j.since), 0)
			raised = j.warn(j.ran)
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
			raised = append(raised, j.alert(alerts.EventJobFailed))
		}
	}
	close(j.changed)
	j.changed = make(chan struct{})
	return raised
}

// alert is an alert of the job as it is now.
func (j *Job) alert(event string) due { return due{event, j.snapshot()} }
