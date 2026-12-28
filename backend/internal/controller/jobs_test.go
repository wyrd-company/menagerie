package controller_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// lose has the next request of a method, or the reply to it, lost with the
// connection.
func (r *rig) lose(from agentprotocol.Side, method string) {
	r.network.Lose(from, fmt.Sprintf(`"method":%q`, method))
}

// answers are what the agent answered to each request of a method, without the
// IDs of the requests.
func (r *rig) answers(method string) []string {
	r.Helper()
	var out []string
	for _, line := range r.network.Sent(agentprotocol.Agent, fmt.Sprintf(`"method":%q`, method)) {
		var reply map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &reply); err != nil {
			r.Fatal(err)
		}
		delete(reply, "id")
		raw, _ := json.Marshal(reply)
		out = append(out, string(raw))
	}
	return out
}

// twice checks that a method was asked for twice and answered so equally.
func (r *rig) twice(method string) {
	r.Helper()
	if asked := r.network.Sent(agentprotocol.Controller, fmt.Sprintf(`"method":%q`, method)); len(asked) != 2 {
		r.Errorf("%s was asked for %d times", method, len(asked))
	}
	if answers := r.answers(method); len(answers) != 2 || answers[0] != answers[1] {
		r.Errorf("%s was answered %q", method, answers)
	}
}

func TestAJobIsShownAsItsAgentHasIt(t *testing.T) {
	inBubble(t, func(r *rig) {
		r.stopAgent()
		r.limits = jobs.Limits{Default: time.Hour, Phases: map[string]time.Duration{"build": time.Minute}}
		r.startAgent()
		r.connect()
		job := r.start("rebuild", "alpha")
		if snap := job.Snapshot(); snap.Workspace != "alpha" || snap.Operation != "rebuild" || snap.State != jobs.Running || snap.LastEventID != 1 || snap.Deadline == nil || snap.Limit == nil {
			r.Errorf("the job starts as %s", text(snap))
		}
		r.whole(job.ID())
		time.Sleep(time.Second)
		r.build("alpha", 3)
		r.whole(job.ID())
		if active, ok := r.hosts.Active(controllertest.Host, "alpha"); !ok || active.JobID != job.ID() || active.Phase != "build" {
			r.Errorf("the workspace's job is %s", text(active))
		}
		r.question("alpha")
		r.whole(job.ID())
		time.Sleep(time.Second)
		r.end("alpha", &jobs.Failure{Kind: "backup-failed", Err: errors.New("no space")})
		r.whole(job.ID())
		if snap := job.Snapshot(); snap.State != jobs.Failed || snap.Error == nil || *snap.Error != (jobs.Error{Kind: "backup-failed", Message: "no space"}) || snap.FinishedAt.Sub(snap.CreatedAt) != 2*time.Second {
			r.Errorf("the job ended as %s", text(snap))
		}
		if _, ok := r.hosts.Active(controllertest.Host, "alpha"); ok {
			r.Error("the workspace still has a job")
		}
		select {
		case <-job.Done():
		default:
			r.Error("the job is not done")
		}
		later := r.start("rebuild", "alpha")
		if list := r.hosts.List(); len(list) != 2 || list[0].JobID != later.ID() || list[1].JobID != job.ID() {
			r.Errorf("the jobs are %s", text(list))
		}
	})
}

// TestTheStreamGoesOnAcrossACut reads a job's events as a browser's stream does,
// while the connection is cut during a build that goes on.
func TestTheStreamGoesOnAcrossACut(t *testing.T) {
	inBubble(t, func(r *rig) {
		job := r.start("rebuild", "alpha")
		read := make(chan []jobs.Event, 1)
		go func() {
			var all []jobs.Event
			for {
				events, ended, changed := job.EventsAfter(int64(len(all)))
				all = append(all, events...)
				if ended {
					read <- all
					return
				}
				select {
				case <-changed:
				case <-r.Context().Done():
					return
				}
			}
		}()
		r.build("alpha", 5)
		for range 3 {
			r.network.Cut()
			r.build("alpha", 5)
			before := job.Snapshot().LastEventID
			if theirs, _ := r.jobs.Get(job.ID()); theirs.Snapshot().LastEventID <= before {
				r.Fatal("the build does not go on while the connection is away")
			}
			r.connect()
			r.whole(job.ID())
			r.build("alpha", 5)
		}
		r.end("alpha", nil)
		r.whole(job.ID())
		theirs, _ := r.jobs.Get(job.ID())
		want, _, _ := theirs.EventsAfter(0)
		select {
		case got := <-read:
			if text(got) != text(want) {
				r.Errorf("the stream read\n%s\nof\n%s", text(got), text(want))
			}
		default:
			r.Error("the stream did not end")
		}
		if r.ran() != 1 {
			r.Errorf("%d jobs ran", r.ran())
		}
	})
}

func TestAJobThatEndedWhileTheConnectionWasAwayIsWhole(t *testing.T) {
	inBubble(t, func(r *rig) {
		job := r.start("rebuild", "alpha")
		r.build("alpha", 2)
		r.network.Cut()
		r.build("alpha", 2)
		r.end("alpha", nil)
		if job.Snapshot().State != jobs.Running {
			r.Error("the end is known while the connection is away")
		}
		time.Sleep(time.Hour)
		r.connect()
		r.whole(job.ID())
		if snap := job.Snapshot(); snap.State != jobs.Succeeded || time.Since(*snap.FinishedAt) < time.Hour {
			r.Errorf("the job ended as %s", text(snap))
		}
	})
}

