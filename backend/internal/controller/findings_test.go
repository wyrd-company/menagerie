package controller_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// TestAnEarlierCreateLeavesTheNameToALaterOne replays the end of a cancelled create
// after another create took its name.
func TestAnEarlierCreateLeavesTheNameToALaterOne(t *testing.T) {
	inBubble(t, func(r *rig) {
		first := r.start("create", "alpha")
		r.question("alpha")
		if err := r.hosts.Cancel(r.Context(), first.ID()); err != nil {
			r.Fatal(err)
		}
		second := r.start("create", "alpha")
		r.question("alpha")
		r.stopController()
		r.startController()
		r.connect()
		r.whole(first.ID())
		r.whole(second.ID())
		if exists, err := r.data.Exists(r.Context(), "alpha"); err != nil || !exists {
			r.Errorf("the later create lost its workspace: %v", err)
		}
		if err := r.hosts.Cancel(r.Context(), second.ID()); err != nil {
			r.Fatal(err)
		}
		if exists, err := r.data.Exists(r.Context(), "alpha"); err != nil || exists {
			r.Errorf("the later create keeps the name after its end: %v", err)
		}
	})
}

// TestAStartIsAnsweredWhenItsJobEndedUnseen has the agent say that the job ended,
// and end itself before the job's events came.
func TestAStartIsAnsweredWhenItsJobEndedUnseen(t *testing.T) {
	inBubble(t, func(r *rig) {
		p := r.peerOn(otherHost)
		asked := r.ask("rebuild", "other")
		start, _ := next[agentprotocol.StartJob](p)
		p.returns(agentprotocol.Job{JobID: start.JobID, Workspace: "other", Operation: "rebuild", LastEventID: 2, Ended: true})
		p.restarts()
		s := r.result(asked)
		if s.err != nil {
			r.Fatal(s.err)
		}
		if snap := s.job.Snapshot(); snap.JobID != start.JobID || snap.State != jobs.Failed || snap.Error.Kind != "agent-restarted" {
			r.Errorf("the job is %s", text(snap))
		}
		r.hears("failed rebuild other agent-restarted")
	})
}

// TestAJobThatStartedOnRetryIsWatched loses the first command, so that the job is
// in no hello.
func TestAJobThatStartedOnRetryIsWatched(t *testing.T) {
	inBubbleWith(t, 10*time.Minute, func(r *rig) {
		r.lose(agentprotocol.Controller, "start-job")
		asked := r.ask("rebuild", "alpha")
		r.connect()
		r.result(asked)
		r.build("alpha", 1)
		time.Sleep(11 * time.Minute)
		r.hears(`long-running rebuild alpha in "build"`)
	})
}

// TestARunningTimeIsOfOneClock runs an agent whose clock is an hour off.
func TestARunningTimeIsOfOneClock(t *testing.T) {
	for name, clock := range map[string]time.Duration{"behind": -time.Hour, "ahead": time.Hour} {
		t.Run(name, func(t *testing.T) {
			inBubbleWith(t, 10*time.Minute, func(r *rig) {
				p := r.peerOn(otherHost)
				p.clock = clock
				asked := r.ask("rebuild", "other")
				start, a := next[agentprotocol.StartJob](p)
				a.with(agentprotocol.StartJobResult{JobID: start.JobID}, nil)
				p.tells(start.JobID, "other", "rebuild", 1, "state", running)
				r.result(asked)
				time.Sleep(10*time.Minute - time.Second)
				r.hears()
				time.Sleep(time.Second)
				r.hears(`long-running rebuild other in ""`)
			})
		})
	}
}

// TestACancelIsAnsweredAsItsJobEnds loses the end of a job that the agent said it
// cancelled, with the agent's process.
func TestACancelIsAnsweredAsItsJobEnds(t *testing.T) {
	inBubble(t, func(r *rig) {
		p := r.peerOn(otherHost)
		asked := r.ask("create", "other")
		start, a := next[agentprotocol.StartJob](p)
		a.with(agentprotocol.StartJobResult{JobID: start.JobID}, nil)
		p.tells(start.JobID, "other", "create", 1, "state", waiting)
		job := r.result(asked).job
		cancelled := make(chan error, 1)
		go func() { cancelled <- r.hosts.Cancel(r.Context(), job.ID()) }()
		_, a = next[agentprotocol.CancelJob](p)
		a.with(agentprotocol.CancelJobResult{}, nil)
		p.restarts()
		if len(cancelled) == 0 {
			r.Fatal("the cancellation still waits")
		}
		err := <-cancelled
		exists, dataErr := r.data.Exists(r.Context(), "other")
		if snap := job.Snapshot(); dataErr != nil || err != nil || snap.State != jobs.Ended || exists {
			r.Errorf("answered %v for a job that is %s, whose name is taken: %v", err, text(snap), exists)
		}
		r.hears()
	})
}

