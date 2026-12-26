// ---
// relationships:
//   implements: controller-and-agents
// ---

package agentsession

import "context"

// step is a step of a session, by its name in the table of the package
// documentation. The tests make their cases from that table.
type step string

const (
	stepDial        step = "dial"
	stepKey         step = "key"
	stepHello       step = "hello"
	stepApproval    step = "approval"
	stepVersion     step = "version"
	stepReplacement step = "replacement"
	stepStarting    step = "Starting"
	stepWelcome     step = "welcome"
	stepOpen        step = "open"
	stepStarted     step = "Started"
	stepReceived    step = "Received"
	stepAnswer      step = "Answer"
	stepEnded       step = "Ended"
)

// life is that of one connection and of the session it carries, from before
// there is either. It ends once, and it decides each of their steps.
type life struct {
	// ctx is the one thing that says whether the end has come. It comes from the
	// context of the side, so a stop is seen here as soon as it was made.
	ctx    context.Context
	cancel context.CancelCauseFunc
	// side is that context, and stopped what its end is told as.
	side    context.Context
	stopped error
	watch   watch
}

// watch is told of each decision, in tests: before it, and again with begins
// when the step begins.
type watch func(l *life, at step, begins bool)

func newLife(side context.Context, stopped error, watch watch) *life {
	if watch == nil {
		watch = func(*life, step, bool) {}
	}
	l := &life{side: side, stopped: stopped, watch: watch}
	l.ctx, l.cancel = context.WithCancelCause(side)
	return l
}

// take makes a step unless the end has come, and is the one place that decides
// it, so that the table in the package documentation holds for each step. It
// returns what the step does, or what ended the life, which is never nil: a
// caller that goes on only without an error cannot go on after the end. An end
// that comes after the decision finds the step under way.
func (l *life) take(at step, do func() error) error {
	l.watch(l, at, false)
	if l.ctx.Err() != nil {
		return l.cause()
	}
	l.watch(l, at, true)
	return do()
}

// last makes the one step that an end does not decline: Ended, which belongs to
// every Starting.
func (l *life) last(do func()) {
	l.watch(l, stepEnded, false)
	l.watch(l, stepEnded, true)
	do()
}

// end ends the life. Only the first cause counts.
func (l *life) end(cause error) { l.cancel(cause) }

// cause is what ended the life, and nil before.
func (l *life) cause() error {
	cause := context.Cause(l.ctx)
	if cause != nil && cause == context.Cause(l.side) {
		return l.stopped
	}
	return cause
}