// TestARestartedControllerGetsTheJobsBack stops the controller during a build,
// starts another on the same data, and has it show that job, one the agent
// started itself and one that had ended, each with its whole console.
func TestARestartedControllerGetsTheJobsBack(t *testing.T) {
	inBubble(t, func(r *rig) {
		ended := r.start("start", "beta")
		r.end("beta", nil)
		time.Sleep(time.Second)
		job := r.start("rebuild", "alpha")
		r.build("alpha", 5)
		r.stopController()
		time.Sleep(time.Minute)
		r.build("alpha", 5)
		runner, _ := r.operation(r.Context(), agentprotocol.StartJob{Assignment: agentprotocol.Assignment{Workspace: "gamma"}})
		own, err := r.jobs.Start("gamma", "commit", runner)
		if err != nil {
			r.Fatal(err)
		}
		r.startController()
		r.connect()
		for _, id := range []string{ended.ID(), job.ID(), own.ID()} {
			r.whole(id)
		}
		if list := r.hosts.List(); len(list) != 3 || list[0].JobID != own.ID() || list[1].JobID != job.ID() || list[2].JobID != ended.ID() {
			r.Errorf("the jobs are %s", text(list))
		}
		if snap, ok := r.hosts.Active(controllertest.Host, "alpha"); !ok || snap.JobID != job.ID() || snap.Operation != "rebuild" {
			r.Errorf("the workspace's job is %s", text(snap))
		}
		r.build("alpha", 5)
		r.end("alpha", nil)
		r.end("gamma", nil)
		r.whole(job.ID())
		r.whole(own.ID())
		if r.ran() != 3 {
			r.Errorf("%d jobs ran", r.ran())
		}
	})
}

func TestAJobTheAgentStartedIsShownLikeAnyOther(t *testing.T) {
	inBubble(t, func(r *rig) {
		r.has("alpha")
		runner, _ := r.operation(r.Context(), agentprotocol.StartJob{Assignment: agentprotocol.Assignment{Workspace: "alpha"}})
		own, err := r.jobs.Start("alpha", "commit", runner)
		if err != nil {
			r.Fatal(err)
		}
		r.whole(own.ID())
		if active, ok := r.hosts.Active(controllertest.Host, "alpha"); !ok || active.JobID != own.ID() || active.Operation != "commit" {
			r.Errorf("the workspace's job is %s", text(active))
		}
		// A manager's job on the workspace is refused, and names it.
		_, err = r.hosts.Start(r.Context(), r.command("rebuild", "alpha"))
		var refused *agentprotocol.Error
		if !errors.As(err, &refused) || refused.Kind != "workspace-busy" || refused.ActiveJobID != own.ID() {
			r.Errorf("a second job: %v", err)
		}
		r.end("alpha", errors.New("no space"))
		r.whole(own.ID())
		r.hears("failed commit alpha operation-failed")
	})
}

// TestALostStartRunsOnce loses a start-job on its way, and everything that says
// that the job started: its reply and its first event, which come in any order.
// The command is sent again to the same process, and the job runs once.
func TestALostStartRunsOnce(t *testing.T) {
	for name, from := range map[string]agentprotocol.Side{"the command": agentprotocol.Controller, "the reply": agentprotocol.Agent} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				r.network.Lose(from, `"method":"start-job"`, `"type":"job-event"`)
				asked := r.ask("rebuild", "alpha")
				select {
				case s := <-asked:
					r.Fatalf("the request ended without an answer: %v", s.err)
				default:
				}
				if len(r.hosts.List()) != 0 {
					r.Error("a job is listed that may not have started")
				}
				for _, job := range r.jobs.All() {
					if _, ok := r.hosts.Get(job.ID()); ok {
						r.Error("a job is shown that may not have started")
					}
				}
				r.connect()
				s := r.result(asked)
				if s.err != nil {
					r.Fatal(s.err)
				}
				r.whole(s.job.ID())
				if r.ran() != 1 {
					r.Errorf("%d jobs ran", r.ran())
				}
				if asked := r.network.Sent(agentprotocol.Controller, `"method":"start-job"`); len(asked) != 2 {
					r.Errorf("the job was asked for %d times", len(asked))
				}
				r.end("alpha", nil)
				r.whole(s.job.ID())
			})
		})
	}
}

// TestALostRefusalStaysOne loses the reply that refuses a job, and has what
// refused it pass before the command is sent again.
func TestALostRefusalStaysOne(t *testing.T) {
	for name, c := range map[string]struct {
		prepare, pass func(r *rig)
		kind          string
	}{
		"busy": {func(r *rig) { r.start("start", "alpha") }, func(r *rig) { r.end("alpha", nil) }, "workspace-busy"},
		"no folder": {func(r *rig) {
			r.refuse(&agentprotocol.Error{Kind: "workspace-not-found", Message: "workspace not found: alpha"})
		}, func(r *rig) { r.refuse(nil) }, "workspace-not-found"},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				c.prepare(r)
				before, sent := r.ran(), len(r.answers("start-job"))
				r.lose(agentprotocol.Agent, "start-job")
				asked := r.ask("rebuild", "alpha")
				c.pass(r)
				r.connect()
				var refused *agentprotocol.Error
				if s := r.result(asked); !errors.As(s.err, &refused) || refused.Kind != c.kind {
					r.Errorf("answered %v", s.err)
				}
				if answers := r.answers("start-job")[sent:]; len(answers) != 2 || answers[0] != answers[1] {
					r.Errorf("answered %q", answers)
				}
				if r.ran() != before {
					r.Error("a refused job ran")
				}
				if _, ok := r.hosts.Active(controllertest.Host, "alpha"); ok {
					r.Error("a refused job is shown")
				}
			})
		})
	}
}

