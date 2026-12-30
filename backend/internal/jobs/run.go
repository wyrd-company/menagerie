// ---
// relationships:
//   implements: menagerie
//   references: workspace-api
// ---

package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"unicode/utf8"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Place is where a job works: the folder of its workspace. *agentstore.Place satisfies it.
type Place interface {
	// Here fails when the workspace's path no longer leads to the folder that the job began
	// in, with a *workspace.Unusable when that of the workspace root does not lead to the root.
	Here() error
	// Own is a path of the folder for what this process does itself. It leads to the folder
	// that the job began in, whatever is at the workspace's path.
	Own() string
	// Named is a text in which Own has the path that everyone knows.
	Named(text string) string
	// Rest says that the job does nothing there until it calls Here again.
	Rest()
	// Elsewhere is what is to be said of the folder that was at the workspace root's path
	// instead, "" for nothing.
	Elsewhere() string
	// Make makes the folder, for a create, and has it be the workspace with this ID.
	Make(ctx context.Context, id string) error
	// MakeCopy has the folder be an incomplete copy that a move is making, and makes it when it
	// is not there.
	MakeCopy(ctx context.Context, move string, bytes int64, volumes map[string]string) error
	Close() error
}

// Run is a runner's handle to its job.
type Run struct {
	job   *Job
	place Place

	mu      sync.Mutex
	writers []*lineWriter
}

// JobID returns the identifier of the run's job.
func (r *Run) JobID() string { return r.job.id }

// enter opens the place where the job works.
func (r *Run) enter(ctx context.Context) error {
	open := r.job.manager.opts.Place
	if open == nil {
		return nil
	}
	place, err := open(ctx, r.job.workspace, r.job.operation)
	if err != nil {
		return failure(err)
	}
	r.place = place
	return nil
}

// leave closes it, and returns what the job comes to. A job that ends while its place is not
// there any more has failed for that, whatever its last step says of it: a step that found
// nothing, or one that Docker did at the path of the workspace. The final step of a job is
// decided elsewhere, and stands.
func (r *Run) leave(err error) error {
	if r.place == nil {
		return err
	}
	defer r.place.Close()
	r.job.mu.Lock()
	final := r.job.final
	r.job.mu.Unlock()
	if known := failure(err); known != err {
		err = known
	} else if !errors.Is(err, ErrEnded) && !final {
		var unusable *workspace.Unusable
		here := r.Here()
		switch {
		case here == nil:
		case err == nil:
			err = failure(fmt.Errorf("%w; the job had done its last step by then", here))
		case errors.As(here, &unusable):
			err = failure(fmt.Errorf("%w; the step that was running failed with: %v", here, err))
		}
	}
	if err == nil {
		return nil
	}
	if errors.As(err, new(*workspace.Unusable)) {
		if elsewhere := r.place.Elsewhere(); elsewhere != "" {
			err = failure(fmt.Errorf("%w; %s", err, elsewhere))
		}
	}
	if text, named := err.Error(), r.place.Named(err.Error()); text != named {
		return &renamed{text: named, err: err}
	}
	return err
}

// failure has the kind of a workspace root that cannot be used.
func failure(err error) error {
	var unusable *workspace.Unusable
	if !errors.As(err, &unusable) {
		return err
	}
	return &Failure{Kind: workspace.KindUnusable, Err: err}
}

// renamed is an error with another text.
type renamed struct {
	text string
	err  error
}

func (e *renamed) Error() string { return e.text }
func (e *renamed) Unwrap() error { return e.err }

// Phase records the step the job is in. It keeps the job running, and the
// phase's time limit counts from this call.
//
// Before a step comes a wait, in which the workspace root can have gone. So Phase fails, as
// Here does, and the step must not begin then.
func (r *Run) Phase(name string) error {
	if err := r.Here(); err != nil {
		return err
	}
	r.job.setState(Running, name, true)
	return nil
}

// Here fails when the workspace's path no longer leads to the folder that the job began in. A
// step calls it after each wait and before it writes there or has others do so, and before
// anything is recorded from what they made.
func (r *Run) Here() error {
	if r.place == nil {
		return nil
	}
	return failure(r.place.Here())
}

// Own is the path of the workspace's folder for what this process does itself, which is
// folder for everyone else.
func (r *Run) Own(folder string) string {
	if r.place == nil {
		return folder
	}
	return r.place.Own()
}

// Make makes the folder of the workspace that a create is for, which its assignment gives
// this ID. It does so also when ctx has ended, so that a folder that is there is known to be
// the workspace's.
func (r *Run) Make(ctx context.Context, id string) error {
	if r.place == nil {
		return errors.New("the job has no place to make a folder in")
	}
	return failure(r.place.Make(context.WithoutCancel(ctx), id))
}

// MakeCopy has the folder be an incomplete copy of a move, and makes it when it is not there; see
// Make.
func (r *Run) MakeCopy(ctx context.Context, move string, bytes int64, volumes map[string]string) error {
	if r.place == nil {
		return errors.New("the job has no place to make a folder in")
	}
	return failure(r.place.MakeCopy(context.WithoutCancel(ctx), move, bytes, volumes))
}

