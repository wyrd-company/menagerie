package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

const (
	jobA    = "0000000000000000000000000000000a"
	jobB    = "0000000000000000000000000000000b"
	answerC = "0000000000000000000000000000000c"
)

// rig is an agent and a controller's side that does nothing by itself: a test
// asks, and reads the events that came.
type rig struct {
	*testing.T
	agent      *agent.Agent
	jobs       *jobs.Manager
	controller *agentsession.Controller
	interviews *interviews
	// release ends the jobs that wait. steps, run and cancelled are what a test
	// makes of them. Each is made in the bubble, which could not wait on another.
	release   chan struct{}
	steps     chan string
	run       chan *jobs.Run
	cancelled chan struct{}

	// welcoming is called once a hello arrived, before its session begins.
	welcoming func()

	mu     sync.Mutex
	events []agentprotocol.JobEvent
	hellos []agentprotocol.Hello
	// newest is each workspace's assignment on the host, and unread how often it
	// cannot be read yet.
	newest map[string]agentprotocol.Assignment
	unread int
}

func (r *rig) assigned(_ context.Context, workspace string) (agentprotocol.Assignment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unread > 0 {
		r.unread--
		return agentprotocol.Assignment{}, errors.New("the database is locked")
	}
	return r.newest[workspace], nil
}

// changes is what a job of the workspace leaves.
func (r *rig) changes(assignment agentprotocol.Assignment) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.newest = map[string]agentprotocol.Assignment{assignment.Workspace: assignment}
}

func (r *rig) got() []agentprotocol.JobEvent {
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// interviews takes an answer once release is closed.
type interviews struct {
	release chan struct{}
	mu      sync.Mutex
	taken   int
	ended   context.CancelFunc
}

func (i *interviews) Answer(ctx context.Context, _ string, _, submission json.RawMessage) (json.RawMessage, error) {
	i.mu.Lock()
	i.taken++
	i.mu.Unlock()
	select {
	case <-i.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if string(submission) == `"refused"` {
		return nil, &agentprotocol.Error{Kind: "session-mismatch", Message: "the session is of another template"}
	}
	return json.RawMessage(`{"taken":true}`), nil
}

func (i *interviews) Cancel(string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.ended == nil {
		return false
	}
	i.ended()
	i.ended = nil
	return true
}

func inBubble(t *testing.T, operations func(r *rig) agent.Operations, test func(r *rig)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		process, end := context.WithCancel(context.Background())
		r := &rig{T: t, jobs: jobs.NewManager(process, jobs.Options{}), interviews: &interviews{release: make(chan struct{})},
			release: make(chan struct{}), steps: make(chan string, 1), run: make(chan *jobs.Run, 1), cancelled: make(chan struct{})}
		r.controller = agentsession.NewController(process, agentsession.ControllerOptions{Version: "1.0.0", Handler: agentsession.Handler{
			Starting: func(s *agentsession.Session) {
				if r.welcoming != nil {
					r.welcoming()
				}
				r.mu.Lock()
				defer r.mu.Unlock()
				r.hellos = append(r.hellos, s.Hello())
			},
			Received: func(_ context.Context, _ *agentsession.Session, report agentprotocol.Report) {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.events = append(r.events, report.(agentprotocol.JobEvent))
			},
		}})
		a := agent.New(process, agent.Options{
			Host: func() agentprotocol.Host {
				return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}
			},
			Assigned: r.assigned, Jobs: r.jobs, Operations: operations(r), Interviews: r.interviews, Logf: t.Logf,
		})
		r.agent = a
		ended := make(chan struct{})
		go func() { defer close(ended); a.Run(process, r.controller.Pipe("host-a")) }()
		defer func() { end(); <-ended; r.controller.Wait(); r.jobs.Wait() }()
		synctest.Wait()
		test(r)
	})
}

// session is the open one, waited for.
func (r *rig) session() *agentsession.Session {
	r.Helper()
	for range 100 {
		synctest.Wait()
		if s, ok := r.controller.Session("host-a"); ok {
			return s
		}
		time.Sleep(time.Second)
	}
	r.Fatal("no session")
	return nil
}