// TestAJobOfAnAgentThatRestartedFails ends the agent's process at each point of a
// command, before and after its answer arrived. The job is shown as failed, and
// the next process runs nothing.
func TestAJobOfAnAgentThatRestartedFails(t *testing.T) {
	restarted := func(r *rig, job *controller.Job, ran int) {
		r.Helper()
		synctest.Wait()
		snap := job.Snapshot()
		if snap.State != jobs.Failed || snap.Error == nil || snap.Error.Kind != "agent-restarted" || snap.FinishedAt == nil {
			r.Errorf("the job is %s", text(snap))
		}
		if shown, ok := r.hosts.Get(job.ID()); !ok || shown != job {
			r.Error("the job is not shown")
		}
		events, ended, _ := job.EventsAfter(0)
		if last := events[len(events)-1]; !ended || last.Type != jobs.EventResult || last.ID != int64(len(events)) || !strings.Contains(string(last.Data), "agent-restarted") {
			r.Errorf("the console ends with %s", text(events))
		}
		if r.ran() != ran || len(r.jobs.All()) != 0 {
			r.Errorf("%d jobs ran, %d in the new process", r.ran(), len(r.jobs.All()))
		}
		if _, ok := r.hosts.Active(controllertest.Host, "alpha"); ok {
			r.Error("the workspace still has a job")
		}
		r.hears("failed rebuild alpha agent-restarted")
	}
	for name, c := range map[string]struct {
		from agentprotocol.Side
		ran  int
	}{"before the command arrived": {agentprotocol.Controller, 0}, "before its answer arrived": {agentprotocol.Agent, 1}} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				r.network.Lose(c.from, `"method":"start-job"`, `"type":"job-event"`)
				asked := r.ask("rebuild", "alpha")
				time.Sleep(time.Second)
				r.restartAgent()
				s := r.result(asked)
				if s.err != nil {
					r.Fatal(s.err)
				}
				restarted(r, s.job, c.ran)
				if snap := s.job.Snapshot(); !snap.CreatedAt.Before(*snap.FinishedAt) {
					r.Errorf("the job is from %v to %v", snap.CreatedAt, snap.FinishedAt)
				}
				// Nothing keeps the workspace.
				r.start("rebuild", "alpha")
			})
		})
	}
	t.Run("after its answer arrived", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			job := r.start("rebuild", "alpha")
			r.build("alpha", 3)
			r.restartAgent()
			restarted(r, job, 1)
			if job.Snapshot().LastEventID != 6 {
				r.Errorf("the console lost what it had: %s", text(job.Snapshot()))
			}
			// A second restart changes nothing.
			r.restartAgent()
			restarted(r, job, 1)
		})
	})
	t.Run("after it ended while the connection was away", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			job := r.start("rebuild", "alpha")
			r.network.Cut()
			r.end("alpha", nil)
			r.restartAgent()
			restarted(r, job, 1)
		})
	})
	t.Run("a job that had ended stays as it ended", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			job := r.start("rebuild", "alpha")
			r.end("alpha", nil)
			r.restartAgent()
			if snap := job.Snapshot(); snap.State != jobs.Succeeded {
				r.Errorf("the job is %s", text(snap))
			}
			r.hears()
		})
	})
}

// TestAJobNothingIsKnownOfIsNotShown restarts the controller, and the agent before
// the events of its earlier jobs arrived.
func TestAJobNothingIsKnownOfIsNotShown(t *testing.T) {
	inBubble(t, func(r *rig) {
		r.start("start", "beta")
		r.end("beta", errors.New("no space"))
		running := r.start("rebuild", "alpha")
		r.hears("failed start beta operation-failed")
		r.stopController()
		r.network.Lose(agentprotocol.Controller, `"method":"job-events"`)
		r.startController()
		time.Sleep(time.Minute)
		if len(r.hosts.List()) != 0 {
			r.Fatal("the jobs' events arrived")
		}
		r.restartAgent()
		// Whether the first ended well is not known, so nothing is said of it.
		list := r.hosts.List()
		if len(list) != 1 || list[0].JobID != running.ID() || list[0].Error.Kind != "agent-restarted" {
			r.Errorf("the jobs are %s", text(list))
		}
		r.hears("failed start beta operation-failed", "failed rebuild alpha agent-restarted")
	})
}

func TestAnInterviewGoesOnAcrossACut(t *testing.T) {
	inBubble(t, func(r *rig) {
		job := r.start("create", "alpha")
		r.question("alpha")
		r.network.Cut()
		time.Sleep(time.Hour)
		if _, err := r.hosts.Answer(r.Context(), job.ID(), json.RawMessage(`{}`), json.RawMessage(`{}`)); !errors.Is(err, controller.ErrOffline) {
			r.Errorf("an answer while the host is away: %v", err)
		}
		if err := r.hosts.Cancel(r.Context(), job.ID()); !errors.Is(err, controller.ErrOffline) {
			r.Errorf("a cancellation while the host is away: %v", err)
		}
		r.connect()
		reply, err := r.hosts.Answer(r.Context(), job.ID(), json.RawMessage(`{}`), json.RawMessage(`{"a":1}`))
		if err != nil || string(reply) != `{"after":{"a":1}}` {
			r.Errorf("%s, %v", reply, err)
		}
		r.whole(job.ID())
		r.end("alpha", nil)
		r.whole(job.ID())
	})
}

