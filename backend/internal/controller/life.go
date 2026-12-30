// ---
// relationships:
//   implements: controller-and-agents
//   references: workspace-api
// ---

package controller

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// state is where a job is at the controller, by its name in the table of the
// package documentation. The tests make their cases from that table.
type state string

const (
	gone       state = "gone"
	chosen     state = "chosen"
	sent       state = "sent"
	told       state = "told"
	toldEnded  state = "told-ended"
	shown      state = "shown"
	cancelling state = "cancelling"
	cancelled  state = "cancelled"
	unanswered state = "unanswered"
	ended      state = "ended"
)

// known says that the API shows the job.
func (s state) known() bool {
	return s == shown || s == cancelling || s == cancelled || s.over()
}

// over says that the job has ended, and that its name is given back.
func (s state) over() bool { return s == unanswered || s == ended }

// unsent says that this takes the agent away from a job whose command was never sent:
// no agent has the job, and none gets it.
func (s state) unsent(h happening) bool { return s == chosen && (h == isCut || h == restarts) }

// happening is what can happen to a job, by its name in the table. What says
// nothing of the job by itself, such as the return of its agent, is not one.
type happening string

const (
	isAsked       happening = "is asked for"
	cannotBeSent  happening = "is asked for, host away; cannot be prepared"
	isSent        happening = "is sent"
	isRefused     happening = "refused; cannot be carried"
	isOutdated    happening = "outdated"
	isCut         happening = "cut"
	isNamed       happening = "named as running"
	isNamedEnded  happening = "named as ended"
	restarts      happening = "restarts"
	losesHost     happening = "its host is removed"
	getsEvent     happening = "its next event"
	getsEnd       happening = "its end"
	getsResult    happening = "its success; its failure"
	isToAnswer    happening = "is to be answered"
	isToCancel    happening = "is to be cancelled"
	saysCancelled happening = "cancelled"
	refusesCancel happening = "not cancelled"
	runsLong      happening = "runs too long"
)

// happened is one happening with what belongs to it.
type happened struct {
	h happening
	// event is that of getsEvent, getsEnd and getsResult, which happen only when
	// it is the job's next one.
	event jobs.Event
	// refusal is why, of cannotBeSent, isRefused, isOutdated and refusesCancel.
	refusal error
	// asker gets what isToAnswer and isToCancel come to.
	asker chan<- error
	// operation is the job's, where who tells of it says so.
	operation string
	// session is the one that the refusal of isOutdated came on.
	session *agentsession.Session
}

// after is the table of the package documentation: the state a job is in after
// something happened to it.
func (s state) after(h happening) state {
	if s.unsent(h) {
		return gone
	}
	switch h {
	case isAsked:
		return chosen
	case isSent:
		if s == chosen {
			return sent
		}
	case cannotBeSent, isRefused:
		if !s.known() {
			return gone
		}
	case isOutdated:
		// The agent has decided nothing, and it would have answered otherwise if it
		// had started the job before.
		if s == sent {
			return chosen
		}
	case isNamed:
		if s == gone {
			return told
		}
	case isNamedEnded:
		if s == gone || s == told {
			return toldEnded
		}
	case restarts:
		if s == gone || s == toldEnded {
			return gone
		}
		return ended
	case losesHost:
		if s.over() {
			return ended
		}
		return gone
	case getsEvent:
		if !s.known() {
			return shown
		}
	case getsEnd:
		if s == cancelling {
			return unanswered
		}
		return ended
	case getsResult:
		return ended
	case isToCancel:
		return cancelling
	case saysCancelled:
		if s == cancelling {
			return cancelled
		} else if s == unanswered {
			return ended
		}
	case refusesCancel:
		if s == cancelling {
			return shown
		} else if s == unanswered {
			return ended
		}
	}
	return s
}

// refuses is why a manager cannot have h of a job in s, nil when they can, or when
// h is nothing that a manager asks. away says that the job's host is.
func (s state) refuses(h happening, away bool) error {
	switch {
	case h != isToAnswer && h != isToCancel:
		return nil
	case !s.known():
		return ErrNoJob
	case s != shown && (s != cancelling || h == isToCancel):
		return ErrNotWaiting
	case away:
		return ErrOffline
	}
	return nil
}

// releases says whether the name a create reserved is given back before this
// happens, unless the create made the folder.
func (s state) releases(h happening) bool {
	return h == isRefused && !s.known() || s.unsent(h) || h == getsEnd || h == getsResult || h == restarts && s == cancelled
}

