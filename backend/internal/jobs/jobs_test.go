package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// waitEnded blocks until job publishes its result event.
func waitEnded(t *testing.T, job *Job) Snapshot {
	t.Helper()
	for {
		_, ended, changed := job.EventsAfter(0)
		if ended {
			return job.Snapshot()
		}
		<-changed
	}
}

// waitFor blocks until job has an event satisfying match.
func waitFor(t *testing.T, job *Job, match func(Event) bool) {
	t.Helper()
	var cursor int64
	for {
		events, ended, changed := job.EventsAfter(cursor)
		for _, e := range events {
			if match(e) {
				return
			}
			cursor = e.ID
		}
		if ended {
			t.Fatalf("job ended without the awaited event")
		}
		<-changed
	}
}

func eventText(t *testing.T, e Event) string {
	t.Helper()
	var d struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(e.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d.Text
}

func TestJobSucceedsWithOrderedEvents(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	job, err := m.Start("alpha", "start", func(_ context.Context, run *Run) error {
		run.Phase("build")
		fmt.Fprintln(run.Log(""), "built")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	snap := waitEnded(t, job)
	if snap.State != Succeeded || snap.Error != nil || snap.FinishedAt == nil {
		t.Fatalf("snapshot %+v", snap)
	}
	events, _, _ := job.EventsAfter(0)
	var kinds []string
	for i, e := range events {
		if e.ID != int64(i+1) {
			t.Fatalf("event %d has id %d", i, e.ID)
		}
		kinds = append(kinds, e.Type)
	}
	if got := strings.Join(kinds, ","); got != "state,state,log,result" {
		t.Fatalf("event types %s", got)
	}
	if snap.LastEventID != 4 {
		t.Fatalf("lastEventId %d", snap.LastEventID)
	}
	if string(events[3].Data) != `{"state":"succeeded","error":null}` {
		t.Fatalf("result %s", events[3].Data)
	}
}

// TestSameWorkspaceExclusion holds one job at its runner, proves a competing
// job for the same workspace is refused while another workspace completes,
// and that the slot is free once the held job ends.
func TestSameWorkspaceExclusion(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	release := make(chan struct{})
	held, err := m.Start("alpha", "rebuild", func(_ context.Context, run *Run) error {
		run.Phase("held")
		<-release
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, held, func(e Event) bool { return strings.Contains(string(e.Data), `"held"`) })

	_, err = m.Start("alpha", "stop", func(context.Context, *Run) error {
		t.Error("competing runner ran")
		return nil
	})
	var busy *BusyError
	if !errors.As(err, &busy) || busy.ActiveJobID != held.ID() || busy.Workspace != "alpha" {
		t.Fatalf("competing start: %v", err)
	}

	other, err := m.Start("beta", "stop", func(context.Context, *Run) error { return nil })
	if err != nil {
		t.Fatalf("other workspace refused: %v", err)
	}
	if snap := waitEnded(t, other); snap.State != Succeeded {
		t.Fatalf("other workspace %+v", snap)
	}
	if active, ok := m.Active("alpha"); !ok || active != held {
		t.Fatalf("held job lost its slot")
	}
	if snap := held.Snapshot(); snap.State != Running {
		t.Fatalf("held job state %s", snap.State)
	}

	close(release)
	waitEnded(t, held)
	next, err := m.Start("alpha", "start", func(context.Context, *Run) error { return nil })
	if err != nil {
		t.Fatalf("slot not released: %v", err)
	}
	waitEnded(t, next)
}

func TestFailureAndPanicReleaseTheWorkspace(t *testing.T) {
	cases := []struct {
		name   string
		runner Runner
		kind   string
		msg    string
	}{
		{"error", func(context.Context, *Run) error { return errors.New("boom") }, "operation-failed", "boom"},
		{"failure-kind", func(context.Context, *Run) error {
			return &Failure{Kind: "initialize-command-failed", Err: errors.New("exit status 3")}
		}, "initialize-command-failed", "exit status 3"},
		{"panic", func(context.Context, *Run) error { panic("bad state") }, "internal-error", "operation panicked: bad state"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(context.Background(), Options{})
			job, err := m.Start("alpha", "start", tc.runner)
			if err != nil {
				t.Fatal(err)
			}
			snap := waitEnded(t, job)
			if snap.State != Failed || snap.Error == nil || snap.Error.Kind != tc.kind || snap.Error.Message != tc.msg {
				t.Fatalf("snapshot %+v error %+v", snap, snap.Error)
			}
			if _, ok := m.Active("alpha"); ok {
				t.Fatal("failed job kept the workspace")
			}
			if _, err := m.Start("alpha", "start", func(context.Context, *Run) error { return nil }); err != nil {
				t.Fatalf("retry refused: %v", err)
			}
			m.Wait()
		})
	}
}

// TestResultImpliesReleased checks, for many jobs, that a client that has
// seen the result event can start the next job on the same workspace.
func TestResultImpliesReleased(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	for i := range 500 {
		job, err := m.Start("alpha", "start", func(context.Context, *Run) error { return nil })
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		waitEnded(t, job)
	}
}

func TestWaitingForAnswersHoldsTheSlot(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	release := make(chan struct{})
	job, _ := m.Start("alpha", "create", func(_ context.Context, run *Run) error {
		run.Phase("interview")
		if err := run.SetState(Succeeded); err == nil {
			t.Error("terminal SetState accepted")
		}
		if err := run.SetState(WaitingForAnswers); err != nil {
			t.Error(err)
		}
		<-release
		return nil
	})
	waitFor(t, job, func(e Event) bool { return strings.Contains(string(e.Data), `"waiting-for-answers"`) })
	snap := job.Snapshot()
	if snap.State != WaitingForAnswers || snap.Phase != "interview" {
		t.Fatalf("snapshot %+v", snap)
	}
	if _, err := m.Start("alpha", "stop", func(context.Context, *Run) error { return nil }); err == nil {
		t.Fatal("waiting job did not hold the workspace")
	}
	close(release)
	waitEnded(t, job)
}

func TestEmitCompactsAndRefusesInvalidJSON(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	job, _ := m.Start("alpha", "create", func(_ context.Context, run *Run) error {
		if err := run.Emit("interview", json.RawMessage("{\n  \"state\": \"questions\",\n  \"n\": 12345678901234567890\n}")); err != nil {
			return err
		}
		if err := run.Emit("interview", json.RawMessage("{not json")); err == nil {
			return errors.New("invalid payload accepted")
		}
		return nil
	})
	snap := waitEnded(t, job)
	if snap.State != Succeeded {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	events, _, _ := job.EventsAfter(1)
	if events[0].Type != "interview" || string(events[0].Data) != `{"state":"questions","n":12345678901234567890}` {
		t.Fatalf("event %s %s", events[0].Type, events[0].Data)
	}
}

func TestLogWriterSplitsLinesAndFlushesTheTail(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	job, _ := m.Start("alpha", "start", func(_ context.Context, run *Run) error {
		w := run.Log("[init] ")
		fmt.Fprint(w, "one\r\ntw")
		fmt.Fprint(w, "o\nunterminated")
		return nil
	})
	waitEnded(t, job)
	events, _, _ := job.EventsAfter(0)
	var lines []string
	for _, e := range events {
		if e.Type == EventLog {
			lines = append(lines, eventText(t, e))
		}
	}
	if got := strings.Join(lines, "|"); got != "[init] one|[init] two|[init] unterminated" {
		t.Fatalf("lines %q", got)
	}
	if events[len(events)-1].Type != EventResult {
		t.Fatal("tail written after the result")
	}
}

// TestLogWriterEndsALineAtACarriageReturn: progress that a carriage return
// ends is one event per update, and a carriage return and newline
// together end one line, also when split across writes.
func TestLogWriterEndsALineAtACarriageReturn(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	job, _ := m.Start("alpha", "start", func(_ context.Context, run *Run) error {
		w := run.Log("backup: ")
		fmt.Fprint(w, "remote: 10%\rremote: 20%\r")
		fmt.Fprint(w, "\nremote: done\r\n\nnext\r")
		fmt.Fprint(w, "last\n\nend\n")
		return nil
	})
	waitEnded(t, job)
	events, _, _ := job.EventsAfter(0)
	var lines []string
	for _, e := range events {
		if e.Type == EventLog {
			lines = append(lines, eventText(t, e))
		}
	}
	want := "backup: remote: 10%|backup: remote: 20%|backup: remote: done|backup: |backup: next|backup: last|backup: |backup: end"
	if got := strings.Join(lines, "|"); got != want {
		t.Fatalf("lines %q", got)
	}
}

func TestEventsAfterReplaysFromCursor(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	job, _ := m.Start("alpha", "start", func(_ context.Context, run *Run) error {
		fmt.Fprintln(run.Log(""), "a")
		fmt.Fprintln(run.Log(""), "b")
		return nil
	})
	waitEnded(t, job)
	events, ended, _ := job.EventsAfter(2)
	if !ended || len(events) != 2 || events[0].ID != 3 || eventText(t, events[0]) != "b" {
		t.Fatalf("replay %+v", events)
	}
	if events, _, _ := job.EventsAfter(99); len(events) != 0 {
		t.Fatalf("cursor past end returned %d events", len(events))
	}
}

func TestRunnerUsesManagerContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	m := NewManager(ctx, Options{})
	job, _ := m.Start("alpha", "start", func(ctx context.Context, _ *Run) error {
		<-ctx.Done()
		return ctx.Err()
	})
	cancel()
	if snap := waitEnded(t, job); snap.State != Failed {
		t.Fatalf("%+v", snap)
	}
}

func TestListNewestFirst(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	var tick atomic.Int64
	m.now = func() time.Time { return time.Unix(tick.Add(1), 0) }
	a, _ := m.Start("alpha", "start", func(context.Context, *Run) error { return nil })
	b, _ := m.Start("beta", "start", func(context.Context, *Run) error { return nil })
	m.Wait()
	list := m.List()
	if len(list) != 2 || list[0].JobID != b.ID() || list[1].JobID != a.ID() {
		t.Fatalf("list %+v", list)
	}
	if _, ok := m.Get(a.ID()); !ok {
		t.Fatal("get")
	}
	if _, ok := m.Get("unknown"); ok {
		t.Fatal("unknown id found")
	}
}

func TestEndedRunnerEndsTheJobAndReleasesTheWorkspace(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	job, err := m.Start("alpha", "create", func(context.Context, *Run) error {
		return fmt.Errorf("flow stop: %w", ErrEnded)
	})
	if err != nil {
		t.Fatal(err)
	}
	snap := waitEnded(t, job)
	if snap.State != Ended || snap.Error != nil || snap.FinishedAt == nil {
		t.Fatalf("snapshot %+v error %+v", snap, snap.Error)
	}
	events, _, _ := job.EventsAfter(0)
	if last := events[len(events)-1]; last.Type != EventResult || string(last.Data) != `{"state":"ended","error":null}` {
		t.Fatalf("result %s %s", last.Type, last.Data)
	}
	if _, err := m.Start("alpha", "start", func(context.Context, *Run) error { return nil }); err != nil {
		t.Fatalf("ended job kept the workspace: %v", err)
	}
	m.Wait()
}

func TestResultCarriesTheApplyOutcomeText(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	var id string
	job, _ := m.Start("alpha", "upgrade", func(_ context.Context, run *Run) error {
		id = run.JobID()
		if err := run.SetApply(json.RawMessage("{not json")); err == nil {
			return errors.New("invalid apply accepted")
		}
		if err := run.SetApply(json.RawMessage(`{"outcome":"planned"}`)); err != nil {
			return err
		}
		return run.SetApply(json.RawMessage("{\n \"outcome\": \"conflicted\", \"n\": 1e2, \"path\": \"a<b>&c\"\n}"))
	})
	waitEnded(t, job)
	if id != job.ID() {
		t.Fatalf("run job id %q, job id %q", id, job.ID())
	}
	events, _, _ := job.EventsAfter(0)
	want := `{"state":"succeeded","error":null,"apply":{"outcome":"conflicted","n":1e2,"path":"a<b>&c"}}`
	if last := events[len(events)-1]; string(last.Data) != want {
		t.Fatalf("result %s\nwant   %s", last.Data, want)
	}
}

func TestFailedResultKeepsTheApplyOutcome(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	job, _ := m.Start("alpha", "upgrade", func(_ context.Context, run *Run) error {
		if err := run.SetApply(json.RawMessage(`{"outcome":"conflicted"}`)); err != nil {
			return err
		}
		return &Failure{Kind: "merge-conflicted", Err: errors.New("conflicts")}
	})
	waitEnded(t, job)
	events, _, _ := job.EventsAfter(0)
	want := `{"state":"failed","error":{"kind":"merge-conflicted","message":"conflicts"},"apply":{"outcome":"conflicted"}}`
	if last := events[len(events)-1]; string(last.Data) != want {
		t.Fatalf("result %s", last.Data)
	}
}

// TestAnEventHasTheTimeItHappened checks the times of a job's start, its lines
// and its end, which the controller takes a job's times from.
func TestAnEventHasTheTimeItHappened(t *testing.T) {
	clock := newFakeClock()
	m := limitedManager(context.Background(), clock, Options{})
	start := clock.Now()
	job, err := m.Start("alpha", "start", func(_ context.Context, run *Run) error {
		clock.Pass(time.Minute)
		run.Phase("build")
		clock.Pass(time.Minute)
		_, _ = run.Log("").Write([]byte("line\n"))
		clock.Pass(time.Minute)
		if err := run.Emit("interview", json.RawMessage(`{}`)); err != nil {
			t.Error(err)
		}
		clock.Pass(time.Minute)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	snap := waitEnded(t, job)
	events, _, _ := job.EventsAfter(0)
	for i, e := range events {
		if want := start.Add(time.Duration(i) * time.Minute); !e.At.Equal(want) {
			t.Errorf("event %d (%s) at %v, not %v", e.ID, e.Type, e.At, want)
		}
	}
	if !events[0].At.Equal(snap.CreatedAt) || !events[len(events)-1].At.Equal(*snap.FinishedAt) {
		t.Errorf("the job is from %v to %v", snap.CreatedAt, snap.FinishedAt)
	}
}

// TestAPayloadFitsAMessageToTheController checks that a payload no message can
// carry is refused, as an event and as the result's apply, so that the job fails
// here and the controller learns of it.
func TestAPayloadFitsAMessageToTheController(t *testing.T) {
	larger := json.RawMessage(`"` + strings.Repeat("x", agentprotocol.MaxValue-1) + `"`)
	for name, add := range map[string]func(*Run) error{
		"an event":  func(run *Run) error { return run.Emit("interview", larger) },
		"the apply": func(run *Run) error { return run.SetApply(larger) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := NewManager(context.Background(), Options{})
			job, _ := m.Start("alpha", "create", func(_ context.Context, run *Run) error { return add(run) })
			if snap := waitEnded(t, job); snap.State != Failed || !strings.Contains(snap.Error.Message, agentprotocol.ErrTooLarge.Error()) || snap.LastEventID != 2 {
				t.Errorf("%+v %+v", snap, snap.Error)
			}
		})
	}
}

// TestALongLineComesInParts checks that a line of any length is one the
// controller gets, whole and in order.
func TestALongLineComesInParts(t *testing.T) {
	t.Parallel()
	m := NewManager(context.Background(), Options{})
	long := strings.Repeat("é", 2<<20)
	job, _ := m.Start("alpha", "rebuild", func(_ context.Context, run *Run) error {
		w := run.Log("> ")
		_, _ = w.Write([]byte("before\r\nx" + long))
		_, _ = w.Write([]byte("\nafter\n"))
		return nil
	})
	waitEnded(t, job)
	events, _, _ := job.EventsAfter(0)
	var lines []string
	for _, e := range events {
		if e.Type != EventLog {
			continue
		}
		var line logData
		if err := json.Unmarshal(e.Data, &line); err != nil {
			t.Fatal(err)
		}
		text, ok := strings.CutPrefix(line.Text, "> ")
		if !ok || len(text) > 1<<20 {
			t.Fatalf("a line of %d bytes starts %q", len(text), line.Text[:min(len(line.Text), 10)])
		}
		lines = append(lines, text)
	}
	if n := len(lines); n < 3 || lines[0] != "before" || lines[n-1] != "after" || strings.Join(lines[1:n-1], "") != "x"+long {
		t.Fatalf("%d lines", len(lines))
	}
}

// TestWatchSeesEachJobThatAllHas checks what the agent sends a session's events
// by: a job is in All before Watch's function hears of it.
func TestWatchSeesEachJobThatAllHas(t *testing.T) {
	m := NewManager(context.Background(), Options{})
	var seen []string
	m.Watch(func(job *Job) {
		if all := m.All(); all[len(all)-1] != job || job.Snapshot().LastEventID != 1 {
			t.Errorf("%s is not listed yet, or has no first event", job.ID())
		}
		seen = append(seen, job.ID())
	}, nil)
	id := strings.Repeat("0", 32)
	job, err := m.StartAs(id, "alpha", "start", func(context.Context, *Run) error { return nil })
	if err != nil || job.ID() != id {
		t.Fatalf("%v %v", job, err)
	}
	other, err := m.Start("beta", "commit", func(context.Context, *Run) error { return nil })
	if err != nil || !slices.Equal(seen, []string{id, other.ID()}) {
		t.Fatalf("%v, %v", seen, err)
	}
	m.Wait()
}

// TestAJobRestsOnWhatItsCallerFound starts jobs with a count of the workspace's jobs
// that ended from before and after another one did.
func TestAJobRestsOnWhatItsCallerFound(t *testing.T) {
	m := NewManager(t.Context(), Options{})
	nothing := func(context.Context, *Run) error { return nil }
	release := make(chan struct{})
	before := m.Ended("alpha")
	first, err := m.StartAfter(before, "first", "alpha", "stop", func(context.Context, *Run) error { <-release; return nil })
	if err != nil {
		t.Fatal(err)
	}
	var busy *BusyError
	if _, err := m.StartAfter(before, "second", "alpha", "stop", nothing); !errors.As(err, &busy) || busy.ActiveJobID != "first" {
		t.Errorf("beside the first: %v", err)
	}
	close(release)
	<-first.Done()
	if _, err := m.StartAfter(before, "second", "alpha", "stop", nothing); !errors.Is(err, ErrMoved) {
		t.Errorf("after the first ended: %v", err)
	}
	if _, ok := m.Get("second"); ok {
		t.Error("the second job is there")
	}
	if _, err := m.StartAfter(m.Ended("beta"), "other", "beta", "stop", nothing); err != nil {
		t.Errorf("on another workspace: %v", err)
	}
	if _, err := m.StartAfter(m.Ended("alpha"), "second", "alpha", "stop", nothing); err != nil {
		t.Errorf("once looked again: %v", err)
	}
	m.Wait()
}

// TestAFreeSlotIsTaken has others wait for a workspace's slot while the job that has it
// ends. Each is refused as busy until it has the slot, and for no other reason.
func TestAFreeSlotIsTaken(t *testing.T) {
	m := NewManager(t.Context(), Options{})
	for i := range 500 {
		release := make(chan struct{})
		if _, err := m.Start("alpha", "stop", func(context.Context, *Run) error { <-release; return nil }); err != nil {
			t.Fatal(err)
		}
		got := make(chan error, 4)
		for range cap(got) {
			go func() {
				for {
					_, err := m.Start("alpha", "commit", func(context.Context, *Run) error { return nil })
					var busy *BusyError
					if !errors.As(err, &busy) {
						got <- err
						return
					}
				}
			}()
		}
		close(release)
		for range cap(got) {
			if err := <-got; err != nil {
				t.Fatalf("job %d: %v", i, err)
			}
		}
		m.Wait()
	}
}

// TestAJobThatIsStoppedSaysWhenItHasEnded stops the job of a workspace. Whoever does so hears when
// the runner has returned and the slot is free, and the job fails with the reason that was given,
// unless it had done its work by then. A job of another operation or workspace goes on.
func TestAJobThatIsStoppedSaysWhenItHasEnded(t *testing.T) {
	why := Error{Kind: "name-taken", Message: "another host has the name"}
	for name, tt := range map[string]struct {
		returns func(ctx context.Context) error
		state   State
		error   *Error
	}{
		"it fails for the end of its context":  {func(ctx context.Context) error { return context.Cause(ctx) }, Failed, &why},
		"it ends as one that nobody waits for": {func(context.Context) error { return ErrEnded }, Failed, &why},
		"it had done its work":                 {func(context.Context) error { return nil }, Succeeded, nil},
	} {
		t.Run(name, func(t *testing.T) {
			m := NewManager(t.Context(), Options{})
			if m.Stop("alpha", "commit", why) != nil {
				t.Error("there is a job to stop")
			}
			began, returned := make(chan struct{}), false
			job, err := m.Start("alpha", "commit", func(ctx context.Context, _ *Run) error {
				close(began)
				<-ctx.Done()
				returned = true
				return tt.returns(ctx)
			})
			if err != nil {
				t.Fatal(err)
			}
			other, err := m.Start("beta", "commit", func(ctx context.Context, _ *Run) error { <-ctx.Done(); return ctx.Err() })
			if err != nil {
				t.Fatal(err)
			}
			<-began
			if m.Stop("alpha", "remove-copy", why) != nil || job.Snapshot().State != Running {
				t.Error("a job of another operation is stopped")
			}
			<-m.Stop("alpha", "commit", why)
			snap := job.Snapshot()
			if !returned || snap.State != tt.state || (snap.Error == nil) != (tt.error == nil) || snap.Error != nil && *snap.Error != *tt.error {
				t.Errorf("returned %t, and the job is %+v, %+v", returned, snap, snap.Error)
			}
			if _, busy := m.Active("alpha"); busy {
				t.Error("the workspace is busy")
			}
			if state := other.Snapshot().State; state != Running {
				t.Errorf("the job of another workspace is %s", state)
			}
		})
	}
}

// TestAJobThatIsStoppedDoesNotTimeOut has a time limit pass while a job that was stopped ends, and
// one that has timed out be stopped. Each says what came first.
func TestAJobThatIsStoppedDoesNotTimeOut(t *testing.T) {
	why := Error{Kind: "name-taken", Message: "another host has the name"}
	for name, stopsFirst := range map[string]bool{"stopped before": true, "stopped after": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := NewManager(t.Context(), Options{Limits: Limits{Phases: map[string]time.Duration{"backup": time.Minute}}})
				job, err := m.Start("alpha", "commit", func(ctx context.Context, run *Run) error {
					_ = run.Phase("backup")
					<-ctx.Done()
					time.Sleep(2 * time.Minute)
					return ctx.Err()
				})
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if !stopsFirst {
					time.Sleep(90 * time.Second)
				}
				<-m.Stop("alpha", "commit", why)
				want := KindTimedOut
				if stopsFirst {
					want = why.Kind
				}
				if snap := job.Snapshot(); snap.State != Failed || snap.Error.Kind != want {
					t.Errorf("the job is %+v, %+v, not %s", snap, snap.Error, want)
				}
			})
		})
	}
}
