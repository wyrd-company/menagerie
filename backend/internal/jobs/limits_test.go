package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock is a manual clock with timers that fire when Advance passes
// their due time.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
	// lateStop makes Stop too late to stop a timer, as when a real timer
	// has fired and its call waits for the job's lock.
	lateStop bool
	// onNow, when set, runs once at the next Now, before it reads the
	// clock, so a test can run timers inside a window the code opens.
	onNow func()
}

type fakeTimer struct {
	clock   *fakeClock
	at      time.Time
	f       func()
	stopped bool
}

func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := !t.stopped
	if !t.clock.lateStop {
		t.stopped = true
	}
	return was
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	hook := c.onNow
	c.onNow = nil
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Pass moves the clock by d without running timers, as when due timers
// have fired but their calls have not run yet. Advance(0) runs them.
func (c *fakeClock) Pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// SetOnNow sets onNow.
func (c *fakeClock) SetOnNow(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onNow = f
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clock: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

// Advance moves the clock by d and runs, in due order, every timer that
// is due, including timers armed by the ones it runs.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var next *fakeTimer
		for _, t := range c.timers {
			if !t.stopped && !t.at.After(target) && (next == nil || t.at.Before(next.at)) {
				next = t
			}
		}
		if next == nil {
			c.now = target
			c.mu.Unlock()
			return
		}
		next.stopped = true
		if next.at.After(c.now) {
			c.now = next.at
		}
		c.mu.Unlock()
		next.f()
	}
}

func limitedManager(ctx context.Context, clock *fakeClock, opts Options) *Manager {
	opts.Now, opts.AfterFunc = clock.Now, clock.AfterFunc
	return NewManager(ctx, opts)
}

// steps lets a test drive a runner: the runner calls serve, which runs on
// the runner's goroutine each step the test sends with do, until ctx ends.
type steps chan func(*Run)

