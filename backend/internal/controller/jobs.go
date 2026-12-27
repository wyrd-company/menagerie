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
	// before the host is asked, and returns the operation's parameters. What it
	// records belongs to the job. Its transaction also reads the workspace's
	// assignment. Its error is Start's.
	Prepare func(tx *store.Tx, job string) (agentprotocol.Parameters, error)
}

// Start has the agent of the workspace's host run a job, and returns it when it
// has started, or has failed because the agent restarted. A refusal of the agent
// is an *agentprotocol.Error. A host that is away is ErrOffline, and nothing is
// recorded then; so is one whose answer the controller did not get before it
// stopped. When ctx ends first, the command goes on without its caller.
func (c *Controller) Start(ctx context.Context, command Command) (*Job, error) {
	job, err := c.ask(ctx, command)
	if err != nil {
		return nil, err
	}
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
	select {
	case <-job.decided:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return ErrOffline
	}
}

// ask sends a command, which is the controller's from then on.
func (c *Controller) ask(ctx context.Context, command Command) (*Job, error) {
	host := c.opts.HostOf(command.Workspace)
	s, ok := c.sessions.Session(host)
	if !ok {
		return nil, ErrOffline
	}
	start := agentprotocol.StartJob{JobID: agentprotocol.NewID(), Operation: command.Operation}
	if err := c.opts.Data.Update(ctx, func(tx *store.Tx) (err error) {
		if start.Parameters, err = command.Prepare(tx, start.JobID); err != nil {
			return err
		}
		start.Assignment, err = assignment(tx, command.Workspace)
		return err
	}); err != nil {
		return nil, err
	}
	job := c.newJob(asked, start.JobID, command.Workspace, command.Operation, host, s.Hello().ProcessID)
	job.created = time.Now()
	if _, ok := c.list(job); !ok {
		c.keep(job)
		c.happen(job, restarts, jobs.Event{}, nil)
		return job, nil
	}
	if !c.spawn(func() {
		if _, err := request(c, job, s, start); err != nil && !errors.Is(err, errRestarted) && c.ctx.Err() == nil {
			c.happen(job, isRefused, jobs.Event{}, err)
		}
	}) {
		return nil, ErrOffline
	}
	return job, nil
}

// openable returns the refusal of a job once the job it names can be opened, and
// without the name of one that never can.
func (c *Controller) openable(ctx context.Context, job *Job, refusal error) error {
	var busy *agentprotocol.Error
	if !errors.As(refusal, &busy) || busy.ActiveJobID == "" {
		return refusal
	}
	unnamed := *busy
	unnamed.ActiveJobID = ""
	holder, ok := c.list(c.newJob(told, busy.ActiveJobID, job.workspace, "", job.host, job.process))
	if !ok {
		return &unnamed
	}
	if err := c.settled(ctx, holder); err != nil {
		return err
	}
	if in, _ := holder.at(); in == gone {
		return &unnamed
	}
	return refusal
}

// request makes a request about a job, in the session s and then in each that
// follows while its reply is lost, until the controller stops. It is not made to
// another process of the agent, which does not have the job: errRestarted.
func request[R agentprotocol.Result](c *Controller, job *Job, s *agentsession.Session, params agentprotocol.ParamsFor[R]) (R, error) {
	var none R
	for {
		if s.Hello().ProcessID != job.process {
			return none, errRestarted
		}
		result, err := agentsession.Call(c.ctx, s, params)
		if c.ctx.Err() != nil && err != nil {
			return none, ErrOffline
		}
		if !errors.Is(err, agentsession.ErrEnded) {
			return result, err
		}
		if s, err = c.await(c.ctx, job.host); err != nil {
			return none, ErrOffline
		}
	}
}

// Answer gives an interview job one answer and returns the interview's next
// reply. The refusals are ErrNoJob, ErrNotWaiting, ErrOffline, an
// *agentprotocol.Error of the agent, and agentprotocol.ErrTooLarge for an answer
// that no message can carry, which leaves the job waiting. When ctx ends first,
// the answer is given nevertheless.
func (c *Controller) Answer(ctx context.Context, id string, session, submission json.RawMessage) (json.RawMessage, error) {
	job, s, err := c.unfinished(id)
	if err != nil {
		return nil, err
	}
	var reply agentprotocol.AnswerJobResult
	var refusal error
	answered := make(chan struct{})
	if !c.spawn(func() {
		defer close(answered)
		reply, refusal = request(c, job, s, agentprotocol.AnswerJob{JobID: id, AnswerID: agentprotocol.NewID(), Session: session, Submission: submission})
	}) {
		return nil, ErrOffline
	}
	select {
	case <-answered:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if errors.Is(refusal, errRestarted) {
		return nil, ErrNotWaiting
	}
	return reply.Reply, refusal
}

// Cancel ends a job that waits for an answer, and returns when it has ended so and
// released what it reserved. One request at a time cancels a job. The refusals
// are those of Answer, and any other error says why the name of a create is
// still reserved. When ctx ends first, the job is cancelled nevertheless.
func (c *Controller) Cancel(ctx context.Context, id string) error {
	job, s, err := c.unfinished(id)
	if err != nil {
		return err
	}
	if !job.cancel(true) {
		return ErrNotWaiting
	}
	refused := make(chan error, 1)
	if !c.spawn(func() {
		if _, err := request(c, job, s, agentprotocol.CancelJob{JobID: id}); err != nil {
			job.cancel(false)
			refused <- err
			return
		}
		c.happen(job, saysCancelled, jobs.Event{}, nil)
	}) {
		return ErrOffline
	}
	select {
	case <-job.done:
	case err := <-refused:
		if !errors.Is(err, errRestarted) {
			return err
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return ErrOffline
	}
	return job.howCancelled()
}

// cancel begins or gives up a request to cancel the job, and says whether it could
// begin.
func (j *Job) cancel(begin bool) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if begin && (j.cancelling || j.state != shown) {
		return false
	}
	j.cancelling = begin
	return true
}

// howCancelled is what a request to cancel the job came to, once it has ended.
func (j *Job) howCancelled() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.view.State != jobs.Ended {
		return ErrNotWaiting
	}
	return j.unreleased
}

// unfinished is a job that can be asked something, and the session to do it in.
func (c *Controller) unfinished(id string) (*Job, *agentsession.Session, error) {
	job, ok := c.Get(id)
	if !ok {
		return nil, nil, ErrNoJob
	}
	if in, _ := job.at(); in != shown {
		return nil, nil, ErrNotWaiting
	}
	s, ok := c.sessions.Session(job.host)
	if !ok {
		return nil, nil, ErrOffline
	}
	return job, s, nil
}

// Get returns the job with id, once it is shown.
func (c *Controller) Get(id string) (*Job, bool) {
	job, ok := c.job(id)
	if !ok {
		return nil, false
	}
	in, _ := job.at()
	return job, in.known()
}

// List returns every job that is shown, newest first.
func (c *Controller) List() []jobs.Snapshot {
	out := []jobs.Snapshot{}
	for _, job := range c.all() {
		if in, _ := job.at(); in.known() {
			out = append(out, job.Snapshot())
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
		if in, _ := job.at(); in != shown && in != cancelled {
			continue
		}
		if snap := job.Snapshot(); !ok || snap.CreatedAt.After(active.CreatedAt) {
			active, ok = snap, true
		}
	}
	return active, ok
}