// TestASelectionStaysQueuedWithoutItsManager has the manager go away while the
// command waits for the connection, and the agent then refuse it as busy.
func TestASelectionStaysQueuedWithoutItsManager(t *testing.T) {
	inBubble(t, func(r *rig) {
		runner, _ := r.operation(r.Context(), agentprotocol.StartJob{Assignment: agentprotocol.Assignment{Workspace: "alpha"}})
		if _, err := r.jobs.Start("alpha", "commit", runner); err != nil {
			r.Fatal(err)
		}
		synctest.Wait()
		r.lose(agentprotocol.Controller, "start-job")
		ctx, leave := context.WithCancel(r.Context())
		left := make(chan error, 1)
		go func() { _, err := r.hosts.ApplyPolicies(ctx, "alpha"); left <- err }()
		synctest.Wait()
		leave()
		if err := <-left; !errors.Is(err, context.Canceled) {
			r.Errorf("answered %v", err)
		}
		r.connect()
		r.end("alpha", nil)
		all := r.jobs.All()
		if len(all) != 2 || all[1].Snapshot().Operation != "apply-policies" {
			r.Errorf("%d jobs ran, and none applied the policies", len(all))
		}
	})
}

// TestTheJobThatKeepsAWorkspaceBusyCanBeOpened delays the events of the job that a
// refusal names.
func TestTheJobThatKeepsAWorkspaceBusyCanBeOpened(t *testing.T) {
	inBubble(t, func(r *rig) {
		p := r.peerOn(otherHost)
		old := agentprotocol.Job{JobID: agentprotocol.NewID(), Workspace: "other-old", Operation: "start", LastEventID: 2, Ended: true}
		p.returns(old)
		_, replay := next[agentprotocol.JobEvents](p)
		holder := agentprotocol.NewID()
		p.tells(holder, "other", "commit", 1, "state", running)
		asked := r.ask("rebuild", "other")
		_, a := next[agentprotocol.StartJob](p)
		a.with(nil, &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: holder})
		if len(asked) == 1 {
			if _, ok := r.hosts.Get(holder); !ok {
				r.Error("the refusal names a job that is not shown")
			}
		}
		replay.with(agentprotocol.JobEventsResult{LastEventID: 2}, nil)
		var refused *agentprotocol.Error
		if s := r.result(asked); !errors.As(s.err, &refused) || refused.ActiveJobID != holder {
			r.Errorf("answered %v", s.err)
		}
		if _, ok := r.hosts.Get(holder); !ok {
			r.Error("the job is not shown")
		}
	})
}

// TestAnAlertNobodyHeardIsSentAfterTheRestart drops the alert with the controller
// that raised it.
func TestAnAlertNobodyHeardIsSentAfterTheRestart(t *testing.T) {
	inBubble(t, func(r *rig) {
		r.start("rebuild", "alpha")
		r.deaf = true
		r.end("alpha", errors.New("no space"))
		r.stopController()
		r.deaf = false
		r.startController()
		r.connect()
		r.hears("failed rebuild alpha operation-failed")
	})
}