// TestALostAnswerIsTakenOnce loses an answer-job on its way, and its reply, after
// which the interview goes on before the answer is given again.
func TestALostAnswerIsTakenOnce(t *testing.T) {
	for name, from := range map[string]agentprotocol.Side{"the answer": agentprotocol.Controller, "the reply": agentprotocol.Agent} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				job := r.start("create", "alpha")
				r.question("alpha")
				r.lose(from, "answer-job")
				type answered struct {
					reply json.RawMessage
					err   error
				}
				first := make(chan answered, 1)
				go func() {
					reply, err := r.hosts.Answer(r.Context(), job.ID(), json.RawMessage(`{}`), json.RawMessage(`1`))
					first <- answered{reply, err}
				}()
				synctest.Wait()
				if len(first) != 0 {
					r.Fatalf("answered %+v", <-first)
				}
				r.connect()
				if got := <-first; got.err != nil || string(got.reply) != `{"after":1}` {
					r.Errorf("answered %s, %v", got.reply, got.err)
				}
				if from == agentprotocol.Agent {
					r.twice("answer-job")
				}
				// The next answer is another one, also with the same text.
				if reply, err := r.hosts.Answer(r.Context(), job.ID(), json.RawMessage(`{}`), json.RawMessage(`1`)); err != nil || string(reply) != `{"after":1}` {
					r.Errorf("the next answer: %s, %v", reply, err)
				}
				r.whole(job.ID())
				questions := 0
				events, _, _ := job.EventsAfter(0)
				for _, e := range events {
					if e.Type == "interview" {
						questions++
					}
				}
				if questions != 3 {
					r.Errorf("%d replies of the interview for its question and two answers", questions)
				}
			})
		})
	}
}

// TestALostRefusalOfAnAnswerStaysOne loses the refusal of an answer the job did
// not wait for, and has the job wait before the answer is given again.
func TestALostRefusalOfAnAnswerStaysOne(t *testing.T) {
	inBubble(t, func(r *rig) {
		job := r.start("create", "alpha")
		r.lose(agentprotocol.Agent, "answer-job")
		refused := make(chan error, 1)
		go func() {
			_, err := r.hosts.Answer(r.Context(), job.ID(), json.RawMessage(`{}`), json.RawMessage(`1`))
			refused <- err
		}()
		synctest.Wait()
		r.question("alpha")
		r.connect()
		var refusal *agentprotocol.Error
		if err := <-refused; !errors.As(err, &refusal) || refusal.Kind != "job-not-waiting" {
			r.Errorf("answered %v", err)
		}
		r.twice("answer-job")
		if job.Snapshot().State != jobs.WaitingForAnswers {
			r.Errorf("the job is %s", text(job.Snapshot()))
		}
	})
}

// TestALostCancelEndsTheJobOnce loses a cancel-job on its way, and its reply.
func TestALostCancelEndsTheJobOnce(t *testing.T) {
	for name, from := range map[string]agentprotocol.Side{"the cancellation": agentprotocol.Controller, "the reply": agentprotocol.Agent} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				job := r.start("create", "alpha")
				r.question("alpha")
				r.lose(from, "cancel-job")
				cancelled := make(chan error, 1)
				go func() { cancelled <- r.hosts.Cancel(r.Context(), job.ID()) }()
				synctest.Wait()
				r.connect()
				if err := <-cancelled; err != nil {
					r.Error(err)
				}
				if from == agentprotocol.Agent {
					r.twice("cancel-job")
				}
				r.whole(job.ID())
				if job.Snapshot().State != jobs.Ended {
					r.Errorf("the job is %s", text(job.Snapshot()))
				}
				if exists, err := r.data.Exists(r.Context(), "alpha"); err != nil || exists {
					r.Errorf("the name is not released: %v", err)
				}
				if err := r.hosts.Cancel(r.Context(), job.ID()); !errors.Is(err, controller.ErrNotWaiting) {
					r.Errorf("a cancelled job is cancelled again: %v", err)
				}
			})
		})
	}
}

// TestOneRequestAtATimeCancelsAJob asks twice while the job still ends.
func TestOneRequestAtATimeCancelsAJob(t *testing.T) {
	inBubble(t, func(r *rig) {
		job := r.start("create", "alpha")
		r.question("alpha")
		r.ending = make(chan struct{})
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { first <- r.hosts.Cancel(r.Context(), job.ID()) }()
		synctest.Wait()
		go func() { second <- r.hosts.Cancel(r.Context(), job.ID()) }()
		synctest.Wait()
		select {
		case err := <-second:
			if !errors.Is(err, controller.ErrNotWaiting) {
				r.Errorf("the second: %v", err)
			}
		default:
			r.Error("the second waits beside the first")
		}
		if len(first) != 0 {
			r.Errorf("the first is answered before the job ended: %v", <-first)
		}
		close(r.ending)
		synctest.Wait()
		select {
		case err := <-first:
			if err != nil {
				r.Errorf("the first: %v", err)
			}
		default:
			r.Error("the first still waits")
		}
	})
}

// TestARequestAboutAJobOfAGoneProcessIsRefused has an answer and a cancellation
// wait for the connection, and the agent's process end.
func TestARequestAboutAJobOfAGoneProcessIsRefused(t *testing.T) {
	for method, ask := range map[string]func(r *rig, id string) error{
		"answer-job": func(r *rig, id string) error {
			_, err := r.hosts.Answer(r.Context(), id, json.RawMessage(`{}`), json.RawMessage(`1`))
			return err
		},
		"cancel-job": func(r *rig, id string) error { return r.hosts.Cancel(r.Context(), id) },
	} {
		t.Run(method, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				job := r.start("create", "alpha")
				r.question("alpha")
				r.lose(agentprotocol.Controller, method)
				refused := make(chan error, 1)
				go func() { refused <- ask(r, job.ID()) }()
				synctest.Wait()
				r.restartAgent()
				if err := <-refused; !errors.Is(err, controller.ErrNotWaiting) {
					r.Errorf("answered %v", err)
				}
				if asked := r.network.Sent(agentprotocol.Controller, `"method":"`+method+`"`); len(asked) != 1 {
					r.Errorf("the new process was asked too: %q", asked)
				}
			})
		})
	}
}

