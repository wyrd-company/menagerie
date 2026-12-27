// ---
// relationships:
//   implements: controller-and-agents
//   references: workspace-api
// ---

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// state is where a job is at the controller, by its name in the table of the
// package documentation. The tests make their cases from that table.
type state string

const (
	gone      state = "gone"
	asked     state = "asked"
	told      state = "told"
	toldEnded state = "told-ended"
	shown     state = "shown"
	cancelled state = "cancelled"
	ended     state = "ended"
)

// known says that the API shows the job.
func (s state) known() bool { return s == shown || s == cancelled || s == ended }

// happening is what moves a job on. What moves none is not one.
type happening string

const (
	isRefused     happening = "refused"
	isNamed       happening = "named as running"
	isNamedEnded  happening = "named as ended"
	restarts      happening = "restarts"
	getsEvent     happening = "its next event"
	getsResult    happening = "its result"
	saysCancelled happening = "cancelled"
)

// after is the table of the package documentation: the state a job is in after
// something happened to it.
func (s state) after(h happening) state {
	switch {
	case s == ended, h == getsResult:
		return ended
	case h == getsEvent && s != cancelled:
		return shown
	case h == saysCancelled && s == shown:
		return cancelled
	case h == isRefused && s == asked:
		return gone
	case h == isNamed && s == gone:
		return told
	case h == isNamedEnded && (s == gone || s == told):
		return toldEnded
	case h == restarts && s == toldEnded:
		return gone
	case h == restarts && s != gone:
		return ended
	}
	return s
}

// releases says whether the name a create reserved is given back as this happens.
func (s state) releases(h happening) bool {
	return h == isRefused || h == getsResult || h == restarts && s == cancelled
}

// KindAgentRestarted is the error kind of a job whose agent's process ended.
const KindAgentRestarted = "agent-restarted"

// lost is the result of a job whose agent restarted. The agent had said how a
// cancelled one ended.
func (s state) lost() jobs.ResultData {
	if s == cancelled {
		return jobs.ResultData{State: jobs.Ended}
	}
	return jobs.ResultData{State: jobs.Failed, Error: &jobs.Error{
		Kind:    KindAgentRestarted,
		Message: "the agent of the workspace's host restarted, so what the job had done by then is not known; look at the workspace before you run it again",
	}}
}

// happen moves a job on: it is the one place where a job's state changes, and
// where what follows from the change is done. event is that of getsEvent and
// getsResult, which happen only when it is the job's next one. refusal is that of
// isRefused.
func (c *Controller) happen(job *Job, h happening, event jobs.Event, refusal error) {
	// One thing at a time happens to a job. Its lock is free meanwhile, so that
	// nobody who looks at the job waits for the database.
	job.turn.Lock()
	defer job.turn.Unlock()
	from, next := job.at()
	if from == ended {
		return
	}
	if (h == getsEvent || h == getsResult) && event.ID != next {
		if from == gone {
			c.forget(job)
		}
		return
	}
	to := from.after(h)
	if to == ended && h == restarts {
		// The agent's clock says nothing of the end, so what ran until then is
		// not known.
		job.stand()
		raw, _ := json.Marshal(from.lost())
		event = jobs.Event{ID: next, At: time.Now(), Type: jobs.EventResult, Data: raw}
	}
	var unreleased error
	if from.releases(h) {
		if unreleased = c.release(job); unreleased != nil {
			c.opts.Logf("menagerie: %v", unreleased)
		}
	}
	raised := job.become(to, event, c.opened(job, event), refusal, unreleased)
	if to == gone {
		c.forget(job)
	}
	for _, alert := range raised {
		c.alert(job, alert)
	}
	c.watch(job)
	if from != to && (to == ended || to == gone && h != isRefused) {
		c.policies.try(job.workspace)
	}
}

// release gives back the name that the job reserved for its create, unless it
// made the folder. The controller's context is that of the transaction, and not
// a session's or a request's: a job outlives them.
func (c *Controller) release(job *Job) error {
	if job.Operation() != agentprotocol.OperationCreate {
		return nil
	}
	if err := c.opts.Data.AbandonCreate(c.ctx, job.workspace, job.id); err != nil {
		return errors.Join(errors.New("the name of workspace "+job.workspace+", whose create ended, could not be released"), err)
	}
	return nil
}

// due is an alert that a change of a job calls for.
type due struct {
	event string
	snap  jobs.Snapshot
}

// alert sends an alert, unless its delivery was attempted before this controller
// started. It is recorded when its delivery has been.
func (c *Controller) alert(job *Job, a due) {
	if c.opts.Alerts == nil {
		return
	}
	sent, err := c.opts.Data.AlertSent(c.ctx, job.host, job.id, a.event)
	switch {
	case sent:
		return
	case err != nil && c.ctx.Err() != nil:
		// The next controller gets the job's events again, and sends it.
		return
	case err != nil:
		c.opts.Logf("menagerie: looking for an earlier %s alert of job %s: %v", a.event, job.id, err)
	}
	attempted := func() {
		// Also while the controller stops.
		if err := c.opts.Data.RecordAlert(context.WithoutCancel(c.ctx), job.host, job.id, a.event); err != nil {
			c.opts.Logf("menagerie: recording the %s alert of job %s: %v", a.event, job.id, err)
		}
	}
	switch a.event {
	case alerts.EventJobFailed:
		c.opts.Alerts.JobFailed(a.snap, attempted)
	case alerts.EventJobLongRunning:
		c.opts.Alerts.JobLongRunning(a.snap, attempted)
	}
}