// repositories registers a backup repository for each name.
func (r *rig) repositories(names ...string) (out []store.BackupRepository) {
	r.Helper()
	for _, name := range names {
		b, err := r.data.RegisterBackupRepository(r.Context(), store.BackupRepository{Name: name, URL: "https://git.example.test/" + name + ".git"})
		if err != nil {
			r.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

// TestARepeatedCommandHasThePresentAssignment loses a commit's first start-job, and
// moves the workspace's backups before it is sent again.
func TestARepeatedCommandHasThePresentAssignment(t *testing.T) {
	inBubble(t, func(r *rig) {
		p := r.peerOn(otherHost)
		repositories := r.repositories("old", "new")
		if err := r.data.SetWorkspaceBackupRepository(r.Context(), mine, repositories[0].ID); err != nil {
			r.Fatal(err)
		}
		asked := r.ask("commit", mine)
		first, _ := next[agentprotocol.StartJob](p)
		p.cut()
		if err := r.data.SwitchWorkspaceBackupRepository(r.Context(), mine, repositories[1].ID, repositories[1].URL); err != nil {
			r.Fatal(err)
		}
		p.returns()
		again, a := next[agentprotocol.StartJob](p)
		if got := again.Assignment.BackupRepository; again.JobID != first.JobID || got == nil || got.ID != repositories[1].ID {
			r.Errorf("the commit is sent again with %+v", got)
		}
		// This one was on its way when they moved back.
		if err := r.data.SwitchWorkspaceBackupRepository(r.Context(), mine, repositories[0].ID, repositories[0].URL); err != nil {
			r.Fatal(err)
		}
		a.with(nil, &agentprotocol.Error{Kind: agentprotocol.KindAssignmentOutdated, Message: "outdated"})
		again, a = next[agentprotocol.StartJob](p)
		if got := again.Assignment.BackupRepository; again.JobID != first.JobID || got == nil || got.ID != repositories[0].ID {
			r.Errorf("the refused commit is sent again with %+v", got)
		}
		a.with(agentprotocol.StartJobResult{JobID: first.JobID}, nil)
		p.tells(first.JobID, mine, "commit", 1, "state", running)
		if s := r.result(asked); s.err != nil || s.job.ID() != first.JobID {
			r.Errorf("the request got %v, %v", s.job, s.err)
		}
	})
}

// TestAnInterviewThatEndedByItselfIsNotCancelled has an interview end before the agent
// refuses to cancel it.
func TestAnInterviewThatEndedByItselfIsNotCancelled(t *testing.T) {
	inBubble(t, func(r *rig) {
		p := r.peerOn(otherHost)
		id := agentprotocol.NewID()
		p.tells(id, mine, "create", 1, "state", waiting)
		cancelled := make(chan error, 1)
		go func() { cancelled <- r.hosts.Cancel(r.Context(), id) }()
		_, a := next[agentprotocol.CancelJob](p)
		p.tells(id, mine, "create", 2, "result", result("ended", ""))
		if len(cancelled) > 0 {
			r.Fatalf("answered %v before the agent decided it", <-cancelled)
		}
		a.with(nil, &agentprotocol.Error{Kind: "job-not-waiting", Message: "the job is not waiting for answers"})
		var refused *agentprotocol.Error
		if err := <-cancelled; !errors.As(err, &refused) || refused.Kind != "job-not-waiting" {
			r.Errorf("answered %v", err)
		}
	})
}

// TestTheActiveJobIsUnfinished looks at the workspace's job without a pause while its
// jobs end.
func TestTheActiveJobIsUnfinished(t *testing.T) {
	inBubble(t, func(r *rig) {
		p := r.peerOn(otherHost)
		for range 50 {
			id := agentprotocol.NewID()
			p.tells(id, mine, "rebuild", 1, "state", running)
			found := make(chan jobs.Snapshot, 4)
			for range cap(found) {
				go func() {
					for {
						snap, ok := r.hosts.Active(mine)
						if !ok || snap.State.Terminal() {
							found <- snap
							return
						}
					}
				}()
			}
			p.tells(id, mine, "rebuild", 2, "result", result("succeeded", ""))
			for range cap(found) {
				if snap := <-found; snap.JobID != "" {
					r.Fatalf("the workspace's unfinished job is %s", text(snap))
				}
			}
		}
	})
}

// TestABusyDatabaseSendsNoAlertTwice restarts the controller after an alert was
// recorded, and has the database busy as the alert's job is replayed.
func TestABusyDatabaseSendsNoAlertTwice(t *testing.T) {
	const failed = "failed rebuild other k"
	inBubble(t, func(r *rig) {
		p := r.peerOn(otherHost)
		p.quiet = true
		id := agentprotocol.NewID()
		p.tells(id, mine, "rebuild", 1, "state", running)
		p.tells(id, mine, "rebuild", 2, "result", result("failed", "k"))
		r.hears(failed)
		r.stopController()
		r.startController()
		p.network.Reach(r.hosts)
		p.returns(agentprotocol.Job{JobID: id, Workspace: mine, Operation: "rebuild", LastEventID: 2, Ended: true})
		p.tells(id, mine, "rebuild", 1, "state", running)
		over := r.locked()
		p.tells(id, mine, "rebuild", 2, "result", result("failed", "k"))
		later := agentprotocol.NewID()
		p.tells(later, mine, "rebuild", 1, "state", running)
		p.tells(later, mine, "rebuild", 2, "result", result("failed", "later"))
		time.Sleep(time.Minute)
		r.hears(failed)
		over()
		r.hears(failed, "failed rebuild other later")
	})
}

// TestARecordEndsWithTheTimeItIsGiven has the database busy while the service stops
// after an alert was delivered. The next controller sends it once more, and no more.
func TestARecordEndsWithTheTimeItIsGiven(t *testing.T) {
	const failed = "failed rebuild other k"
	for name, busy := range map[string]func(r *rig) func(){"busy": (*rig).locked, "slow": (*rig).occupied} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				p := r.peerOn(otherHost)
				p.quiet, r.unrecorded = true, true
				id := agentprotocol.NewID()
				p.tells(id, mine, "rebuild", 1, "state", running)
				p.tells(id, mine, "rebuild", 2, "result", result("failed", "k"))
				r.hears(failed)
				over := busy(r)
				r.stopController()
				r.unrecorded = false
				drain, end := context.WithTimeout(r.Context(), 10*time.Second)
				defer end()
				recorded := make(chan struct{})
				go func() { defer close(recorded); r.attempts[0](drain) }()
				for _, ends := range []bool{false, true} {
					time.Sleep(9 * time.Second)
					synctest.Wait()
					select {
					case <-recorded:
						if !ends {
							r.Error("the record does not get its time")
						}
					default:
						if ends {
							r.Error("the record goes on after its time")
						}
					}
				}
				over()
				<-recorded
				for range 2 {
					r.startController()
					p.network.Reach(r.hosts)
					p.returns(agentprotocol.Job{JobID: id, Workspace: mine, Operation: "rebuild", LastEventID: 2, Ended: true})
					p.tells(id, mine, "rebuild", 1, "state", running)
					p.tells(id, mine, "rebuild", 2, "result", result("failed", "k"))
					r.hears(failed, failed)
					r.stopController()
				}
			})
		})
	}
}