// again ends the session and waits for the next.
func (r *rig) again() *agentsession.Session {
	r.controller.End("host-a", agentprotocol.Replaced)
	return r.session()
}

func ask[R agentprotocol.Result](r *rig, s *agentsession.Session, params agentprotocol.ParamsFor[R]) (string, error) {
	r.Helper()
	result, err := agentsession.Call(r.Context(), s, params)
	raw, _ := json.Marshal(result)
	return string(raw), err
}

func start(id, operation, workspace string) agentprotocol.StartJob {
	return agentprotocol.StartJob{JobID: id, Operation: operation, Assignment: agentprotocol.Assignment{Workspace: workspace, Role: agentprotocol.RoleActive}, Parameters: agentprotocol.NoParameters{}}
}

func kind(err error) string {
	var refused *agentprotocol.Error
	if errors.As(err, &refused) {
		return refused.Kind
	}
	return ""
}

// waiting is an operation whose job runs until its context or release ends it.
func (r *rig) waiting(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
	return func(ctx context.Context, _ *jobs.Run) error {
		select {
		case <-r.release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}, nil
}

// TestARepeatedStartIsAnsweredAsTheFirst sends start-job twice, in one session and
// in the next, while what decided the first has changed.
func TestARepeatedStartIsAnsweredAsTheFirst(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"stop": r.waiting} }, func(r *rig) {
		s := r.session()
		first, err := ask(r, s, start(jobA, "stop", "alpha"))
		if err != nil || first != `{"jobId":"`+jobA+`"}` {
			r.Fatalf("%s, %v", first, err)
		}
		_, busy := ask(r, s, start(jobB, "stop", "alpha"))
		var refused *agentprotocol.Error
		if !errors.As(busy, &refused) || refused.Kind != "workspace-busy" || refused.ActiveJobID != jobA {
			r.Fatalf("a second job: %v", busy)
		}
		close(r.release)
		r.jobs.Wait()
		for range 2 {
			if again, err := ask(r, s, start(jobA, "stop", "alpha")); err != nil || again != first {
				r.Errorf("the start again: %s, %v", again, err)
			}
			if _, err := ask(r, s, start(jobB, "stop", "alpha")); err == nil || err.Error() != busy.Error() || kind(err) != "workspace-busy" {
				r.Errorf("the refusal again: %v", err)
			}
			s = r.again()
		}
		if all := r.jobs.All(); len(all) != 1 || all[0].ID() != jobA {
			r.Errorf("%d jobs ran", len(all))
		}
	})
}