// stays says that the policies that the job was to apply stay queued, because no
// agent decided it. Those of a workspace that is being moved are tried when the move has ended. Nobody can apply those of a workspace that no host has.
func (x happened) stays(from state) bool {
	var refused *agentprotocol.Error
	return x.h == cannotBeSent && !errors.Is(x.refusal, workspace.ErrNotFound) || from.unsent(x.h) ||
		errors.As(x.refusal, &refused) && (refused.Kind == kindWorkspaceBusy || refused.Kind == KindWorkspaceMoving) || lacksRoot(x.refusal)
}

// lacksRoot says that the agent refused a command because its workspace root was away.
func lacksRoot(refusal error) bool {
	var refused *agentprotocol.Error
	return errors.As(refusal, &refused) && refused.Kind == workspace.KindUnusable
}

// lostRoot says that this is the end of a job that failed because the workspace root went.
func (x happened) lostRoot() bool {
	var data jobs.ResultData
	return x.event.Type == jobs.EventResult && json.Unmarshal(x.event.Data, &data) == nil && data.Error != nil && data.Error.Kind == workspace.KindUnusable
}

// outdatedAgain is how often a command is sent again whose assignment was out of date. One
// that is refused still, although it was made after what the agent reported was recorded,
// is one on which the two databases do not agree, and its refusal is shown.
const outdatedAgain = 2

// KindAgentRestarted is the error kind of a job whose agent's process ended.
const KindAgentRestarted = agentprotocol.KindAgentRestarted

const kindWorkspaceBusy = "workspace-busy"

// lost is the result of a job whose agent restarted. The agent had said how a
// cancelled one ended, and what is recorded of a job is done.
func (s state) lost(recorded bool) jobs.ResultData {
	if s == cancelled {
		return jobs.ResultData{State: jobs.Ended}
	}
	if recorded {
		return jobs.ResultData{State: jobs.Succeeded}
	}
	return jobs.ResultData{State: jobs.Failed, Error: &jobs.Error{
		Kind:    KindAgentRestarted,
		Message: "the agent of the workspace's host restarted, so what the job had done by then is not known; look at the workspace before you run it again",
	}}
}

// happen moves a job on. It never waits for the database: what has to be stored
// first holds the job, and what happens to it meanwhile follows in its order. It is
// false for a job that is forgotten by now, and for a command that is not to be sent
// any more.
func (c *Controller) happen(job *Job, x happened) bool {
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.held != nil && x.h == isSent {
		// What holds the job ends it.
		return false
	}
	if job.held != nil {
		job.held = append(job.held, x)
		return true
	}
	return c.take(job, x)
}