// named is a text for the job's console.
func (r *Run) named(text string) string {
	if r.place == nil {
		return text
	}
	return r.place.Named(text)
}

// Final runs step as the job's final step, the one whose effect the job's
// outcome must agree with, such as having the controller record what the job did. It
// first settles the job's time limits: a limit that already passed times the job
// out, and Final returns the timeout's error without running step. No limit
// counts from then on, however long step has to wait for its answer, so step's
// effect decides. A step that fails ends the job with its error.
func (r *Run) Final(step func() error) error {
	j := r.job
	now := j.manager.now()
	j.mu.Lock()
	j.settleLocked(now)
	if timedOut := j.timedOut; timedOut != nil {
		j.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrTimedOut, timedOut.Message)
	}
	limited := j.limit != nil
	j.final = true
	j.stopTimerLocked()
	j.deadline, j.limit = nil, nil
	if limited {
		// Who watches the job is not to wait for a deadline that is none any more.
		j.appendStateLocked(now)
	}
	j.mu.Unlock()
	return step()
}

// SetState records a nonterminal state, such as waiting-for-answers, with
// the current phase. Time limits pause while the job waits. Terminal states are set by the runner's return.
func (r *Run) SetState(state State) error {
	if state.Terminal() {
		return fmt.Errorf("state %s is terminal; return from the runner instead", state)
	}
	if state == WaitingForAnswers && r.place != nil {
		r.place.Rest()
	}
	r.job.mu.Lock()
	phase := r.job.phase
	r.job.mu.Unlock()
	r.job.setState(state, phase, false)
	return nil
}

// Emit appends an event of any type with an opaque JSON payload, for
// example an interview batch. The payload is compacted to one line, as an
// event stream data field requires. Invalid JSON is refused, and so is a
// payload that no message to the controller can carry, as
// agentprotocol.ErrTooLarge.
func (r *Run) Emit(eventType string, data json.RawMessage) error {
	compact, err := payload(data)
	if err != nil {
		return fmt.Errorf("event %s: %w", eventType, err)
	}
	now := r.job.manager.now()
	r.job.mu.Lock()
	defer r.job.mu.Unlock()
	r.job.appendLocked(now, eventType, compact)
	return nil
}

// payload is opaque JSON on one line, for an event.
func payload(data json.RawMessage) (json.RawMessage, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		return nil, err
	}
	if compact.Len() > agentprotocol.MaxValue {
		return nil, agentprotocol.ErrTooLarge
	}
	return compact.Bytes(), nil
}

// SetApply records the template apply outcome reported as the result
// event's apply member. The payload is opaque JSON, which is refused as Emit
// refuses it. A later call replaces an earlier one.
func (r *Run) SetApply(data json.RawMessage) error {
	compact, err := payload(data)
	if err != nil {
		return fmt.Errorf("apply result: %w", err)
	}
	r.job.mu.Lock()
	defer r.job.mu.Unlock()
	r.job.apply = compact
	return nil
}

// maxLogText is the most bytes of a line that one log event has. A longer line
// comes as several.
const maxLogText = 1 << 20

// Log returns a writer that appends each line written to it as a log
// event. A line ends at a newline, a carriage return, or both together,
// so each progress update a carriage return ends is an event of its own. A
// line longer than 1 MiB comes in parts, each an event.
// Every caller gets its own line buffer, so concurrent writers do not
// interleave within a line. prefix is added to each line.
func (r *Run) Log(prefix string) io.Writer {
	w := &lineWriter{run: r, prefix: prefix}
	r.mu.Lock()
	r.writers = append(r.writers, w)
	r.mu.Unlock()
	return w
}

// flush writes every unterminated line before the job ends.
func (r *Run) flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.writers {
		w.flush()
	}
}

type logData struct {
	Text string `json:"text"`
}

type lineWriter struct {
	run    *Run
	prefix string

	mu  sync.Mutex
	buf []byte
	// cr is set when the last line ended at a carriage return, so a
	// newline that follows it, in this write or the next, ends no line.
	// Every line end sets it again; until then the buffer starts with the
	// same bytes, so a stale cr finds no newline to remove.
	cr bool
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		if w.cr {
			w.buf = bytes.TrimPrefix(w.buf, []byte("\n"))
		}
		i := bytes.IndexAny(w.buf, "\r\n")
		if i > maxLogText || i < 0 && len(w.buf) > maxLogText {
			cut := maxLogText
			for cut > maxLogText-utf8.UTFMax && !utf8.RuneStart(w.buf[cut]) {
				cut--
			}
			w.cr = false
			w.event(w.buf[:cut])
			w.buf = w.buf[cut:]
			continue
		}
		if i < 0 {
			return len(p), nil
		}
		w.cr = w.buf[i] == '\r'
		w.event(w.buf[:i])
		w.buf = w.buf[i+1:]
	}
}

func (w *lineWriter) event(text []byte) {
	w.run.job.appendEvent(EventLog, logData{Text: w.run.named(w.prefix + string(text))})
}

func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.event(w.buf)
		w.buf = nil
	}
}
