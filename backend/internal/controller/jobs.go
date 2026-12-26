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
	"maps"
	"slices"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// ErrNoJob means that no job has that ID.
var ErrNoJob = errors.New("no job with this id")

// ErrNotWaiting means that a job waits for no answer.
var ErrNotWaiting = errors.New("the job is not waiting for answers")

// errRestarted means that the agent's process that had a job is gone.
var errRestarted = errors.New("the agent restarted")

// Command is what a manager asks of a workspace.
type Command struct {
	Workspace string
	Operation string
	// Prepare checks the request against the data, records what has to stand
	// before the host is asked, and returns the operation's parameters. Its
	// transaction also reads the workspace's assignment. Its error is Start's.
	Prepare func(tx *store.Tx) (agentprotocol.Parameters, error)
}

// Start has the agent of the workspace's host run a job, and returns it when it
// has started. A refusal of the agent is an *agentprotocol.Error. A host that is
// away is ErrOffline, and nothing is recorded then; so is one whose answer the
// controller did not get before it stopped. When ctx ends first, the command goes
// on without its caller.
func (c *Controller) Start(ctx context.Context, command Command) (*Job, error) {
	host := c.opts.HostOf(command.Workspace)
	s, ok := c.sessions.Session(host)
	if !ok {
		return nil, ErrOffline
	}
	start := agentprotocol.StartJob{JobID: agentprotocol.NewID(), Operation: command.Operation}
	if err := c.opts.Data.Update(ctx, func(tx *store.Tx) (err error) {
		if start.Parameters, err = command.Prepare(tx); err != nil {
			return err
		}
		start.Assignment, err = assignment(tx, command.Workspace)
		return err
	}); err != nil {
		return nil, err
	}
	job := c.newJob(start.JobID, command.Workspace, command.Operation, host, s.Hello().ProcessID)
	job.created = time.Now()
	c.mu.Lock()
	c.jobs[job.id] = job
	c.mu.Unlock()
	if !c.spawn(func() { c.command(job, s, start) }) {
		return nil, ErrOffline
	}
	select {
	case <-job.shown:
		return job, nil
	case <-job.refused:
		return nil, job.refusal
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, ErrOffline
	}
}

// command sends a job's start-job until it is decided. Its first event then shows
// a job that started.
func (c *Controller) command(job *Job, s *agentsession.Session, start agentprotocol.StartJob) {
	_, err := request(c.ctx, c, job, s, start)
	if err == nil || errors.Is(err, errRestarted) || c.ctx.Err() != nil {
		return
	}
	if err := c.release(job); err != nil {
		c.opts.Logf("menagerie: %v", err)
	}
	c.forget(job)
	job.refusal = err
	close(job.refused)
}

// request makes a request about a job, in the session s and then in each that
// follows while its reply is lost, until ctx ends. It is not made to another
// process of the agent, which does not have the job: errRestarted.
func request[R agentprotocol.Result](ctx context.Context, c *Controller, job *Job, s *agentsession.Session, params agentprotocol.ParamsFor[R]) (R, error) {
	var none R
	for {
		if s.Hello().ProcessID != job.process {
			c.lose(job)
			return none, errRestarted
		}
		result, err := agentsession.Call(ctx, s, params)
		if !errors.Is(err, agentsession.ErrEnded) {
			return result, err
		}
		if s, err = c.await(ctx, job.host); err != nil {
			return none, err
		}
	}
}

// take gives a job its next event, and does what follows from its result.
func (c *Controller) take(job *Job, event jobs.Event) {
	if event.Type == jobs.EventResult && job.next(event.ID) {
		err := c.release(job)
		if c.ctx.Err() != nil {
			// The next process of the controller asks for the event.
			return
		}
		if err != nil {
			c.opts.Logf("menagerie: %v", err)
			job.mu.Lock()
			job.unreleased = err
			job.mu.Unlock()
		}
	}
	if job.add(event) && event.Type == jobs.EventResult {
		c.applyTo(job.workspace)
	}
}

// lose ends a job whose agent's process is gone. A create's workspace stays,
// because the folder may have been made.
func (c *Controller) lose(job *Job) {
	ended, unknown := job.lose(time.Now())
	if unknown {
		c.forget(job)
	}
	if ended {
		c.applyTo(job.workspace)
	}
}

// release gives the name of a create's workspace back, unless the create made
// its folder.
func (c *Controller) release(job *Job) error {
	if job.operation != agentprotocol.OperationCreate {
		return nil
	}
	if err := c.opts.Data.AbandonCreate(c.ctx, job.workspace); err != nil {
		return errors.Join(errors.New("the name of workspace "+job.workspace+", whose create ended, could not be released"), err)
	}
	return nil
}

// Answer gives an interview job one answer and returns the interview's next
// reply. The refusals are ErrNoJob, ErrNotWaiting, ErrOffline, an
// *agentprotocol.Error of the agent, and agentprotocol.ErrTooLarge for an answer
// that no message can carry, which leaves the job waiting.
func (c *Controller) Answer(ctx context.Context, id string, session, submission json.RawMessage) (json.RawMessage, error) {
	job, s, err := c.unfinished(id)
	if err != nil {
		return nil, err
	}
	result, err := request(ctx, c, job, s, agentprotocol.AnswerJob{JobID: id, AnswerID: agentprotocol.NewID(), Session: session, Submission: submission})
	if errors.Is(err, errRestarted) {
		return nil, ErrNotWaiting
	}
	return result.Reply, err
}

