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
	"fmt"
	"slices"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// ErrNoJob means that no job has that ID.
var ErrNoJob = errors.New("no job with this id")

// ErrNotWaiting means that a job waits for no answer.
var ErrNotWaiting = errors.New("the job is not waiting for answers")

// errRestarted means that the agent's process that had a job is gone.
var errRestarted = errors.New("the agent restarted")

// errOver means that a job has ended before its command was sent, or sent again.
var errOver = errors.New("the job has ended")

// Command is what a manager asks of a workspace.
type Command struct {
	Workspace string
	Operation string
	// Host is where a create is to make the workspace, and where a remove-copy finds the folder.
	// The data say where any other workspace is, for which it is "".
	Host string
	// Prepare checks the request against the data, records what has to stand
	// before the host is asked, and returns the operation's parameters. What it
	// records belongs to the job: asked names it as a create would. Its error is
	// Start's. It is nil for a command with no parameters that needs none of this.
	Prepare func(tx *store.Tx, asked store.Create) (agentprotocol.Parameters, error)
	// Queued says that it is started by itself, as something that it waited for has come. It
	// waits until the first assignments of the host's session are over too: reports are taken
	// before that, and the agent refuses what differs from the assignments that it had before.
	Queued bool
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
	host, err := command.Host, error(nil)
	if host == "" {
		host, err = c.WorkspaceHost(ctx, command.Workspace)
	}
	job := c.newJob(agentprotocol.NewID(), command.Workspace, host, "")
	job.operation = command.Operation
	if err != nil {
		c.happen(job, happened{h: cannotBeSent, refusal: err})
		return job
	}
	if refusal := c.moves.refuses(command, host); refusal != nil {
		c.happen(job, happened{h: cannotBeSent, refusal: refusal})
		return job
	}
	s, open := c.sessions.Session(host)
	if !open {
		c.happen(job, happened{h: cannotBeSent, refusal: ErrOffline})
		return job
	}
	p := c.on(host)
	if p != nil && !p.hasJoined() {
		refusal := waits(host)
		if command.Queued {
			// It is tried again once the host was taken over, as when it is back.
			refusal = ErrOffline
		}
		c.happen(job, happened{h: cannotBeSent, refusal: refusal})
		return job
	}
	if command.Queued && p != nil {
		select {
		case <-p.assigned:
		case <-c.ctx.Done():
		}
	}
	job.process, job.session, job.parameters = s.Hello().ProcessID, s, agentprotocol.NoParameters{}
	if command.Prepare != nil {
		if err := c.opts.Data.Update(ctx, func(tx *store.Tx) (err error) {
			// The host can have been removed since, or its key been retired.
			if speaks, err := tx.Speaks(host, s.Key()); err != nil {
				return err
			} else if !speaks {
				return ErrOffline
			}
			if job.parameters, err = command.Prepare(tx, store.Create{Workspace: job.workspace, Host: host, Job: job.id, Process: job.process}); err != nil {
				return err
			}
			job.of, err = tx.WorkspaceID(job.workspace)
			return err
		}); err != nil {
			c.happen(job, happened{h: cannotBeSent, refusal: err})
			return job
		}
	}
	// This also puts it in the list.
	c.happen(job, happened{h: isAsked})
	return job
}

// sendStart sends the command of a chosen job on the session it was chosen for, or on
// none, and once it was sent in each later one of the same process, until the agent has
// said something of it. Each time it has the workspace's assignment of that moment.
func (c *Controller) sendStart(job *Job, s *agentsession.Session) {
	send := func(on *agentsession.Session) (none agentprotocol.StartJobResult, err error) {
		s = on
		start := agentprotocol.StartJob{JobID: job.id, Operation: job.operation, Parameters: job.parameters}
		if job.step != nil {
			start.MoveID = job.step.move
			start.Assignment, err = c.ofMove(job.workspace, job.step)
		} else if job.operation == agentprotocol.OperationRemoveCopy {
			start.Assignment, err = c.copyOn(job.host, job.workspace)
		} else {
			start.Assignment, err = c.present(job.workspace)
		}
		if err == nil && job.of != "" && job.of != start.Assignment.WorkspaceID {
			err = fmt.Errorf("%w: %s, whose folder has gone; another of the name is there by now", workspace.ErrNotFound, job.workspace)
		}
		if now, _ := c.sessions.Session(job.host); errors.Is(err, workspace.ErrNotFound) && now != on {
			// The host was away since, and what the agent reported when it was back ended it.
			return none, agentsession.ErrNotSent
		}
		if err != nil {
			return none, err
		}
		// The session calls this right before it writes, with no lock of its own. It
		// takes the job's lock and then the controller's, which nobody holds while
		// waiting for a session, and it waits for nothing else.
		return agentsession.CallIf(c.ctx, s, start, func() error {
			if !c.happen(job, happened{h: isSent}) {
				return errOver
			}
			return nil
		})
	}
	_, err := send(s)
	if errors.Is(err, agentsession.ErrNotSent) {
		c.happen(job, happened{h: isCut})
		return
	}
	if errors.Is(err, agentsession.ErrEnded) {
		_, err = request(c, job, send)
	}
	var refused *agentprotocol.Error
	switch {
	case err == nil, unheard(err), c.ctx.Err() != nil:
	case errors.As(err, &refused) && refused.Kind == agentprotocol.KindAssignmentOutdated && job.again():
		c.happen(job, happened{h: isOutdated, refusal: err, session: s})
	default:
		c.happen(job, happened{h: isRefused, refusal: err})
	}
}

