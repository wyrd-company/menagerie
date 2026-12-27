// ---
// relationships:
//   implements: menagerie
//   references: [workspace-api, template-service-api, browser-session-value-tampering]
// ---

package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

type jobsRunner = jobs.Runner

// interview is a job's answer mailbox. While the runner waits, the mailbox
// admits either one answer or a cancellation.
type interview struct {
	mu        sync.Mutex
	waiting   bool
	turns     chan turn
	cancelled chan struct{}
}

type turn struct {
	session, submission json.RawMessage
	result              chan turnResult
}

type turnResult struct {
	reply json.RawMessage
	err   error
}

// EventInterview is the job event type that carries interview replies.
const EventInterview = "interview"

// Answer submits one batch to a waiting interview job and returns the next
// reply's exact text. It implements agent.Interviews. A job that is not
// waiting, or that is already handling an answer, is refused with
// job-not-waiting; a template service refusal keeps its status and kind,
// and the job keeps waiting.
func (w *Workflows) Answer(ctx context.Context, jobID string, session, submission json.RawMessage) (json.RawMessage, error) {
	iv := w.interviewFor(jobID)
	if iv == nil {
		return nil, agent.ErrNotWaiting
	}
	iv.mu.Lock()
	if !iv.waiting {
		iv.mu.Unlock()
		return nil, agent.ErrNotWaiting
	}
	iv.waiting = false
	t := turn{session: session, submission: submission, result: make(chan turnResult, 1)}
	iv.turns <- t
	iv.mu.Unlock()
	select {
	case r := <-t.result:
		return r.reply, r.err
	case <-ctx.Done():
		// The runner still handles the answer and appends its reply as an
		// interview event.
		return nil, ctx.Err()
	}
}

// Cancel takes the waiting interview's turn so that an answer cannot advance it.
func (w *Workflows) Cancel(jobID string) bool {
	iv := w.interviewFor(jobID)
	if iv == nil {
		return false
	}
	iv.mu.Lock()
	defer iv.mu.Unlock()
	if !iv.waiting {
		return false
	}
	iv.waiting = false
	close(iv.cancelled)
	return true
}

func (w *Workflows) interviewFor(jobID string) *interview {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.interviews[jobID]
}

func (w *Workflows) open(jobID string) *interview {
	iv := &interview{turns: make(chan turn, 1), cancelled: make(chan struct{})}
	w.mu.Lock()
	w.interviews[jobID] = iv
	w.mu.Unlock()
	return iv
}

// close removes the mailbox and refuses an answer admitted but not taken.
func (w *Workflows) close(jobID string, iv *interview) {
	w.mu.Lock()
	delete(w.interviews, jobID)
	w.mu.Unlock()
	iv.mu.Lock()
	defer iv.mu.Unlock()
	iv.waiting = false
	select {
	case t := <-iv.turns:
		t.result <- turnResult{err: agent.ErrNotWaiting}
	default:
	}
}

// interviewSteps are the template service calls of one interview kind.
type interviewSteps struct {
	start  func(ctx context.Context) (*templates.Reply, error)
	answer func(ctx context.Context, session, submission json.RawMessage) (*templates.Reply, error)
}

// interview runs a template interview to its completed reply. Each reply
// is appended as an interview event. While questions remain the job waits
// for answers, with no expiry. A cancellation, flow stop or abort returns
// jobs.ErrEnded: nothing has been written.
func (w *Workflows) interview(ctx context.Context, run *jobs.Run, steps interviewSteps) (*templates.Reply, error) {
	if err := run.Phase("interview"); err != nil {
		return nil, fmt.Errorf("%w; nothing was written", err)
	}
	reply, err := steps.start(ctx)
	if err != nil {
		return nil, templateFailure("the template service refused the interview", err)
	}
	if err := run.Here(); err != nil {
		return nil, fmt.Errorf("the interview ended before its first question, and nothing was written: %w", err)
	}
	if err := emit(run, reply); err != nil {
		return nil, err
	}
	iv := w.open(run.JobID())
	defer w.close(run.JobID(), iv)
	for {
		switch reply.State {
		case templates.Completed:
			return reply, nil
		case templates.Ended:
			fmt.Fprintln(run.Log(""), "the interview ended; nothing was written")
			return nil, jobs.ErrEnded
		}
		iv.mu.Lock()
		iv.waiting = true
		err := run.SetState(jobs.WaitingForAnswers)
		iv.mu.Unlock()
		if err != nil {
			return nil, err
		}
		var t turn
		select {
		case t = <-iv.turns:
		case <-iv.cancelled:
			fmt.Fprintln(run.Log(""), "create cancelled before writing the workspace")
			return nil, jobs.ErrEnded
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if err := run.Phase("interview"); err != nil {
			return nil, ended(t, err)
		}
		next, err := steps.answer(ctx, t.session, t.submission)
		if err != nil {
			t.result <- turnResult{err: answerRefusal(err)}
			continue
		}
		if err := run.Here(); err != nil {
			return nil, ended(t, err)
		}
		if err := emit(run, next); err != nil {
			t.result <- turnResult{err: err}
			return nil, err
		}
		t.result <- turnResult{reply: next.Raw}
		reply = next
	}
}

// emit appends a reply as an interview event. One that no message to the
// controller can carry fails the job: nobody could answer it.
func emit(run *jobs.Run, reply *templates.Reply) error {
	err := run.Emit(EventInterview, reply.Raw)
	if errors.Is(err, agentprotocol.ErrTooLarge) {
		return errors.New("the interview's next step is larger than the 64 MiB that a message to the controller can have; nothing was written")
	}
	return err
}

// ended refuses an answer to a job whose workspace is not at its place any more, and returns
// the error with which the job ends.
func ended(t turn, err error) error {
	refusal := err
	var unusable *workspace.Unusable
	if errors.As(err, &unusable) {
		refusal = &agentprotocol.Error{Kind: workspace.KindUnusable, Message: unusable.Message}
	}
	t.result <- turnResult{err: refusal}
	return fmt.Errorf("the interview ended, and nothing was written after it began: %w", err)
}

// answerRefusal maps a template service error on an answer to the refusal the
// manager receives. The job keeps waiting.
func answerRefusal(err error) error {
	var refusal *templates.Error
	if errors.As(err, &refusal) {
		return &agentprotocol.Error{Kind: refusal.Kind, Message: refusal.Message}
	}
	var unavailable *templates.UnavailableError
	if errors.As(err, &unavailable) {
		return &agentprotocol.Error{Kind: KindTemplateUnavailable, Message: unavailable.Error()}
	}
	return err
}

// templateFailure fails a job with the template service's refusal.
func templateFailure(what string, err error) error {
	var refusal *templates.Error
	if errors.As(err, &refusal) {
		return &jobs.Failure{Kind: KindTemplateRefused, Err: fmt.Errorf("%s (%s): %s", what, refusal.Kind, refusal.Message)}
	}
	var unavailable *templates.UnavailableError
	if errors.As(err, &unavailable) {
		return &jobs.Failure{Kind: KindTemplateUnavailable, Err: fmt.Errorf("%s: %w", what, err)}
	}
	return err
}