// TestAStoppedControllerAnswersWhoWaits stops the controller while a start, an
// answer and a cancellation wait for the connection.
func TestAStoppedControllerAnswersWhoWaits(t *testing.T) {
	for method, ask := range map[string]func(r *rig, id string) error{
		"start-job": func(r *rig, _ string) error {
			_, err := r.hosts.Start(r.Context(), r.command("rebuild", "beta"))
			return err
		},
		"answer-job": func(r *rig, id string) error {
			_, err := r.hosts.Answer(r.Context(), id, json.RawMessage(`{}`), json.RawMessage(`1`))
			return err
		},
		"cancel-job": func(r *rig, id string) error { return r.hosts.Cancel(r.Context(), id) },
		"a host":     func(r *rig, _ string) error { return r.hosts.AwaitHost(r.Context(), "host-unknown") },
	} {
		t.Run(method, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				r.has("beta")
				job := r.start("create", "alpha")
				r.question("alpha")
				r.lose(agentprotocol.Controller, method)
				answered := make(chan error, 1)
				go func() { answered <- ask(r, job.ID()) }()
				synctest.Wait()
				if len(answered) != 0 {
					r.Fatalf("answered %v", <-answered)
				}
				r.stopController()
				synctest.Wait()
				select {
				case err := <-answered:
					if !errors.Is(err, controller.ErrOffline) {
						r.Errorf("answered %v", err)
					}
				default:
					r.Error("the request still waits")
				}
			})
		})
	}
}

// TestAControllerStopsWhilePoliciesAreUndecided stops the controller while the command that applies a
// workspace's policies has its assignment read, so nobody has decided it. What the end of the
// session makes of that job is not looked at by whoever had it asked for, which the race detector
// says.
func TestAControllerStopsWhilePoliciesAreUndecided(t *testing.T) {
	// Now and then the two do not meet.
	for n := range 5 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			inBubble(t, func(r *rig) {
				r.has("alpha")
				answered := make(chan error, 1)
				over := r.unread(func() {
					go func() {
						job, err := r.hosts.ApplyPolicies(r.Context(), "alpha")
						if job != nil {
							err = errors.Join(err, fmt.Errorf("there is a job %s", job.ID()))
						}
						answered <- err
					}()
				})
				defer over()
				if len(answered) != 0 {
					r.Fatalf("the policies are decided: %v", <-answered)
				}
				r.stopController()
				if err := <-answered; err != nil && !errors.Is(err, controller.ErrOffline) {
					r.Errorf("whoever waits gets %v", err)
				}
			})
		})
	}
}

func TestNothingIsRecordedForAHostThatIsAway(t *testing.T) {
	inBubble(t, func(r *rig) {
		r.network.Cut()
		synctest.Wait()
		if _, err := r.hosts.Start(r.Context(), r.command("create", "alpha")); !errors.Is(err, controller.ErrOffline) {
			r.Errorf("answered %v", err)
		}
		if exists, err := r.data.Exists(r.Context(), "alpha"); err != nil || exists {
			r.Errorf("the create has data: %v", err)
		}
		if len(r.hosts.List()) != 0 {
			r.Error("a job is shown")
		}
	})
}

// TestTheNameOfACreateIsReleased checks when the data of a create goes: when the
// agent refuses it and when it ended without a folder, before anyone sees the
// result. It stays with a folder, and when nothing says whether there is one.
func TestTheNameOfACreateIsReleased(t *testing.T) {
	has := func(r *rig, want bool) {
		r.Helper()
		if exists, err := r.data.Exists(r.Context(), "alpha"); err != nil || exists != want {
			r.Errorf("the workspace has data: %v, %v", exists, err)
		}
	}
	for name, end := range map[string]error{"ended": jobs.ErrEnded, "failed": errors.New("no space")} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				r.start("create", "alpha")
				has(r, true)
				r.failing = func() { has(r, false) }
				r.end("alpha", end)
				has(r, false)
				r.start("create", "alpha")
			})
		})
	}
	t.Run("refused", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.refuse(&agentprotocol.Error{Kind: "workspace-exists", Message: "workspace alpha already exists"})
			if _, err := r.hosts.Start(r.Context(), r.command("create", "alpha")); err == nil {
				r.Fatal("the create is not refused")
			}
			has(r, false)
		})
	})
	t.Run("with its folder", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.start("create", "alpha")
			r.do("alpha", func(*jobs.Run) { r.makes("alpha") })
			r.end("alpha", errors.New("no space"))
			has(r, true)
		})
	})
	t.Run("another operation", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.has("alpha")
			r.start("start", "alpha")
			r.end("alpha", nil)
			has(r, true)
		})
	})
	t.Run("its agent restarted, without a folder", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.start("create", "alpha")
			r.restartAgent()
			has(r, false)
		})
	})
	t.Run("its agent restarted, with its folder", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.start("create", "alpha")
			r.makes("alpha")
			r.restartAgent()
			has(r, true)
		})
	})
}

// TestARequestThatEndsLeavesItsCommand has a manager go away while the command
// waits for the connection.
func TestARequestThatEndsLeavesItsCommand(t *testing.T) {
	inBubble(t, func(r *rig) {
		r.has("alpha")
		r.lose(agentprotocol.Controller, "start-job")
		ctx, leave := context.WithCancel(r.Context())
		gone := make(chan error, 1)
		go func() {
			_, err := r.hosts.Start(ctx, r.command("rebuild", "alpha"))
			gone <- err
		}()
		synctest.Wait()
		leave()
		if err := <-gone; !errors.Is(err, context.Canceled) {
			r.Errorf("answered %v", err)
		}
		r.connect()
		if list := r.hosts.List(); len(list) != 1 || list[0].Workspace != "alpha" || r.ran() != 1 {
			r.Errorf("the jobs are %s", text(list))
		}
	})
}