// take is the one place where a job's state changes, where it is decided whether a
// manager can have something of it, and where what follows from a change begins.
// The job's lock is held.
func (c *Controller) take(job *Job, x happened) bool {
	if job.forgotten {
		if x.asker != nil {
			x.asker <- ErrNoJob
		}
		return false
	}
	from := job.state
	if x.h == isSent && from.over() {
		return false
	}
	if x.event.ID != 0 && (from.over() || x.event.ID != job.next()) {
		// It comes again, or what is before it does.
		if from == gone {
			c.forget(job)
		}
		return true
	}
	if job.operation == "" {
		job.operation = x.operation
	}
	if job.isStep() {
		// Its move warns of a long time.
		job.limit = 0
	}
	if err := from.refuses(x.h, c.at(job) == nil); err != nil {
		x.asker <- err
		return true
	}
	recorded := c.isRecorded(job)
	if x.h == getsResult && recorded {
		x.event.Data = succeeded(x.event.Data)
	}
	if !job.settled {
		// What its host reported before the end is recorded before it, and so is the end of
		// what it reserved, in the order in which they came.
		var before <-chan struct{}
		switch {
		case from.releases(x.h) && job.operation == agentprotocol.OperationCreate:
			before = c.reports.release(job.host, job.workspace, job.id)
		case x.h == getsEnd || x.h == getsResult:
			before = c.reports.before(job.host)
		}
		if before != nil {
			c.hold(job, x, before)
			return true
		}
	}

	to := from.after(x.h)
	if x.h == restarts && to.over() && !from.over() {
		// The agent's clock says nothing of the end, so what ran until then is
		// not known.
		job.since, job.open = time.Time{}, time.Time{}
		raw, _ := json.Marshal(from.lost(recorded))
		x.event = jobs.Event{ID: job.next(), At: time.Now(), Type: jobs.EventResult, Data: raw}
	}
	job.state = to
	var raised []due
	if x.event.ID != 0 {
		raised = job.append(x.event, c.opened(job, x.event))
	}
	if x.h == runsLong && job.judged(c.at(job)) {
		raised = job.warn(job.ran + time.Since(job.open))
	}
	for _, a := range raised {
		if !job.isStep() {
			c.alert(job.host, job.process, a)
		}
	}

	// Who waits.
	if !from.known() && to == gone {
		job.refusal, job.stays = x.refusal, x.stays(from)
		if from.unsent(x.h) || x.h == losesHost {
			job.refusal = ErrOffline
		}
	}
	if !from.known() && (to.known() || to == gone) {
		close(job.decided)
	}
	if from.known() && to == gone {
		// Whoever watches it hears that nothing follows.
		close(job.changed)
		job.changed = make(chan struct{})
	}
	if (to.over() || from.known() && to == gone) && !from.over() {
		close(job.done)
	}
	if job.canceller != nil && (to == shown || to == ended || to == gone) {
		job.canceller <- job.howCancelled(from, x)
		job.canceller = nil
	}

	// What the controller does now.
	switch x.h {
	case isAsked:
		c.list(job)
		job.created = time.Now()
		s := job.session
		c.spawn(func() { c.sendStart(job, s) })
	case isOutdated:
		if to == chosen {
			// The next one has the present assignment, once what the agent reported
			// before it refused is in the data. Only another job that ends while it is
			// on its way makes that one old too.
			c.opts.Logf("menagerie: the command of job %s is sent again: %v", job.id, x.refusal)
			pause := time.After(time.Duration(job.outdated) * 100 * time.Millisecond)
			job.outdated++
			job.session = x.session
			before := c.reports.before(job.host)
			c.spawn(func() {
				if before != nil {
					select {
					case <-before:
					case <-c.ctx.Done():
						return
					}
				}
				select {
				case <-pause:
					c.sendStart(job, x.session)
				case <-c.ctx.Done():
				}
			})
		}
	case isToAnswer:
		x.asker <- nil
	case isToCancel:
		job.canceller = x.asker
		c.spawn(func() { c.sendCancel(job) })
	}
	if to == gone {
		c.forget(job)
	}
	c.watch(job)
	if to.over() && !from.over() || from == toldEnded && to == gone {
		if !job.isStep() {
			c.policies.try(job.workspace)
		}
		if job.operation == agentprotocol.OperationApplyPolicies && x.lostRoot() {
			// The agent refuses them while the root is away, and says when it is back. When it
			// is already, nobody else tries them.
			c.spawn(func() {
				if c.holds(c.ctx, job.host, job.workspace) {
					c.policies.want(job.workspace, nil)
				}
			})
		}
	}
	return true
}

// howCancelled is what a request to cancel the job came to, once it is known: it
// was cancelled when the agent says so and it ended so.
func (j *Job) howCancelled(from state, x happened) error {
	switch {
	case x.h == refusesCancel:
		return x.refusal
	case x.h == losesHost && !from.over():
		return ErrOffline
	case j.view.State == jobs.Ended && (from == cancelled || x.h == saysCancelled):
		return nil
	}
	return ErrNotWaiting
}

// hold keeps x, and what happens to the job meanwhile, until what comes before it is in the
// data. When the controller stops before that, the next one gets the end again.
func (c *Controller) hold(job *Job, x happened, before <-chan struct{}) {
	job.held = []happened{x}
	c.spawn(func() {
		select {
		case <-before:
		case <-c.ctx.Done():
			return
		}
		job.mu.Lock()
		defer job.mu.Unlock()
		held := job.held
		job.held, job.settled = nil, true
		for _, x := range held {
			c.take(job, x)
		}
	})
}

// isRecorded says that the controller has recorded what the job did last, which decides
// how it ended.
func (c *Controller) isRecorded(job *Job) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recorded[jobOf{job.host, job.id}]
}

// succeeded is a job's result, with success in place of a failure: the agent's process was
// ending when the controller had recorded what the job did.
func succeeded(raw json.RawMessage) json.RawMessage {
	var data jobs.ResultData
	if json.Unmarshal(raw, &data) != nil || data.State != jobs.Failed {
		return raw
	}
	out, _ := json.Marshal(jobs.ResultData{State: jobs.Succeeded, Apply: data.Apply})
	return out
}

// logged returns a Retry's log of what is tried.
func (c *Controller) logged(what string) func(error) {
	return func(err error) { c.opts.Logf("menagerie: %s, which is tried again: %v", what, err) }
}