// TestAStartTheSessionInterruptedIsDecidedAnew ends the session while the
// operation still checks the host.
func TestAStartTheSessionInterruptedIsDecidedAnew(t *testing.T) {
	checked := false
	inBubble(t, func(*rig) agent.Operations {
		return agent.Operations{"start": func(ctx context.Context, _ agentprotocol.StartJob) (jobs.Runner, error) {
			if !checked {
				checked = true
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return func(context.Context, *jobs.Run) error { return nil }, nil
		}}
	}, func(r *rig) {
		interrupted := make(chan error, 1)
		s := r.session()
		go func() { _, err := ask(r, s, start(jobA, "start", "alpha")); interrupted <- err }()
		synctest.Wait()
		s = r.again()
		if err := <-interrupted; !errors.Is(err, agentsession.ErrEnded) {
			r.Errorf("answered %v", err)
		}
		if len(r.jobs.All()) != 0 {
			r.Error("the job runs")
		}
		if _, err := ask(r, s, start(jobA, "start", "alpha")); err != nil {
			r.Errorf("the start again: %v", err)
		}
		r.jobs.Wait()
		if len(r.jobs.All()) != 1 {
			r.Errorf("%d jobs ran", len(r.jobs.All()))
		}
	})
}

func TestWhatTheAgentRefuses(t *testing.T) {
	inBubble(t, func(*rig) agent.Operations { return nil }, func(r *rig) {
		s := r.session()
		for name, got := range map[string]error{
			"unknown-operation": second(ask(r, s, start(jobA, "delete", "alpha"))),
			"job-not-found":     second(ask(r, s, agentprotocol.JobEvents{JobID: jobB})),
		} {
			if kind(got) != name {
				r.Errorf("%v, not %s", got, name)
			}
		}
		if err := second(ask(r, s, agentprotocol.AnswerJob{JobID: jobB, AnswerID: answerC, Session: json.RawMessage(`{}`), Submission: json.RawMessage(`{}`)})); kind(err) != "job-not-found" {
			r.Errorf("an answer: %v", err)
		}
		if err := second(ask(r, s, agentprotocol.CancelJob{JobID: jobB})); kind(err) != "job-not-found" {
			r.Errorf("a cancellation: %v", err)
		}
	})
}

func second(_ string, err error) error { return err }

// TestAnAnswerIsTakenOnce repeats an answer while the template service still works
// on the first, in the session after the one that lost it, and after it was
// taken. A refusal is repeated too.
func TestAnAnswerIsTakenOnce(t *testing.T) {
	for submission, want := range map[string]string{`"taken"`: `{"reply":{"taken":true}} `, `"refused"`: `{"reply":null} session-mismatch`} {
		t.Run(submission, func(t *testing.T) {
			inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"create": r.waiting} }, func(r *rig) {
				s := r.session()
				if _, err := ask(r, s, create(jobA)); err != nil {
					r.Fatal(err)
				}
				answer := agentprotocol.AnswerJob{JobID: jobA, AnswerID: answerC, Session: json.RawMessage(`{}`), Submission: json.RawMessage(submission)}
				lost := make(chan error, 1)
				go func() { lost <- second(ask(r, s, answer)) }()
				synctest.Wait()
				s = r.again()
				if err := <-lost; !errors.Is(err, agentsession.ErrEnded) {
					r.Errorf("the first: %v", err)
				}
				answered := make(chan string, 1)
				go func() { got, err := ask(r, s, answer); answered <- got + " " + kind(err) }()
				synctest.Wait()
				close(r.interviews.release)
				if got := <-answered; got != want {
					r.Errorf("answered %q, not %q", got, want)
				}
				if got, err := ask(r, s, answer); got+" "+kind(err) != want {
					r.Errorf("answered again %q %v", got, err)
				}
				if r.interviews.taken != 1 {
					r.Errorf("the answer was taken %d times", r.interviews.taken)
				}
			})
		})
	}
}

func create(id string) agentprotocol.StartJob {
	p := start(id, "create", "alpha")
	p.Parameters = agentprotocol.CreateParameters{Template: agentprotocol.PinnedVersion{Version: "1.0.0", Tag: "1.0.0"}}
	return p
}

// TestACancelledJobIsAnsweredWhenItEnded cancels a job whose work ends later, and
// one that a failure ended instead.
func TestACancelledJobIsAnsweredWhenItEnded(t *testing.T) {
	for name, end := range map[string]error{"ended": jobs.ErrEnded, "failed": errors.New("no space")} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) agent.Operations {
				return agent.Operations{"create": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
					return func(_ context.Context, run *jobs.Run) error {
						r.run <- run
						<-r.cancelled
						time.Sleep(time.Minute)
						return end
					}, nil
				}}
			}, func(r *rig) {
				s := r.session()
				if _, err := ask(r, s, create(jobA)); err != nil {
					r.Fatal(err)
				}
				<-r.run
				if err := second(ask(r, s, agentprotocol.CancelJob{JobID: jobA})); kind(err) != "job-not-waiting" {
					r.Errorf("a job that does not wait: %v", err)
				}
				r.interviews.mu.Lock()
				r.interviews.ended = func() { close(r.cancelled) }
				r.interviews.mu.Unlock()
				before := time.Now()
				for range 2 {
					err := second(ask(r, s, agentprotocol.CancelJob{JobID: jobA}))
					if (err == nil) != errors.Is(end, jobs.ErrEnded) || kind(err) == "job-not-waiting" {
						r.Errorf("answered %v", err)
					}
					if time.Since(before) < time.Minute {
						r.Error("answered before the job ended")
					}
				}
			})
		})
	}
}