// Cancel ends a job that waits for an answer, and returns when it has ended. One
// request at a time cancels a job. The refusals are those of Answer, and any
// other error says why the workspace of a create keeps its name.
func (c *Controller) Cancel(ctx context.Context, id string) error {
	job, s, err := c.unfinished(id)
	if err != nil {
		return err
	}
	job.mu.Lock()
	busy := job.cancelling
	job.cancelling = true
	job.mu.Unlock()
	if busy {
		return ErrNotWaiting
	}
	defer func() {
		job.mu.Lock()
		defer job.mu.Unlock()
		job.cancelling = false
	}()
	if _, err := request(ctx, c, job, s, agentprotocol.CancelJob{JobID: id}); errors.Is(err, errRestarted) {
		return ErrNotWaiting
	} else if err != nil {
		return err
	}
	// The result comes as an event of its own.
	select {
	case <-job.done:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return ErrOffline
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	return job.unreleased
}

// unfinished is a job that can be asked something, and the session to do it in.
func (c *Controller) unfinished(id string) (*Job, *agentsession.Session, error) {
	job, ok := c.Get(id)
	if !ok {
		return nil, nil, ErrNoJob
	}
	if _, ended := job.view(); ended {
		return nil, nil, ErrNotWaiting
	}
	s, ok := c.sessions.Session(job.host)
	if !ok {
		return nil, nil, ErrOffline
	}
	return job, s, nil
}

func (c *Controller) job(id string) (*Job, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	job, ok := c.jobs[id]
	return job, ok
}

// Get returns the job with id, once it is shown.
func (c *Controller) Get(id string) (*Job, bool) {
	job, ok := c.job(id)
	if !ok {
		return nil, false
	}
	shown, _ := job.view()
	return job, shown
}

func (c *Controller) forget(job *Job) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.jobs, job.id)
}

func (c *Controller) all() []*Job {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Collect(maps.Values(c.jobs))
}

// List returns every job that is shown, newest first.
func (c *Controller) List() []jobs.Snapshot {
	out := []jobs.Snapshot{}
	for _, job := range c.all() {
		if snap := job.Snapshot(); snap.LastEventID > 0 {
			out = append(out, snap)
		}
	}
	slices.SortFunc(out, func(a, b jobs.Snapshot) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.JobID, b.JobID))
	})
	return out
}

// Active returns the workspace's unfinished job, the newest when the end of the
// one before it has not come yet.
func (c *Controller) Active(workspace string) (active jobs.Snapshot, ok bool) {
	for _, job := range c.all() {
		if job.workspace != workspace {
			continue
		}
		if snap := job.Snapshot(); snap.LastEventID > 0 && snap.FinishedAt == nil && !snap.CreatedAt.Before(active.CreatedAt) {
			active, ok = snap, true
		}
	}
	return active, ok
}

// ApplyPolicies starts an apply-policies on a workspace. While the workspace has
// another job or its host is away it is queued instead, once for a workspace,
// and no job is returned. It applies the selection of the moment it starts.
func (c *Controller) ApplyPolicies(ctx context.Context, workspace string) (*Job, error) {
	c.queue(workspace)
	return c.applyQueued(ctx, workspace)
}

func (c *Controller) queue(workspace string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queued[workspace] = true
}

func (c *Controller) dequeue(workspace string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	queued := c.queued[workspace]
	delete(c.queued, workspace)
	return queued
}

func (c *Controller) applyQueued(ctx context.Context, workspace string) (*Job, error) {
	for c.dequeue(workspace) {
		job, err := c.Start(ctx, Command{Workspace: workspace, Operation: agentprotocol.OperationApplyPolicies,
			Prepare: func(*store.Tx) (agentprotocol.Parameters, error) { return agentprotocol.NoParameters{}, nil }})
		var refused *agentprotocol.Error
		busy := errors.As(err, &refused) && refused.ActiveJobID != ""
		if !busy && !errors.Is(err, ErrOffline) {
			return job, err
		}
		c.queue(workspace)
		// What it waits for can have come before it was queued, and then
		// nothing else starts it.
		if busy {
			before, ok := c.job(refused.ActiveJobID)
			if !ok {
				return nil, nil
			}
			if _, ended := before.view(); !ended {
				return nil, nil
			}
		} else if _, ok := c.sessions.Session(c.opts.HostOf(workspace)); !ok {
			return nil, nil
		}
	}
	return nil, nil
}

// applyTo starts what is queued for a workspace.
func (c *Controller) applyTo(workspace string) {
	c.mu.Lock()
	queued := c.queued[workspace]
	c.mu.Unlock()
	if !queued {
		return
	}
	c.spawn(func() {
		if _, err := c.applyQueued(c.ctx, workspace); err != nil && c.ctx.Err() == nil {
			c.opts.Logf("menagerie: the policies of workspace %s were not applied: %v", workspace, err)
		}
	})
}

// applyOn starts what is queued for the workspaces of a host.
func (c *Controller) applyOn(host string) {
	c.mu.Lock()
	queued := slices.Collect(maps.Keys(c.queued))
	c.mu.Unlock()
	for _, workspace := range queued {
		if c.opts.HostOf(workspace) == host {
			c.applyTo(workspace)
		}
	}
}