func (s steps) serve(ctx context.Context, run *Run) error {
	for {
		select {
		case f := <-s:
			f(run)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// do runs f on the runner's goroutine and waits for it.
func (s steps) do(f func(*Run)) {
	done := make(chan struct{})
	s <- func(r *Run) { f(r); close(done) }
	<-done
}

// awaitEnd is waitEnded with a bound, so a job that a limit fails to end
// fails the test instead of hanging it.
func awaitEnd(t *testing.T, job *Job) Snapshot {
	t.Helper()
	ended := make(chan Snapshot, 1)
	go func() {
		for {
			_, done, changed := job.EventsAfter(0)
			if done {
				ended <- job.Snapshot()
				return
			}
			<-changed
		}
	}()
	select {
	case snap := <-ended:
		return snap
	case <-time.After(10 * time.Second):
		t.Fatalf("job %s did not end: %+v", job.ID(), job.Snapshot())
		return Snapshot{}
	}
}

func waitPhase(t *testing.T, job *Job, phase string) {
	t.Helper()
	waitFor(t, job, func(e Event) bool {
		return e.Type == EventState && strings.Contains(string(e.Data), `"phase":"`+phase+`"`)
	})
}

func TestPhaseLimitCancelsTheJobAndFreesTheWorkspace(t *testing.T) {
	clock := newFakeClock()
	m := limitedManager(context.Background(), clock, Options{Limits: Limits{Default: 2 * time.Hour, Phases: map[string]time.Duration{"build": 45 * time.Minute}}})
	var cause error
	job, err := m.Start("alpha", "rebuild", func(ctx context.Context, run *Run) error {
		run.Phase("build")
		<-ctx.Done()
		cause = context.Cause(ctx)
		return ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	waitPhase(t, job, "build")
	start := clock.Now()
	snap := job.Snapshot()
	if snap.Deadline == nil || !snap.Deadline.Equal(start.Add(45*time.Minute)) || *snap.Limit != (Limit{Seconds: 2700, Scope: ScopePhase}) {
		t.Fatalf("deadline %v limit %+v", snap.Deadline, snap.Limit)
	}
	clock.Advance(44 * time.Minute)
	if s := job.Snapshot(); s.State != Running {
		t.Fatalf("ended before its limit: %+v", s)
	}
	clock.Advance(time.Minute)
	snap = awaitEnd(t, job)
	want := Error{Kind: KindTimedOut, Message: "the build phase passed its 45m limit"}
	if snap.State != Failed || snap.Error == nil || *snap.Error != want {
		t.Fatalf("snapshot %+v error %+v", snap, snap.Error)
	}
	if snap.Deadline != nil || snap.Limit != nil {
		t.Fatalf("ended job keeps deadline %v limit %+v", snap.Deadline, snap.Limit)
	}
	if !errors.Is(cause, ErrTimedOut) {
		t.Fatalf("cause %v", cause)
	}
	events, _, _ := job.EventsAfter(0)
	var logged bool
	for _, e := range events {
		logged = logged || e.Type == EventLog && eventText(t, e) == want.Message+"; cancelling the job"
	}
	if !logged {
		t.Fatal("no log line at the cancel")
	}
	next, err := m.Start("alpha", "start", func(context.Context, *Run) error { return nil })
	if err != nil {
		t.Fatalf("workspace not freed: %v", err)
	}
	awaitEnd(t, next)
}

func TestJobLimitNamesThePhaseAndFollowsTheOperation(t *testing.T) {
	clock := newFakeClock()
	m := limitedManager(context.Background(), clock, Options{Limits: Limits{
		Default:    2 * time.Hour,
		Operations: map[string]time.Duration{"rebuild": time.Hour},
	}})
	hang := func(ctx context.Context, run *Run) error {
		run.Phase("build")
		<-ctx.Done()
		return nil
	}
	start, _ := m.Start("beta", "start", hang)
	rebuild, _ := m.Start("alpha", "rebuild", hang)
	waitPhase(t, start, "build")
	waitPhase(t, rebuild, "build")
	if l := start.Snapshot().Limit; l == nil || *l != (Limit{Seconds: 7200, Scope: ScopeJob}) {
		t.Fatalf("start limit %+v", l)
	}
	clock.Advance(time.Hour)
	snap := awaitEnd(t, rebuild)
	if snap.Error == nil || snap.Error.Kind != KindTimedOut || snap.Error.Message != "the job passed its 1h limit in the build phase" {
		t.Fatalf("rebuild %+v %+v", snap, snap.Error)
	}
	if s := start.Snapshot(); s.State != Running {
		t.Fatalf("start ended with the rebuild limit: %+v", s)
	}
	clock.Advance(time.Hour)
	if snap := awaitEnd(t, start); snap.Error == nil || snap.Error.Message != "the job passed its 2h limit in the build phase" {
		t.Fatalf("start %+v %+v", snap, snap.Error)
	}
}

// TestWaitingPausesEveryLimit proves the rule that a limit times
// Menagerie's work and never the manager answering an interview.
func TestWaitingPausesEveryLimit(t *testing.T) {
	clock := newFakeClock()
	m := limitedManager(context.Background(), clock, Options{
		Limits: Limits{Default: 10 * time.Minute, Phases: map[string]time.Duration{"interview": 8 * time.Minute}},
	})
	steps := make(steps)
	job, _ := m.Start("alpha", "create", steps.serve)
	steps.do(func(run *Run) { run.Phase("interview") })
	clock.Advance(4 * time.Minute)
	setState := func(s State) {
		t.Helper()
		steps.do(func(run *Run) {
			if err := run.SetState(s); err != nil {
				t.Error(err)
			}
		})
	}
	setState(WaitingForAnswers)
	snap := job.Snapshot()
	if snap.Deadline != nil || snap.Limit == nil || *snap.Limit != (Limit{Seconds: 480, Scope: ScopePhase}) {
		t.Fatalf("waiting deadline %v limit %+v", snap.Deadline, snap.Limit)
	}
	clock.Advance(24 * time.Hour)
	if s := job.Snapshot(); s.State != WaitingForAnswers {
		t.Fatalf("waiting job ended: %+v %+v", s, s.Error)
	}
	// The answer resumes the interview phase: its limit starts again, the
	// job limit keeps the four minutes already run.
	steps.do(func(run *Run) { run.Phase("interview") })
	if s := job.Snapshot(); s.Deadline == nil || !s.Deadline.Equal(clock.Now().Add(6*time.Minute)) {
		t.Fatalf("resumed deadline %v", s.Deadline)
	}
	clock.Advance(5 * time.Minute)
	if s := job.Snapshot(); s.State != Running {
		t.Fatalf("ended after nine running minutes: %+v %+v", s, s.Error)
	}
	clock.Advance(time.Minute)
	snap = awaitEnd(t, job)
	if snap.Error == nil || snap.Error.Message != "the job passed its 10m limit in the interview phase" {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
}

func TestPhaseLimitCountsFromEachEntry(t *testing.T) {
	clock := newFakeClock()
	m := limitedManager(context.Background(), clock, Options{Limits: Limits{Phases: map[string]time.Duration{"interview": 10 * time.Minute}}})
	steps := make(steps)
	job, _ := m.Start("alpha", "upgrade", steps.serve)
	enter := func() { steps.do(func(run *Run) { run.Phase("interview") }) }
	enter()
	clock.Advance(9 * time.Minute)
	enter()
	clock.Advance(9 * time.Minute)
	if s := job.Snapshot(); s.State != Running {
		t.Fatalf("phase limit not restarted: %+v %+v", s, s.Error)
	}
	clock.Advance(time.Minute)
	if snap := awaitEnd(t, job); snap.Error == nil || snap.Error.Message != "the interview phase passed its 10m limit" {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
}

// TestTimedOutRunnerHoldsTheSlotUntilItReturns covers a runner that ignores
// its cancelled context: the job stays unfinished and the workspace busy
// until it returns, and its success is still reported as timed-out.
// TestALateTickChangesNothing lets every superseded timer fire: each
// rereads the clock, and none cancels the job twice.
func TestALateTickChangesNothing(t *testing.T) {
	clock := newFakeClock()
	clock.lateStop = true
	m := limitedManager(context.Background(), clock, Options{Limits: Limits{Phases: map[string]time.Duration{"build": 10 * time.Minute}}})
	steps := make(steps)
	job, _ := m.Start("alpha", "start", steps.serve)
	steps.do(func(run *Run) { run.Phase("build") })
	clock.Advance(5 * time.Minute)
	steps.do(func(run *Run) { run.Phase("build") })
	clock.Advance(5 * time.Minute)
	if s := job.Snapshot(); s.State != Running {
		t.Fatalf("a superseded timer ended the job: %+v %+v", s, s.Error)
	}
	clock.Advance(5 * time.Minute)
	awaitEnd(t, job)
	events, _, _ := job.EventsAfter(0)
	cancels := 0
	for _, e := range events {
		if e.Type == EventLog {
			cancels++
		}
	}
	if cancels != 1 {
		t.Fatalf("%d cancel lines", cancels)
	}
}

// TestATimeoutAtTheEndWins fires the limit inside finish's window, after
// the runner has returned success and before the outcome is chosen, and
// then with the limit's timer not yet run at all. Both end timed-out.
func TestATimeoutAtTheEndWins(t *testing.T) {
	for name, fire := range map[string]bool{"timer runs in the window": true, "timer not yet run": false} {
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			m := limitedManager(context.Background(), clock, Options{Limits: Limits{Phases: map[string]time.Duration{"build": time.Minute}}})
			job, _ := m.Start("alpha", "start", func(_ context.Context, run *Run) error {
				run.Phase("build")
				clock.Pass(2 * time.Minute)
				if fire {
					clock.SetOnNow(func() { clock.Advance(0) })
				}
				return nil
			})
			snap := awaitEnd(t, job)
			if snap.State != Failed || snap.Error == nil || snap.Error.Message != "the build phase passed its 1m limit" {
				t.Fatalf("%+v %+v", snap, snap.Error)
			}
		})
	}
}

// TestAPassedLimitSurvivesTheChange changes the phase, or starts waiting,
// after a limit has passed but before its timer runs. The change does not
// erase the limit: the job times out on it.
func TestAPassedLimitSurvivesTheChange(t *testing.T) {
	cases := map[string]struct {
		limits Limits
		change func(*Run)
		want   string
	}{
		"phase change": {
			Limits{Phases: map[string]time.Duration{"build": time.Minute}},
			func(run *Run) { run.Phase("up") },
			"the build phase passed its 1m limit",
		},
		"waiting": {
			Limits{Phases: map[string]time.Duration{"interview": time.Minute}},
			func(run *Run) { _ = run.SetState(WaitingForAnswers) },
			"the interview phase passed its 1m limit",
		},
		"job limit at a phase change": {
			Limits{Default: time.Minute},
			func(run *Run) { run.Phase("up") },
			"the job passed its 1m limit in the build phase",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			clock.lateStop = true
			m := limitedManager(context.Background(), clock, Options{Limits: tc.limits})
			steps := make(steps)
			job, _ := m.Start("alpha", "create", steps.serve)
			first := "build"
			if name == "waiting" {
				first = "interview"
			}
			steps.do(func(run *Run) { run.Phase(first) })
			clock.Pass(2 * time.Minute)
			steps.do(tc.change)
			clock.Advance(0)
			snap := awaitEnd(t, job)
			if snap.Error == nil || snap.Error.Kind != KindTimedOut || snap.Error.Message != tc.want {
				t.Fatalf("%+v %+v", snap, snap.Error)
			}
		})
	}
}

func TestTimedOutRunnerHoldsTheSlotUntilItReturns(t *testing.T) {
	clock := newFakeClock()
	m := limitedManager(context.Background(), clock, Options{Limits: Limits{Default: time.Minute}})
	release := make(chan struct{})
	job, _ := m.Start("alpha", "start", func(_ context.Context, run *Run) error {
		run.Phase("up")
		<-release
		return nil
	})
	waitPhase(t, job, "up")
	clock.Advance(time.Minute)
	waitFor(t, job, func(e Event) bool { return e.Type == EventLog })
	if s := job.Snapshot(); s.State.Terminal() {
		t.Fatalf("job ended before its runner returned: %+v", s)
	}
	var busy *BusyError
	if _, err := m.Start("alpha", "stop", func(context.Context, *Run) error { return nil }); !errors.As(err, &busy) {
		t.Fatalf("second job beside an abandoned runner: %v", err)
	}
	close(release)
	if snap := awaitEnd(t, job); snap.State != Failed || snap.Error.Kind != KindTimedOut || snap.Error.Message != "the job passed its 1m limit in the up phase" {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
}

func TestShutdownIsNotATimeout(t *testing.T) {
	clock := newFakeClock()
	ctx, cancel := context.WithCancel(context.Background())
	m := limitedManager(ctx, clock, Options{Limits: Limits{Default: time.Minute}})
	release := make(chan struct{})
	job, _ := m.Start("alpha", "start", func(ctx context.Context, run *Run) error {
		run.Phase("up")
		<-release
		return ctx.Err()
	})
	waitPhase(t, job, "up")
	cancel()
	clock.Advance(time.Hour)
	close(release)
	if snap := awaitEnd(t, job); snap.State != Failed || snap.Error.Kind != "operation-failed" {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
}

func TestNoLimitMeansNoDeadline(t *testing.T) {
	clock := newFakeClock()
	m := limitedManager(context.Background(), clock, Options{})
	release := make(chan struct{})
	job, _ := m.Start("alpha", "start", func(_ context.Context, run *Run) error {
		run.Phase("build")
		<-release
		return nil
	})
	waitPhase(t, job, "build")
	clock.Advance(1000 * time.Hour)
	if s := job.Snapshot(); s.State != Running || s.Deadline != nil || s.Limit != nil {
		t.Fatalf("%+v", s)
	}
	events, _, _ := job.EventsAfter(1)
	if string(events[0].Data) != `{"state":"running","phase":"build","deadline":null,"limit":null}` {
		t.Fatalf("state event %s", events[0].Data)
	}
	close(release)
	awaitEnd(t, job)
}

func TestFormatLimit(t *testing.T) {
	for d, want := range map[time.Duration]string{
		2 * time.Hour:                       "2h",
		45 * time.Minute:                    "45m",
		90 * time.Minute:                    "1h30m",
		time.Hour + 30*time.Second:          "1h30s",
		10 * time.Second:                    "10s",
		100 * time.Millisecond:              "100ms",
		time.Minute + 1500*time.Millisecond: "1m1.5s",
	} {
		if got := FormatLimit(d); got != want {
			t.Errorf("FormatLimit(%v) = %q, want %q", d, got, want)
		}
	}
}

// TestPhasesAreThePublishedPhases checks that Phases names exactly the
// phases the operations publish, so a phase limit can name each of them.
func TestPhasesAreThePublishedPhases(t *testing.T) {
	published := map[string]bool{}
	call := regexp.MustCompile(`\.Phase\("([a-z-]+)"\)`)
	for _, dir := range []string{"../devcontainer", "../workflows", "../provisioning"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range call.FindAllStringSubmatch(string(src), -1) {
				published[m[1]] = true
			}
		}
	}
	var got []string
	for p := range published {
		got = append(got, p)
	}
	sort.Strings(got)
	want := slices.Clone(Phases)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("published phases %v, Phases %v", got, want)
	}
}

// A final step's effect and the job's outcome agree: a limit that passed
// before the step times the job out and the step never runs; one that
// passes while the step runs, or before the runner returns, times nothing out.
func TestAFinalStepDecidesTheOutcome(t *testing.T) {
	for _, c := range []struct {
		name      string
		before    time.Duration
		wantRan   bool
		wantState State
		fires     bool
	}{
		{"limit passed before", 20 * time.Minute, false, Failed, false},
		{"limit passes during", 0, true, Succeeded, false},
		{"limit fires as the step succeeds", 0, true, Succeeded, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			clock := newFakeClock()
			m := limitedManager(context.Background(), clock, Options{Limits: Limits{Default: 10 * time.Minute}})
			ran := false
			job, err := m.Start("alpha", "move-backup", func(ctx context.Context, run *Run) error {
				run.Phase("switch")
				// Pass moves the clock and runs no timer, so the limit is first
				// seen when the job next settles.
				clock.Pass(c.before)
				if err := run.Final(func() error {
					ran = true
					if c.fires {
						// The limit's timer runs and cancels the context, but the
						// step has made its effect and succeeds.
						clock.Advance(20 * time.Minute)
					} else {
						clock.Pass(20 * time.Minute)
					}
					return nil
				}); err != nil {
					return err
				}
				clock.Pass(time.Hour)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			snap := awaitEnd(t, job)
			if ran != c.wantRan || snap.State != c.wantState {
				t.Fatalf("ran %v, %+v %+v", ran, snap, snap.Error)
			}
			if c.wantState == Failed && (snap.Error == nil || snap.Error.Kind != KindTimedOut) {
				t.Fatalf("%+v", snap.Error)
			}
		})
	}
}

// No limit counts while a final step waits for its answer: the step decides the
// outcome, whenever it comes. The job shows no deadline meanwhile.
func TestAFinalStepThatWaitsOutlivesTheLimit(t *testing.T) {
	refused := errors.New("the controller refused it")
	for answer, want := range map[error]State{nil: Succeeded, refused: Failed} {
		clock := newFakeClock()
		m := limitedManager(context.Background(), clock, Options{Limits: Limits{Default: 10 * time.Minute, Phases: map[string]time.Duration{"switch": time.Minute}}})
		waiting, answered := make(chan struct{}), make(chan struct{})
		job, err := m.Start("alpha", "move-backup", func(ctx context.Context, run *Run) error {
			run.Phase("switch")
			return run.Final(func() error {
				close(waiting)
				select {
				case <-answered:
					return answer
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		<-waiting
		if snap := job.Snapshot(); snap.Deadline != nil || snap.Limit != nil {
			t.Errorf("the job waits with the deadline %v of %+v", snap.Deadline, snap.Limit)
		}
		var last StateData
		events, _, _ := job.EventsAfter(0)
		if err := json.Unmarshal(events[len(events)-1].Data, &last); err != nil || last.Deadline != nil || last.Phase != "switch" {
			t.Errorf("who watches the job was told %+v, %v", last, err)
		}
		clock.Advance(20 * time.Minute)
		close(answered)
		if snap := awaitEnd(t, job); snap.State != want || snap.Error != nil && snap.Error.Message != refused.Error() {
			t.Fatalf("answered %v: %+v %+v", answer, snap, snap.Error)
		}
	}
}

// A job keeps its workspace's slot until what is called at its end returned, and how it
// ends is decided before that.
func TestAJobKeepsItsSlotWhileItsEndIsReported(t *testing.T) {
	clock := newFakeClock()
	m := limitedManager(context.Background(), clock, Options{Limits: Limits{Default: 10 * time.Minute}})
	ending, reported := make(chan string), make(chan struct{})
	m.Watch(func(*Job) {}, func(workspace string) {
		ending <- workspace
		<-reported
	})
	job, err := m.Start("alpha", "start", func(context.Context, *Run) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got := <-ending; got != "alpha" {
		t.Fatalf("the end of a job on %s", got)
	}
	clock.Advance(20 * time.Minute)
	var busy *BusyError
	if _, err := m.Start("alpha", "stop", func(context.Context, *Run) error { return nil }); !errors.As(err, &busy) || m.Ended("alpha") != 0 || job.Snapshot().State != Running {
		t.Fatalf("while the end is reported: %v, %d ended, %+v", err, m.Ended("alpha"), job.Snapshot())
	}
	close(reported)
	if snap := awaitEnd(t, job); snap.State != Succeeded || m.Ended("alpha") != 1 {
		t.Fatalf("%+v %+v, %d ended", snap, snap.Error, m.Ended("alpha"))
	}
}