// TestTheEventsOfASession follows what the agent sends without being asked, and
// for a job-events: the events after the one the hello named, those of a job that
// started later, and those after the one the controller names.
func TestTheEventsOfASession(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations {
		return agent.Operations{"start": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
			return func(_ context.Context, run *jobs.Run) error {
				for line := range r.steps {
					if line == "" {
						return nil
					}
					_, _ = run.Log("").Write([]byte(line + "\n"))
				}
				return nil
			}, nil
		}}
	}, func(r *rig) {
		numbers := func() (out []int64) {
			events := r.got()
			r.mu.Lock()
			r.events = nil
			r.mu.Unlock()
			for _, e := range events {
				if e.JobID != jobA || e.Workspace != "alpha" || e.Operation != "start" || e.Event.At.IsZero() {
					r.Errorf("the event %+v", e)
				}
				out = append(out, e.Event.ID)
			}
			return out
		}
		s := r.session()
		if _, err := ask(r, s, start(jobA, "start", "alpha")); err != nil {
			r.Fatal(err)
		}
		r.steps <- "two"
		if got := numbers(); !slices.Equal(got, []int64{1, 2}) {
			r.Errorf("a new job sends %v", got)
		}
		r.controller.End("host-a", agentprotocol.Replaced)
		r.steps <- "three"
		s = r.session()
		if hello := r.hellos[1]; len(hello.Jobs) != 1 || hello.Jobs[0] != (agentprotocol.Job{JobID: jobA, Workspace: "alpha", Operation: "start", LastEventID: 3}) || hello.ProcessID != r.hellos[0].ProcessID {
			r.Errorf("the hello is %+v", hello)
		}
		if got := numbers(); len(got) != 0 {
			r.Errorf("the next session sends %v without being asked", got)
		}
		r.steps <- "four"
		if got := numbers(); !slices.Equal(got, []int64{4}) {
			r.Errorf("the next session sends %v", got)
		}
		if got, err := ask(r, s, agentprotocol.JobEvents{JobID: jobA, After: 1}); err != nil || got != `{"lastEventId":4}` {
			r.Errorf("%s, %v", got, err)
		}
		if got := numbers(); !slices.Equal(got, []int64{2, 3, 4}) {
			r.Errorf("asked for those after 1, it sends %v", got)
		}
		r.steps <- "five"
		if got := numbers(); !slices.Equal(got, []int64{5}) {
			r.Errorf("it goes on with %v", got)
		}
		r.steps <- ""
		if got := numbers(); !slices.Equal(got, []int64{6}) {
			r.Errorf("it ends with %v", got)
		}
		s = r.again()
		if hello := r.hellos[2]; !hello.Jobs[0].Ended {
			r.Errorf("the hello is %+v", hello)
		}
		if got := numbers(); len(got) != 0 {
			r.Errorf("an ended job sends %v without being asked", got)
		}
		if _, err := ask(r, s, agentprotocol.JobEvents{JobID: jobA}); err != nil {
			r.Error(err)
		}
		if got := numbers(); !slices.Equal(got, []int64{1, 2, 3, 4, 5, 6}) {
			r.Errorf("an ended job sends %v", got)
		}
	})
}

// TestAJobBetweenTheHelloAndTheSessionIsSentWhole has the agent start and end a
// commit of its own after its hello, before either side has begun the session.
func TestAJobBetweenTheHelloAndTheSessionIsSentWhole(t *testing.T) {
	inBubble(t, func(*rig) agent.Operations { return nil }, func(r *rig) {
		r.session()
		r.welcoming = func() {
			if _, err := r.jobs.StartAs(jobA, "alpha", "commit", func(_ context.Context, run *jobs.Run) error {
				_, err := run.Log("").Write([]byte("committed\n"))
				return err
			}); err != nil {
				r.Error(err)
			}
			r.jobs.Wait()
			r.welcoming = nil
		}
		s := r.again()
		if hello := s.Hello(); len(hello.Jobs) != 0 {
			r.Fatalf("the hello names the job: %+v", hello.Jobs)
		}
		var numbers []int64
		for _, e := range r.got() {
			numbers = append(numbers, e.Event.ID)
		}
		if !slices.Equal(numbers, []int64{1, 2, 3}) {
			r.Errorf("the session sends %v", numbers)
		}
	})
}

