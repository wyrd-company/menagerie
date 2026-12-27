// ---
// relationships:
//   implements: [controller-and-agents, workspace-api]
//   references: agent-protocol
// ---

package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// ErrNoJob means that no job has that ID.
var ErrNoJob = errors.New("no job with this id")

// ErrNotWaiting means that a job waits for no answer.
var ErrNotWaiting = errors.New("the job is not waiting for answers")

// errRestarted means that the agent's process that had a job is gone.
var errRestarted = errors.New("the agent restarted")

// errNotSent means that a job's command is not to be sent any more.
var errNotSent = errors.New("the job has ended")

// Command is what a manager asks of a workspace.
type Command struct {
	Workspace string
	Operation string
	// Prepare checks the request against the data, records what has to stand
	// before the host is asked, and returns the operation's parameters. What it
	// records belongs to the job. Its error is Start's. It is nil for a command
	// with no parameters that needs none of this.
	Prepare func(tx *store.Tx, job string) (agentprotocol.Parameters, error)
}

// Start has the agent of the workspace's host run a job, and returns it when it
// has started, or has failed because the agent restarted after the command was sent.
// A refusal of the agent is an *agentprotocol.Error. A host that is away, or goes
// before the command was sent, is ErrOffline, and nothing stays recorded then; so is
// one whose answer the controller did not get before it stopped. When ctx ends first,
// the command goes on without its caller.
func (c *Controller) Start(ctx context.Context, command Command) (*Job, error) {
	job := c.ask(ctx, command)
	if err := c.settled(ctx, job); err != nil {
		return nil, err
	}
	if job.refusal != nil {
		return nil, c.openable(ctx, job, job.refusal)
	}
	return job, nil
}

// settled waits until it is decided whether there is a job to show.
func (c *Controller) settled(ctx context.Context, job *Job) error {
	_, err := wait(ctx, c, job.decided)
	return err
}

// wait waits for what comes from done, for the end of ctx or for that of the
// controller, which is ErrOffline. What has come by then counts.
func wait[T any](ctx context.Context, c *Controller, done <-chan T) (T, error) {
	var none T
	var err error
	select {
	case v := <-done:
		return v, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-c.ctx.Done():
		err = ErrOffline
	}
	select {
	case v := <-done:
		return v, nil
	default:
		return none, err
	}
}

// ask makes a job of a command, which is the controller's from then on.
func (c *Controller) ask(ctx context.Context, command Command) *Job {
	host, err := c.opts.WorkspaceHost(ctx, command.Workspace)
	job := c.newJob(agentprotocol.NewID(), command.Workspace, host, "")
	job.operation = command.Operation
	if err != nil {
		c.happen(job, happened{h: cannotBeSent, refusal: err})
		return job
	}
	// What on returns outlives the session.
	s, open := c.sessions.Session(host)
	if !open {
		c.happen(job, happened{h: cannotBeSent, refusal: ErrOffline})
		return job
	}
	job.process, job.parameters = s.Hello().ProcessID, agentprotocol.NoParameters{}
	if command.Prepare != nil {
		if err := c.opts.Data.Update(ctx, func(tx *store.Tx) (err error) {
			job.parameters, err = command.Prepare(tx, job.id)
			return err
		}); err != nil {
			c.happen(job, happened{h: cannotBeSent, refusal: err})
			return job
		}
	}
	// This also puts it in the list.
	c.happen(job, happened{h: isAsked})
	c.missed(job)
	return job
}

// missed ends a job that was chosen as its session ended: before it was in the list,
// or while it was still sent.
func (c *Controller) missed(job *Job) {
	if c.at(job) == nil {
		c.happen(job, happened{h: isCut})
	}
}

// sendStart sends the command of a job, with the workspace's assignment of that
// moment, until the agent has said something of it. The job is sent from right before
// the first write on, so that one whose agent goes earlier is known to have none.
func (c *Controller) sendStart(job *Job) {
	_, err := request(c, job, func(s *agentsession.Session) (start agentprotocol.StartJob, err error) {
		start = agentprotocol.StartJob{JobID: job.id, Operation: job.operation, Parameters: job.parameters}
		if start.Assignment, err = c.present(job.workspace); err != nil {
			return start, err
		}
		// The session can have ended while the assignment was read.
		if now, open := c.sessions.Session(job.host); !open || now != s {
			return start, agentsession.ErrEnded
		}
		if !c.happen(job, happened{h: isSent}) {
			return start, errNotSent
		}
		return start, nil
	})
	var refused *agentprotocol.Error
	switch {
	case err == nil, unheard(err):
	case errors.As(err, &refused) && refused.Kind == agentprotocol.KindAssignmentOutdated:
		c.outdated(job, err)
	default:
		c.happen(job, happened{h: isRefused, refusal: err})
	}
}

// outdated has a job whose assignment the agent refused chosen again.
func (c *Controller) outdated(job *Job, refusal error) {
	c.happen(job, happened{h: isOutdated, refusal: refusal})
	c.missed(job)
}

// present is the workspace's assignment as it is now.
func (c *Controller) present(workspace string) (out agentprotocol.Assignment, err error) {
	err = retry.Until(c.ctx, c.logged("reading the assignment of workspace "+workspace), func(ctx context.Context) error {
		out, err = Assignment(ctx, c.opts.Data, workspace)
		return err
	})
	return out, err
}