// TestAnAlertThatFellDueAsTheServiceStops has a job fail while the database is in use,
// and the service stop before it was known whether the alert was sent.
func TestAnAlertThatFellDueAsTheServiceStops(t *testing.T) {
	for name, c := range map[string]struct {
		busy time.Duration
		want []string
	}{
		"and the database answers in time": {busy: 9 * time.Second, want: []string{"failed rebuild other k"}},
		"and the database answers later":   {busy: 30 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				p := r.peerOn(otherHost)
				p.quiet = true
				id := agentprotocol.NewID()
				p.tells(id, mine, "rebuild", 1, "state", running)
				over := r.occupied()
				p.tells(id, mine, "rebuild", 2, "result", result("failed", "k"))
				freed := make(chan struct{})
				go func() { defer close(freed); time.Sleep(c.busy); over() }()
				began := time.Now()
				r.stopController()
				r.webhook.Close()
				if took := time.Since(began); took > 10*time.Second {
					r.Errorf("the service stopped after %s", took)
				}
				<-freed
				r.hears(c.want...)
				dropped := slices.ContainsFunc(r.logged, func(line string) bool {
					return line == "menagerie: job-failed alert for job "+id+" not delivered: shutting down"
				})
				if dropped != (len(c.want) == 0) {
					r.Errorf("the log says that the alert is dropped: %v", dropped)
				}
			})
		})
	}
}

// TestTheQueueOfAlertsIsBoundedWhileTheDatabaseIsBusy raises more alerts than can
// wait while it cannot be known whether the first was sent.
func TestTheQueueOfAlertsIsBoundedWhileTheDatabaseIsBusy(t *testing.T) {
	const raised = alerts.QueueSize + 10
	inBubble(t, func(r *rig) {
		p := r.peerOn(otherHost)
		p.quiet = true
		over := r.occupied()
		for i := range raised {
			id := agentprotocol.NewID()
			p.tells(id, mine, "rebuild", 1, "state", running)
			p.tells(id, mine, "rebuild", 2, "result", result("failed", fmt.Sprint(i)))
		}
		dropped := 0
		for _, line := range r.logged {
			if strings.HasSuffix(line, fmt.Sprintf("dropped: %d alerts already wait", alerts.QueueSize)) {
				dropped++
			}
		}
		r.hears()
		over()
		// One is asked for, and as many wait as the queue has places.
		heard := r.alerts()
		if len(heard) != alerts.QueueSize+1 || dropped != raised-len(heard) {
			r.Errorf("%d of %d alerts are sent, and the log has %d that are dropped", len(heard), raised, dropped)
		}
		for i, alert := range heard {
			if alert != fmt.Sprintf("failed rebuild other %d", i) {
				r.Fatalf("alert %d is %q", i, alert)
			}
		}
	})
}