// TestAWorkspaceNoMessageCanNameKeepsNoneFromTheController has a job on a folder
// whose name is no text, as a scheduled commit can.
func TestAWorkspaceNoMessageCanNameKeepsNoneFromTheController(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"start": r.waiting} }, func(r *rig) {
		if _, err := r.jobs.Start("a\xff", "commit", func(context.Context, *jobs.Run) error { return nil }); err != nil {
			r.Fatal(err)
		}
		s := r.again()
		if len(s.Hello().Jobs) != 0 {
			r.Errorf("the hello is %+v", s.Hello())
		}
		if _, err := ask(r, s, start(jobA, "start", "alpha")); err != nil {
			r.Error(err)
		}
		close(r.release)
		r.jobs.Wait()
		if events := r.got(); len(events) != 2 {
			r.Errorf("the events %+v", events)
		}
	})
}

// TestALineOfAnyLengthReachesTheController sends one line longer than a message.
func TestALineOfAnyLengthReachesTheController(t *testing.T) {
	inBubble(t, func(*rig) agent.Operations {
		return agent.Operations{"start": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
			return func(_ context.Context, run *jobs.Run) error {
				_, err := run.Log("").Write([]byte(strings.Repeat("\x01", 11<<20)))
				return err
			}, nil
		}}
	}, func(r *rig) {
		if _, err := ask(r, r.session(), start(jobA, "start", "alpha")); err != nil {
			r.Fatal(err)
		}
		r.jobs.Wait()
		events := r.got()
		if last := events[len(events)-1]; len(events) != 13 || last.Event.Type != jobs.EventResult {
			r.Errorf("%d events, the last %s", len(events), last.Event.Type)
		}
	})
}

// TestAnOutdatedAssignmentDecidesNothing sends a start-job with what a workspace had
// before a job changed it, for each part a job can change.
func TestAnOutdatedAssignmentDecidesNothing(t *testing.T) {
	text := func(s string) *string { return &s }
	before := func() agentprotocol.Assignment {
		return agentprotocol.Assignment{Workspace: "alpha", Role: agentprotocol.RoleActive,
			BackupRepository: &agentprotocol.BackupRepository{ID: "old", Name: "old", URL: "https://git.example.test/old.git"},
			Applied:          &agentprotocol.AppliedVersion{Version: text("1.0.0")}, SelectionRevision: 2, Values: map[string]string{"name": "alpha"}}
	}
	for name, c := range map[string]struct {
		change   func(a *agentprotocol.Assignment)
		outdated bool
	}{
		"the repository":         {func(a *agentprotocol.Assignment) { a.BackupRepository.ID = "new" }, true},
		"no repository any more": {func(a *agentprotocol.Assignment) { a.BackupRepository = nil }, true},
		"the applied version":    {func(a *agentprotocol.Assignment) { a.Applied.Version = text("2.0.0") }, true},
		"the applied commit":     {func(a *agentprotocol.Assignment) { a.Applied.Commit = text("0123") }, true},
		"the selection":          {func(a *agentprotocol.Assignment) { a.SelectionRevision = 3 }, true},
		"the values":             {func(a *agentprotocol.Assignment) { a.Values = map[string]string{"name": "alpha", "team": "a"} }, true},
		"the key":                {func(a *agentprotocol.Assignment) { a.XolotlKey = text("workspaces/alpha") }, true},
		// The controller is the first to know what a manager changed.
		"nothing, and the command has a newer selection": {func(a *agentprotocol.Assignment) { a.SelectionRevision = 1 }, false},
		"nothing, and the command has a new credential": {func(a *agentprotocol.Assignment) {
			a.BackupRepository.Credential = &agentprotocol.Credential{SSHKey: "k"}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"rebuild": r.waiting} }, func(r *rig) {
				s := r.session()
				newest := before()
				c.change(&newest)
				r.changes(newest)
				command := start(jobA, "rebuild", "alpha")
				command.Assignment = before()
				_, err := ask(r, s, command)
				if !c.outdated {
					if err != nil {
						r.Error(err)
					}
					return
				}
				if kind(err) != "assignment-outdated" || len(r.jobs.All()) != 0 {
					r.Fatalf("answered %v, and %d jobs run", err, len(r.jobs.All()))
				}
				present := command
				present.Assignment = newest
				if _, err := ask(r, s, present); err != nil {
					r.Errorf("the command with the present assignment: %v", err)
				}
				// It is decided now, whatever a repetition says.
				if _, err := ask(r, s, command); err != nil || len(r.jobs.All()) != 1 {
					r.Errorf("the command again: %v, and %d jobs run", err, len(r.jobs.All()))
				}
			})
		})
	}
}