// openable returns the refusal of a job once the job it names can be opened, and
// without the name of one that never can.
func (c *Controller) openable(ctx context.Context, job *Job, refusal error) error {
	var busy *agentprotocol.Error
	if !errors.As(refusal, &busy) || busy.ActiveJobID == "" {
		return refusal
	}
	if holder := c.tell(job.host, job.process, busy.ActiveJobID, job.workspace, happened{h: isNamed}); holder != nil {
		if err := c.settled(ctx, holder); err != nil {
			return err
		}
		if _, known := holder.look(); known {
			return refusal
		}
	}
	unnamed := *busy
	unnamed.ActiveJobID = ""
	return &unnamed
}

// request makes a request about a job in each session of the host until it has a
// reply or the controller stops, which is ErrOffline. params are asked for each
// time, and an error of theirs but agentsession.ErrEnded is that of the request. It is
// not made to another process of the agent, which does not have the job: errRestarted.
func request[P agentprotocol.ParamsFor[R], R agentprotocol.Result](c *Controller, job *Job, params func(*agentsession.Session) (P, error)) (R, error) {
	var none R
	for {
		s, err := c.await(c.ctx, job.host)
		if err != nil {
			return none, ErrOffline
		}
		if s.Hello().ProcessID != job.process {
			return none, errRestarted
		}
		var result R
		p, err := params(s)
		if err == nil {
			result, err = agentsession.Call[R](c.ctx, s, p)
		}
		if err != nil && c.ctx.Err() != nil {
			return none, ErrOffline
		}
		if !errors.Is(err, agentsession.ErrEnded) {
			return result, err
		}
	}
}

// unheard says that a request had no reply and gets none. What happened to its job
// says what whoever waits gets.
func unheard(err error) bool {
	return errors.Is(err, errRestarted) || errors.Is(err, errNotSent) || errors.Is(err, ErrOffline)
}

// Answer gives an interview job one answer and returns the interview's next
// reply. The refusals are ErrNoJob, ErrNotWaiting, ErrOffline, an
// *agentprotocol.Error of the agent, and agentprotocol.ErrTooLarge for an answer
// that no message can carry, which leaves the job waiting. When ctx ends first,
// the answer is given nevertheless.
func (c *Controller) Answer(ctx context.Context, id string, session, submission json.RawMessage) (json.RawMessage, error) {
	job, err := c.manage(ctx, id, isToAnswer)
	if err != nil {
		return nil, err
	}
	type answered struct {
		reply agentprotocol.AnswerJobResult
		err   error
	}
	answer := agentprotocol.AnswerJob{JobID: id, AnswerID: agentprotocol.NewID(), Session: session, Submission: submission}
	replied := make(chan answered, 1)
	c.spawn(func() {
		reply, err := request(c, job, func(*agentsession.Session) (agentprotocol.AnswerJob, error) { return answer, nil })
		if errors.Is(err, errRestarted) {
			err = ErrNotWaiting
		}
		replied <- answered{reply, err}
	})
	a, err := wait(ctx, c, replied)
	if err != nil {
		return nil, err
	}
	return a.reply.Reply, a.err
}

// Cancel ends a job that waits for an answer, and returns when the agent said so
// and the job has ended so and released what it reserved. One request at a time
// cancels a job. The refusals are those of Answer. When ctx ends first, the job is
// cancelled nevertheless.
func (c *Controller) Cancel(ctx context.Context, id string) error {
	_, err := c.manage(ctx, id, isToCancel)
	return err
}

// sendCancel sends the request to cancel a job until the agent has decided it.
func (c *Controller) sendCancel(job *Job) {
	_, err := request(c, job, func(*agentsession.Session) (agentprotocol.CancelJob, error) {
		return agentprotocol.CancelJob{JobID: job.id}, nil
	})
	switch {
	case err == nil:
		c.happen(job, happened{h: saysCancelled})
	case !unheard(err):
		c.happen(job, happened{h: refusesCancel, refusal: err})
	}
}

// manage asks something of a job, and returns what that comes to.
func (c *Controller) manage(ctx context.Context, id string, h happening) (*Job, error) {
	job, ok := c.job(id)
	if !ok {
		return nil, ErrNoJob
	}
	asker := make(chan error, 1)
	c.happen(job, happened{h: h, asker: asker})
	refusal, err := wait(ctx, c, asker)
	return job, cmp.Or(err, refusal)
}

// Get returns the job with id, once it is shown.
func (c *Controller) Get(id string) (*Job, bool) {
	job, ok := c.job(id)
	if !ok {
		return nil, false
	}
	_, known := job.look()
	return job, known
}

// List returns every job that is shown, newest first.
func (c *Controller) List() []jobs.Snapshot {
	out := []jobs.Snapshot{}
	for _, job := range c.those(func(*Job) bool { return true }) {
		if snap, known := job.look(); known {
			out = append(out, snap)
		}
	}
	slices.SortFunc(out, order)
	return out
}

// Active returns the workspace's unfinished job, the newest when the end of the
// one before it has not come yet. It looks at no job of another workspace: the
// workspace list asks for each of its rows.
func (c *Controller) Active(workspace string) (active jobs.Snapshot, ok bool) {
	for _, job := range c.those(func(job *Job) bool { return job.workspace == workspace }) {
		if snap, known := job.look(); known && !snap.State.Terminal() && (!ok || order(snap, active) < 0) {
			active, ok = snap, true
		}
	}
	return active, ok
}

// order sorts the newest job first.
func order(a, b jobs.Snapshot) int {
	return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.JobID, b.JobID))
}
