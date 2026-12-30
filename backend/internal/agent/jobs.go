// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
//   references: workspace-api
// ---

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// The kinds of the refusals of a request about a job.
const (
	KindUnknownOperation = "unknown-operation"
	KindWorkspaceBusy    = "workspace-busy"
	KindJobNotFound      = "job-not-found"
	KindJobNotWaiting    = "job-not-waiting"
	// KindWorkspaceMoving refuses whatever is no step of the move that the workspace is in.
	KindWorkspaceMoving = "workspace-moving"
)

// ErrNotWaiting refuses an answer to a job that waits for none.
var ErrNotWaiting = &agentprotocol.Error{Kind: KindJobNotWaiting, Message: "the job is not waiting for answers"}

// command is the start-job with one job ID.
type command struct {
	// deciding is held by the request that decides it.
	deciding sync.Mutex
	decided  bool
	refusal  error
}

// startJob starts a job once, and answers a repetition as the first was.
func (a *Agent) startJob(ctx context.Context, _ *agentsession.Session, p agentprotocol.StartJob) (agentprotocol.StartJobResult, error) {
	a.mu.Lock()
	c := a.commands[p.JobID]
	if c == nil {
		c = &command{}
		a.commands[p.JobID] = c
	}
	a.mu.Unlock()
	c.deciding.Lock()
	defer c.deciding.Unlock()
	if !c.decided {
		err := a.start(ctx, p)
		// Neither what the end of the session interrupted nor an assignment that is
		// out of date decides anything.
		if err != nil && (ctx.Err() != nil || errors.Is(err, errOutdated)) {
			return agentprotocol.StartJobResult{}, err
		}
		c.decided, c.refusal = true, err
	}
	if c.refusal != nil {
		return agentprotocol.StartJobResult{}, c.refusal
	}
	return agentprotocol.StartJobResult{JobID: p.JobID}, nil
}

// start starts a job whose assignment and checks hold as it takes the workspace's
// slot: when another job has ended since they were looked at, they are again.
func (a *Agent) start(ctx context.Context, p agentprotocol.StartJob) error {
	operation, ok := a.opts.Operations[p.Operation]
	if !ok {
		return &agentprotocol.Error{Kind: KindUnknownOperation, Message: fmt.Sprintf("operation %q is not available", p.Operation)}
	}
	workspace := p.Assignment.Workspace
	if err := a.usable(ctx); err != nil {
		return err
	}
	if agentprotocol.MoveStep(p.Operation) {
		if err := a.replaces(ctx, workspace); err != nil {
			return err
		}
	}
	checkedCredentials := false
	for {
		ended := a.opts.Jobs.Ended(workspace)
		if p.Operation == agentprotocol.OperationRemoveCopy {
			// Its assignment says whose the name is, and gives this host nothing.
			if err := a.seen(ctx, workspace); err != nil {
				return err
			}
		} else if agentprotocol.MoveStep(p.Operation) {
			// What this host has of the move decides whether the step is made.
			checkedCredentials = true
		} else if err := a.current(ctx, p.Operation, p.Assignment); err != nil {
			return err
		}
		// Local validation still decides whether the workspace exists during a create.
		// StartAfter can retry the same command after another job ends. A successful
		// check still belongs to this assignment, which current checks on each retry.
		if _, busy := a.opts.Jobs.Active(workspace); !busy && !checkedCredentials {
			if err := a.checkJobCredentials(ctx, p); err != nil {
				return err
			}
			checkedCredentials = true
		}
		runner, err := operation(ctx, p)
		if err != nil {
			return err
		}
		_, err = a.opts.Jobs.StartAfter(ended, p.JobID, workspace, p.Operation, runner)
		if errors.Is(err, jobs.ErrMoved) {
			continue
		}
		var busy *jobs.BusyError
		if errors.As(err, &busy) {
			return &agentprotocol.Error{Kind: KindWorkspaceBusy, Message: busy.Error(), ActiveJobID: busy.ActiveJobID}
		}
		return err
	}
}