// TestAnAssignmentHoldsAsTheJobTakesTheSlot has a job that moves the backups end
// after the agent looked at the assignment of a rebuild, and before that takes the slot.
func TestAnAssignmentHoldsAsTheJobTakesTheSlot(t *testing.T) {
	moved := agentprotocol.Assignment{Workspace: "alpha", BackupRepository: &agentprotocol.BackupRepository{ID: "new"}}
	checks := 0
	inBubble(t, func(r *rig) agent.Operations {
		return agent.Operations{
			"start": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
				return func(context.Context, *jobs.Run) error { <-r.release; r.changes(moved); return nil }, nil
			},
			"rebuild": func(ctx context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
				if checks++; checks == 1 {
					close(r.release)
					r.jobs.Wait()
				}
				return r.waiting(ctx, command)
			},
		}
	}, func(r *rig) {
		s := r.session()
		if _, err := ask(r, s, start(jobA, "start", "alpha")); err != nil {
			r.Fatal(err)
		}
		if _, err := ask(r, s, start(jobB, "rebuild", "alpha")); kind(err) != "assignment-outdated" {
			r.Errorf("answered %v", err)
		}
		if all := r.jobs.All(); len(all) != 1 {
			r.Errorf("%d jobs ran", len(all))
		}
	})
}

// TestAnAssignmentThatCannotBeReadDecidesNothing has the host's data busy as a command
// comes, for a while and until the session ends.
func TestAnAssignmentThatCannotBeReadDecidesNothing(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"stop": r.waiting} }, func(r *rig) {
		r.session()
		r.unread = 3
		if _, err := ask(r, r.session(), start(jobA, "stop", "alpha")); err != nil {
			r.Errorf("answered %v", err)
		}
		r.unread = 1000
		asked := make(chan error, 1)
		s := r.session()
		go func() { _, err := ask(r, s, start(jobB, "stop", "beta")); asked <- err }()
		time.Sleep(time.Minute)
		if len(asked) > 0 {
			r.Fatalf("answered %v", <-asked)
		}
		s = r.again()
		if err := <-asked; !errors.Is(err, agentsession.ErrEnded) {
			r.Errorf("answered %v", err)
		}
		r.mu.Lock()
		r.unread = 0
		r.mu.Unlock()
		if _, err := ask(r, s, start(jobB, "stop", "beta")); err != nil {
			r.Errorf("the command again: %v", err)
		}
	})
}

// TestAJobHasOneSender has the engine tell the agent of a job that the session found in
// the engine's list before.
func TestAJobHasOneSender(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"stop": r.waiting} }, func(r *rig) {
		if _, err := ask(r, r.session(), start(jobA, "stop", "alpha")); err != nil {
			r.Fatal(err)
		}
		r.again()
		job, _ := r.jobs.Get(jobA)
		r.agent.Began(job)
		before := len(r.got())
		close(r.release)
		r.jobs.Wait()
		if sent := r.got()[before:]; len(sent) != 1 || sent[0].Event.Type != jobs.EventResult {
			r.Errorf("the end is sent as %+v", sent)
		}
	})
}