// TestAManagerWhoLeavesLeavesTheirRequest has a manager go away after an answer and
// after a cancellation, each before it reached the agent.
func TestAManagerWhoLeavesLeavesTheirRequest(t *testing.T) {
	leave := func(r *rig, method string, ask func(ctx context.Context) error) {
		r.Helper()
		r.lose(agentprotocol.Controller, method)
		ctx, leave := context.WithCancel(r.Context())
		gone := make(chan error, 1)
		go func() { gone <- ask(ctx) }()
		synctest.Wait()
		leave()
		if err := <-gone; !errors.Is(err, context.Canceled) {
			r.Errorf("answered %v", err)
		}
		r.connect()
	}
	inBubble(t, func(r *rig) {
		job := r.start("create", "alpha")
		r.question("alpha")
		leave(r, "answer-job", func(ctx context.Context) error {
			_, err := r.hosts.Answer(ctx, job.ID(), json.RawMessage(`{}`), json.RawMessage(`"mine"`))
			return err
		})
		taken := 0
		events, _, _ := job.EventsAfter(0)
		for _, e := range events {
			if e.Type == "interview" && string(e.Data) == `{"after":"mine"}` {
				taken++
			}
		}
		if taken != 1 {
			r.Errorf("the answer is taken %d times: %s", taken, text(events))
		}
		leave(r, "cancel-job", func(ctx context.Context) error { return r.hosts.Cancel(ctx, job.ID()) })
		if exists, err := r.data.Exists(r.Context(), "alpha"); err != nil || exists || job.Snapshot().State != jobs.Ended {
			r.Errorf("the job is %s, and its name is reserved: %v, %v", text(job.Snapshot()), exists, err)
		}
	})
}

// TestAQueuedSelectionIsAppliedOnce asks to apply a workspace's policies while it
// has a job, while its host is away, and while nothing is in the way.
func TestAQueuedSelectionIsAppliedOnce(t *testing.T) {
	applied := func(r *rig) (n int) {
		synctest.Wait()
		for _, job := range r.jobs.All() {
			if job.Snapshot().Operation == "apply-policies" {
				n++
			}
		}
		return n
	}
	queue := func(r *rig) {
		r.Helper()
		if !r.exists("alpha") {
			r.has("alpha")
		}
		if job, err := r.hosts.ApplyPolicies(r.Context(), "alpha"); err != nil || job != nil {
			r.Errorf("applied %v, %v", job, err)
		}
	}
	t.Run("at once", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.has("alpha")
			job, err := r.hosts.ApplyPolicies(r.Context(), "alpha")
			if err != nil || job == nil || job.Operation() != "apply-policies" {
				r.Fatalf("applied %v, %v", job, err)
			}
			// The selection changed while the first is applied.
			queue(r)
			queue(r)
			if applied(r) != 1 {
				r.Errorf("applied %d times beside the first", applied(r))
			}
			r.end("alpha", nil)
			if applied(r) != 2 {
				r.Errorf("applied %d times", applied(r))
			}
			r.end("alpha", nil)
			if applied(r) != 2 {
				r.Errorf("applied %d times after the last", applied(r))
			}
		})
	})
	t.Run("after a manager's job", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.start("rebuild", "alpha")
			r.start("rebuild", "beta")
			queue(r)
			r.end("beta", nil)
			if applied(r) != 0 {
				r.Error("applied beside another job")
			}
			r.end("alpha", errors.New("no space"))
			if applied(r) != 1 {
				r.Errorf("applied %d times", applied(r))
			}
		})
	})
	t.Run("after a job of the agent's own whose end comes later", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			runner, _ := r.operation(r.Context(), agentprotocol.StartJob{Assignment: agentprotocol.Assignment{Workspace: "alpha"}})
			if _, err := r.jobs.Start("alpha", "commit", runner); err != nil {
				r.Fatal(err)
			}
			queue(r)
			r.network.Cut()
			r.end("alpha", nil)
			r.connect()
			if applied(r) != 1 {
				r.Errorf("applied %d times", applied(r))
			}
		})
	})
	t.Run("when the host connects", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.network.Cut()
			synctest.Wait()
			queue(r)
			r.connect()
			if applied(r) != 1 {
				r.Errorf("applied %d times", applied(r))
			}
		})
	})
	t.Run("after the agent restarted", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.start("rebuild", "alpha")
			queue(r)
			r.restartAgent()
			if applied(r) != 1 {
				r.Errorf("applied %d times", applied(r))
			}
		})
	})
	t.Run("for a workspace that has gone meanwhile", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			r.has("alpha", "other")
			p := r.peerOn(otherHost)
			p.cut()
			if job, err := r.hosts.ApplyPolicies(r.Context(), "other"); err != nil || job != nil {
				r.Errorf("applied %v, %v", job, err)
			}
			if err := r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.RemoveWorkspace("other") }); err != nil {
				r.Fatal(err)
			}
			p.returns()
			if _, err := r.hosts.ApplyPolicies(r.Context(), "other"); !errors.Is(err, workspace.ErrNotFound) {
				r.Errorf("answered %v", err)
			}
			// Another workspace gets the name, and nothing is queued for it.
			r.has("other")
			p.returns()
			p.idle()
		})
	})
	t.Run("refused", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.has("alpha")
			r.refuse(&agentprotocol.Error{Kind: "workspace-not-found", Message: "workspace not found: alpha"})
			var refused *agentprotocol.Error
			if _, err := r.hosts.ApplyPolicies(r.Context(), "alpha"); !errors.As(err, &refused) || refused.Kind != "workspace-not-found" {
				r.Errorf("answered %v", err)
			}
			r.refuse(nil)
			r.start("rebuild", "alpha")
			r.end("alpha", nil)
			if applied(r) != 0 {
				r.Error("a refused one stays queued")
			}
		})
	})
}