// replaces ends a step of a move that still runs as another one is sent: the controller has given up
// the first, as after a lost connection. The others are short, and refuse the new one as busy.
func (a *Agent) replaces(ctx context.Context, name string) error {
	running, ok := a.opts.Jobs.Active(name)
	if !ok || !stops[running.Snapshot().Operation] {
		return nil
	}
	ended := a.opts.Jobs.Stop(name, running.Snapshot().Operation, jobs.Error{Kind: "cancelled", Message: "another step of the move was sent"})
	if ended == nil {
		return nil
	}
	select {
	case <-ended:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// planMove says what stops a move on this host's side.
func (a *Agent) planMove(ctx context.Context, _ *agentsession.Session, p agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error) {
	if a.opts.Moves == nil {
		return agentprotocol.PlanMoveResult{}, errors.New("this host takes part in no move")
	}
	if err := a.usable(ctx); err != nil {
		return agentprotocol.PlanMoveResult{}, err
	}
	return a.opts.Moves.Plan(ctx, p)
}

// stops are the steps of a move that a cancel-job ends as they run. What they did by then, the undo
// of the move finds.
var stops = map[string]bool{agentprotocol.OperationMoveBuild: true, agentprotocol.OperationMoveCopy: true, agentprotocol.OperationMoveStart: true}

// seen has the data say what is at a folder's place now, and refuses a command while that cannot
// be said.
func (a *Agent) seen(ctx context.Context, name string) error {
	state, _, _, ok := a.looks.folder(ctx, name)
	switch {
	case !ok:
		return ctx.Err()
	case state == agentprotocol.StateUnknown:
		return &agentprotocol.Error{Kind: workspace.KindUnusable, Message: fmt.Sprintf("the workspace root does not say what the folder %s is", name)}
	}
	return nil
}

// usable refuses a command while the workspace root cannot be used.
func (a *Agent) usable(ctx context.Context) error {
	err := a.looks.usable(ctx)
	var unusable *workspace.Unusable
	if errors.As(err, &unusable) {
		return &agentprotocol.Error{Kind: workspace.KindUnusable, Message: unusable.Message}
	}
	return err
}

// job is a job of this process.
func (a *Agent) job(id string) (*jobs.Job, error) {
	job, ok := a.opts.Jobs.Get(id)
	if !ok {
		return nil, &agentprotocol.Error{Kind: KindJobNotFound, Message: "the workspace's host has no job with this id"}
	}
	return job, nil
}

// answer is the answer-job with one answer ID. done is closed with its outcome.
type answer struct {
	done  chan struct{}
	reply json.RawMessage
	err   error
}

// answerJob gives an interview an answer once, and answers a repetition as the
// first was.
func (a *Agent) answerJob(ctx context.Context, _ *agentsession.Session, p agentprotocol.AnswerJob) (agentprotocol.AnswerJobResult, error) {
	if _, err := a.job(p.JobID); err != nil {
		return agentprotocol.AnswerJobResult{}, err
	}
	a.mu.Lock()
	given := a.answers[p.AnswerID]
	if given == nil {
		given = &answer{done: make(chan struct{})}
		a.answers[p.AnswerID] = given
		// The template service can take longer than the session lasts.
		go func() {
			defer close(given.done)
			given.reply, given.err = a.opts.Interviews.Answer(a.ctx, p.JobID, p.Session, p.Submission)
		}()
	}
	a.mu.Unlock()
	select {
	case <-given.done:
		return agentprotocol.AnswerJobResult{Reply: given.reply}, given.err
	case <-ctx.Done():
		return agentprotocol.AnswerJobResult{}, ctx.Err()
	}
}

// cancelJob ends a job that waits for an answer, and answers when it has ended.
func (a *Agent) cancelJob(ctx context.Context, _ *agentsession.Session, p agentprotocol.CancelJob) (agentprotocol.CancelJobResult, error) {
	var none agentprotocol.CancelJobResult
	job, err := a.job(p.JobID)
	if err != nil {
		return none, err
	}
	if snap := job.Snapshot(); stops[snap.Operation] {
		if ended := a.opts.Jobs.Stop(snap.Workspace, snap.Operation, jobs.Error{Kind: "cancelled", Message: "the move was cancelled"}); ended == nil && !snap.State.Terminal() {
			return none, ErrNotWaiting
		}
		select {
		case <-job.Done():
			return none, nil
		case <-ctx.Done():
			return none, ctx.Err()
		}
	}
	a.mu.Lock()
	if !a.cancelled[p.JobID] {
		if !a.opts.Interviews.Cancel(p.JobID) {
			a.mu.Unlock()
			return none, ErrNotWaiting
		}
		a.cancelled[p.JobID] = true
	}
	a.mu.Unlock()
	select {
	case <-job.Done():
	case <-ctx.Done():
		return none, ctx.Err()
	}
	if job.Snapshot().State != jobs.Ended {
		return none, errors.New("the job was cancelled but did not end so; see its log")
	}
	return none, nil
}