// again says whether a command whose assignment was out of date is sent once more.
func (j *Job) again() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.outdated < outdatedAgain
}

// present is the workspace's assignment as it is now, or workspace.ErrNotFound when no host
// has the workspace any more.
func (c *Controller) present(name string) (out agentprotocol.Assignment, err error) {
	var gone error
	if err := retry.Until(c.ctx, c.logged("reading the assignment of workspace "+name), func(ctx context.Context) (err error) {
		if out, err = Assignment(ctx, c.opts.Data, name); errors.Is(err, workspace.ErrNotFound) {
			gone, err = err, nil
		}
		return err
	}); err != nil {
		return out, err
	}
	return out, gone
}

// copyOn is what the command to remove a folder of a host carries: whose the name of the folder
// is. That is a workspace of another host, or nobody for what a move left, now as when a manager
// asked for it, or there is no such copy; see Copy.
func (c *Controller) copyOn(host, name string) (out agentprotocol.Assignment, err error) {
	var none error
	if err := retry.Until(c.ctx, c.logged("reading whose the name "+name+" is"), func(ctx context.Context) error {
		return c.opts.Data.Update(ctx, func(tx *store.Tx) (err error) {
			var holder string
			if holder, _, err = Copy(tx, host, name); isNoCopy(err) {
				none, err = err, nil
			}
			out = agentprotocol.Assignment{Workspace: name, WorkspaceID: holder, Role: agentprotocol.RoleOldCopy, SelectionImported: true}
			return err
		})
	}); err != nil {
		return out, err
	}
	return out, none
}

// openable returns the refusal of a job once the job it names can be opened, and
// without the name of one that never can.
func (c *Controller) openable(ctx context.Context, job *Job, refusal error) error {
	var busy *agentprotocol.Error
	if !errors.As(refusal, &busy) || busy.ActiveJobID == "" || c.moves.of(busy.ActiveJobID) != nil {
		return refusal
	}
	if holder := c.tell(c.ctx, job.host, job.process, busy.ActiveJobID, job.workspace, happened{h: isNamed}); holder != nil {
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
// reply, or the controller stops or forgets the job, which is ErrOffline. It is not made to another process
// of the agent, which does not have the job: errRestarted.
func request[R agentprotocol.Result](c *Controller, job *Job, call func(*agentsession.Session) (R, error)) (R, error) {
	var none R
	for {
		s, err := c.await(c.ctx, job.host, job.left)
		if err != nil {
			return none, ErrOffline
		}
		if s.Hello().ProcessID != job.process {
			return none, errRestarted
		}
		result, err := call(s)
		if err != nil && c.ctx.Err() != nil {
			return none, ErrOffline
		}
		if !errors.Is(err, agentsession.ErrEnded) && !errors.Is(err, agentsession.ErrNotSent) {
			return result, err
		}
	}
}

// unheard says that a request had no reply and gets none. What happened to its job
// says what whoever waits gets.
func unheard(err error) bool {
	return errors.Is(err, errRestarted) || errors.Is(err, errOver) || errors.Is(err, ErrOffline)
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
		reply, err := request(c, job, func(s *agentsession.Session) (agentprotocol.AnswerJobResult, error) {
			return agentsession.Call(c.ctx, s, answer)
		})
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
	_, err := request(c, job, func(s *agentsession.Session) (agentprotocol.CancelJobResult, error) {
		return agentsession.Call(c.ctx, s, agentprotocol.CancelJob{JobID: job.id})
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
	if v := c.moves.of(id); v != nil {
		return v.job, true
	}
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
	for _, v := range c.moves.list() {
		out = append(out, v.job.Snapshot())
	}
	slices.SortFunc(out, order)
	return out
}

// Active returns the unfinished job of a host's workspace, the newest when the end of the
// one before it has not come yet. It looks at no job of another workspace: the
// workspace list asks for each of its rows. What another host does with a folder that only has
// the name of the workspace is none of its jobs. While the workspace is being moved, that is its
// job, whatever its host commits meanwhile.
func (c *Controller) Active(host, workspace string) (active jobs.Snapshot, ok bool) {
	if v := c.moves.unfinished(workspace); v != nil && v.now().Has(host) {
		return v.job.Snapshot(), true
	}
	for _, job := range c.those(func(job *Job) bool { return job.host == host && job.workspace == workspace }) {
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