func TestQueuedPoliciesLogRealRefusalsButNotAMissingWorkspace(t *testing.T) {
	inBubble(t, func(r *rig) {
		r.has("alpha")
		r.refuse(&agentprotocol.Error{Kind: "workspace-not-found", Message: "workspace not found: alpha"})
		r.hosts.QueuePolicies("alpha")
		synctest.Wait()
		r.refuse(&agentprotocol.Error{Kind: "provisioning-unavailable", Message: "Wyrwood cannot be reached"})
		r.hosts.QueuePolicies("alpha")
		synctest.Wait()

		r.mu.Lock()
		defer r.mu.Unlock()
		var refusals []string
		for _, line := range r.logged {
			if strings.Contains(line, "the policies of workspace alpha were not applied") {
				refusals = append(refusals, line)
			}
		}
		if want := []string{"menagerie: the policies of workspace alpha were not applied: Wyrwood cannot be reached"}; !slices.Equal(refusals, want) {
			r.Fatalf("queued policy refusals logged %q, want %q", refusals, want)
		}
	})
}

func TestAnAlertIsSentOnceForAJob(t *testing.T) {
	const failed = "failed rebuild alpha operation-failed"
	t.Run("while connected", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.start("rebuild", "alpha")
			r.end("alpha", errors.New("no space"))
			r.hears(failed)
			r.network.Cut()
			r.connect()
			r.hears(failed)
			r.start("rebuild", "alpha")
			r.end("alpha", errors.New("no space"))
			r.hears(failed, failed)
		})
	})
	t.Run("only when it failed", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.start("rebuild", "alpha")
			r.end("alpha", nil)
			r.start("create", "beta")
			r.end("beta", jobs.ErrEnded)
			r.hears()
		})
	})
	t.Run("after it ended while the connection was away", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.start("rebuild", "alpha")
			r.network.Cut()
			r.end("alpha", errors.New("no space"))
			time.Sleep(time.Hour)
			r.hears()
			r.connect()
			r.hears(failed)
			r.network.Cut()
			r.connect()
			r.hears(failed)
		})
	})
	t.Run("across a restart of the controller", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.start("rebuild", "alpha")
			r.end("alpha", errors.New("no space"))
			r.start("rebuild", "beta")
			r.stopController()
			r.end("beta", errors.New("no space"))
			for range 2 {
				r.startController()
				r.connect()
				r.hears(failed, "failed rebuild beta operation-failed")
				r.stopController()
			}
		})
	})
}

// TestAJobThatRunsForLongIsAlertedOnce counts the running time of a job from the
// times of its events.
func TestAJobThatRunsForLongIsAlertedOnce(t *testing.T) {
	const warned = `long-running rebuild alpha in "build"`
	run := func(t *testing.T, test func(r *rig)) {
		inBubbleWith(t, 10*time.Minute, func(r *rig) {
			r.start("rebuild", "alpha")
			r.build("alpha", 1)
			test(r)
		})
	}
	t.Run("as it passes the time", func(t *testing.T) {
		run(t, func(r *rig) {
			time.Sleep(10*time.Minute - time.Millisecond)
			r.hears()
			time.Sleep(time.Millisecond)
			r.hears(warned)
			time.Sleep(time.Hour)
			r.end("alpha", errors.New("no space"))
			r.hears(warned, "failed rebuild alpha operation-failed")
		})
	})
	t.Run("not while it waits for an answer", func(t *testing.T) {
		run(t, func(r *rig) {
			time.Sleep(6 * time.Minute)
			r.question("alpha")
			time.Sleep(time.Hour)
			r.hears()
			r.build("alpha", 1)
			time.Sleep(4*time.Minute - time.Millisecond)
			r.hears()
			time.Sleep(time.Millisecond)
			r.hears(warned)
		})
	})
	t.Run("not judged while the connection is away", func(t *testing.T) {
		run(t, func(r *rig) {
			time.Sleep(time.Minute)
			r.network.Cut()
			r.question("alpha")
			time.Sleep(time.Hour)
			r.hears()
			r.connect()
			// The replay says that it waited all the time.
			time.Sleep(time.Hour)
			r.hears()
		})
	})
	t.Run("when the connection returns", func(t *testing.T) {
		run(t, func(r *rig) {
			r.network.Cut()
			time.Sleep(time.Hour)
			r.hears()
			r.connect()
			r.hears(warned)
		})
	})
	t.Run("when it ended while the connection was away", func(t *testing.T) {
		run(t, func(r *rig) {
			r.network.Cut()
			time.Sleep(time.Hour)
			r.end("alpha", errors.New("no space"))
			r.connect()
			r.hears(warned, "failed rebuild alpha operation-failed")
		})
	})
	t.Run("not one that ended in time", func(t *testing.T) {
		run(t, func(r *rig) {
			r.network.Cut()
			time.Sleep(5 * time.Minute)
			r.end("alpha", nil)
			time.Sleep(time.Hour)
			r.connect()
			time.Sleep(time.Hour)
			r.hears()
		})
	})
	t.Run("across a restart of the controller", func(t *testing.T) {
		run(t, func(r *rig) {
			time.Sleep(time.Hour)
			r.hears(warned)
			r.stopController()
			r.startController()
			r.connect()
			time.Sleep(time.Hour)
			r.hears(warned)
		})
	})
}

// TestTheEventsOfAnotherHostsJobAreLeftOut has one host's agent speak of another
// host's job, and of a job of its own on another host's workspace.
func TestTheEventsOfAnotherHostsJobAreLeftOut(t *testing.T) {
	inBubble(t, func(r *rig) {
		r.has("alpha", "other")
		job := r.start("rebuild", "alpha")
		other := r.speak(otherHost, agentprotocol.Hello{Jobs: []agentprotocol.Job{{JobID: job.ID(), Workspace: "alpha", Operation: "rebuild", LastEventID: 9, Ended: true}}})
		result, _ := json.Marshal(jobs.ResultData{State: jobs.Failed, Error: &jobs.Error{Kind: "k", Message: "m"}})
		other(agentprotocol.JobEvent{JobID: job.ID(), Workspace: "alpha", Operation: "rebuild", Event: agentprotocol.Event{ID: 2, At: time.Now(), Type: "result", Data: result}})
		if job.Snapshot().State != jobs.Running || job.Snapshot().LastEventID != 1 {
			r.Errorf("another host ended the job: %s", text(job.Snapshot()))
		}
		own := agentprotocol.JobEvent{JobID: strings.Repeat("0", 32), Workspace: "alpha", Operation: "commit", Event: agentprotocol.Event{ID: 1, At: time.Now(), Type: "result", Data: result}}
		other(own)
		if len(r.hosts.List()) != 1 {
			r.Errorf("another host has a job on the workspace: %s", text(r.hosts.List()))
		}
		own.Workspace = "other"
		other(own)
		if len(r.hosts.List()) != 2 {
			r.Errorf("a host has no job on its own workspace: %s", text(r.hosts.List()))
		}
		r.hears("failed commit other k")
		r.end("alpha", nil)
		r.whole(job.ID())
	})
}

// TestAWorkspacesHostIsLookedUpUntilItIsFound has the lookup fail as an agent speaks of
// a job that the controller does not have, as a command is made and as a host
// connects.
func TestAWorkspacesHostIsLookedUpUntilItIsFound(t *testing.T) {
	event := func(id string, workspace string, n int64) agentprotocol.JobEvent {
		return agentprotocol.JobEvent{JobID: strings.Repeat(id, 32), Workspace: workspace, Operation: "commit", Event: agentprotocol.Event{ID: n, At: time.Now(), Type: "log", Data: []byte(`{"text":"t"}`)}}
	}
	busy := errors.New("the database is busy")
	t.Run("of an event", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			send := r.speak(otherHost, agentprotocol.Hello{})
			r.locate(busy)
			send(event("0", "other", 1))
			send(event("0", "other", 2))
			if len(r.hosts.List()) != 0 {
				r.Errorf("a job on a host that is not known: %s", text(r.hosts.List()))
			}
			r.locate(nil)
			time.Sleep(10 * time.Second)
			synctest.Wait()
			if list := r.hosts.List(); len(list) != 1 || list[0].LastEventID != 2 {
				r.Errorf("both events are kept: %s", text(list))
			}
		})
	})
	t.Run("of a workspace that no host has", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			send := r.speak(otherHost, agentprotocol.Hello{})
			// A job can have deleted it.
			send(event("0", "other", 1))
			if list := r.hosts.List(); len(list) != 1 || list[0].JobID != strings.Repeat("0", 32) {
				r.Errorf("the job is not shown: %s", text(list))
			}
		})
	})
	t.Run("of a command", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.locate(busy)
			if _, err := r.hosts.Start(r.Context(), controller.Command{Operation: "rebuild", Workspace: "alpha"}); !errors.Is(err, busy) {
				r.Errorf("the command: %v", err)
			}
			r.locate(nil)
			r.start("rebuild", "alpha")
			r.end("alpha", nil)
		})
	})
	t.Run("of queued policies", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			r.has("alpha")
			r.network.Cut()
			synctest.Wait()
			if job, err := r.hosts.ApplyPolicies(r.Context(), "alpha"); job != nil || err != nil {
				r.Fatalf("they are queued: %v %v", job, err)
			}
			r.locate(busy)
			r.connect()
			if len(r.hosts.List()) != 0 {
				r.Errorf("applied to a workspace that was not found: %s", text(r.hosts.List()))
			}
			r.locate(nil)
			time.Sleep(10 * time.Second)
			synctest.Wait()
			if list := r.hosts.List(); len(list) != 1 || list[0].Operation != "apply-policies" {
				r.Errorf("they are applied once the host is found: %s", text(list))
			}
			r.end("alpha", nil)
		})
	})
}

// TestTheCopyTakesTheNextEventAlone sends events twice and with a gap, as a
// sender that begins again does.
func TestTheCopyTakesTheNextEventAlone(t *testing.T) {
	inBubble(t, func(r *rig) {
		id := strings.Repeat("0", 32)
		send := r.speak(otherHost, agentprotocol.Hello{})
		line := func(n int64) agentprotocol.JobEvent {
			data := json.RawMessage(fmt.Sprintf(`{"text":"%d"}`, n))
			return agentprotocol.JobEvent{JobID: id, Workspace: "other", Operation: "commit", Event: agentprotocol.Event{ID: n, At: time.Now(), Type: "log", Data: data}}
		}
		for _, n := range []int64{2, 1, 1, 3, 2, 5, 3, 4, 5} {
			send(line(n))
		}
		job, ok := r.hosts.Get(id)
		if !ok {
			r.Fatal("the job is not shown")
		}
		events, _, _ := job.EventsAfter(0)
		var got []int64
		for i, e := range events {
			got = append(got, e.ID)
			if string(e.Data) != fmt.Sprintf(`{"text":"%d"}`, i+1) {
				r.Errorf("event %d is %s", e.ID, e.Data)
			}
		}
		if !slices.Equal(got, []int64{1, 2, 3, 4, 5}) {
			r.Errorf("the copy has the events %v", got)
		}
		end := line(6)
		end.Event.Type, end.Event.Data = "result", json.RawMessage(`{"state":"succeeded","error":null}`)
		send(end)
		send(line(7))
		if snap := job.Snapshot(); snap.State != jobs.Succeeded || snap.LastEventID != 6 {
			r.Errorf("an event after the end is taken: %s", text(snap))
		}
	})
}
