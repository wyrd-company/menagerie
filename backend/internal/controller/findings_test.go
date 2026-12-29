package controller_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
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
	amongPeers(t, func(r *rig) {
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
			amongPeersWith(t, 10*time.Minute, func(r *rig) {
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
	amongPeers(t, func(r *rig) {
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
		r.has("alpha")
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

// TestTheJobThatKeepsAWorkspaceBusyCanBeOpened has the first event of the job that a refusal
// names come after the refusal.
func TestTheJobThatKeepsAWorkspaceBusyCanBeOpened(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		holder := agentprotocol.NewID()
		asked := r.ask("rebuild", "other")
		_, a := next[agentprotocol.StartJob](p)
		a.with(nil, &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: holder})
		if len(asked) == 1 {
			if _, ok := r.hosts.Get(holder); !ok {
				r.Error("the refusal names a job that is not shown")
			}
		}
		p.tells(holder, "other", "commit", 1, "state", running)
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

// backsUp has the controller record that a workspace backs up to a repository.
func (r *rig) backsUp(workspace string, to store.BackupRepository) {
	r.Helper()
	if err := r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.SetWorkspaceBackupRepository(workspace, to.ID) }); err != nil {
		r.Fatal(err)
	}
}

// TestARepeatedCommandHasThePresentAssignment loses a commit's first start-job, and
// moves the workspace's backups before it is sent again.
func TestARepeatedCommandHasThePresentAssignment(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		repositories := r.repositories("old", "new")
		r.has(mine)
		r.backsUp(mine, repositories[0])
		asked := r.ask("commit", mine)
		first, _ := next[agentprotocol.StartJob](p)
		p.cut()
		r.backsUp(mine, repositories[1])
		p.returns()
		again, a := next[agentprotocol.StartJob](p)
		if got := again.Assignment.BackupRepository; again.JobID != first.JobID || got == nil || got.ID != repositories[1].ID {
			r.Errorf("the commit is sent again with %+v", got)
		}
		// This one was on its way when they moved back.
		r.backsUp(mine, repositories[0])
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
	amongPeers(t, func(r *rig) {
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

// TestABusyDatabaseSendsNoAlertTwice restarts the controller after an alert was
// recorded, and has the database busy as the alert's job is replayed. Alerts that were
// not sent before do not wait for it, nor for the records of those before them.
func TestABusyDatabaseSendsNoAlertTwice(t *testing.T) {
	const failed = "failed rebuild other k"
	amongPeers(t, func(r *rig) {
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
		later := agentprotocol.NewID()
		p.tells(later, mine, "rebuild", 1, "state", running)
		last := agentprotocol.NewID()
		p.tells(last, mine, "rebuild", 1, "state", running)
		over := r.locked()
		p.tells(id, mine, "rebuild", 2, "result", result("failed", "k"))
		p.tells(later, mine, "rebuild", 2, "result", result("failed", "later"))
		p.tells(last, mine, "rebuild", 2, "result", result("failed", "last"))
		r.hears(failed, "failed rebuild other later", "failed rebuild other last")
		// Whose a job is that the controller does not know waits for the data.
		p.fails(3)
		r.hears(failed, "failed rebuild other later", "failed rebuild other last")
		over()
		r.hears(failed, "failed rebuild other later", "failed rebuild other last", "failed rebuild other 3")
	})
}

// TestARecordEndsWithTheTimeItIsGiven has the database busy while the service stops
// after an alert was delivered. The next controller sends it once more, and no more.
func TestARecordEndsWithTheTimeItIsGiven(t *testing.T) {
	const failed = "failed rebuild other k"
	for name, busy := range map[string]func(r *rig) func(){"busy": (*rig).locked, "slow": (*rig).occupied} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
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

// fails has jobs of a workspace start and fail, each with an error of its number.
func (p *peer) fails(numbers ...int) (failed []agentprotocol.Job) {
	p.Helper()
	for _, n := range numbers {
		job := agentprotocol.Job{JobID: agentprotocol.NewID(), Workspace: mine, Operation: "rebuild", LastEventID: 2, Ended: true}
		p.replays(job, n)
		failed = append(failed, job)
	}
	return failed
}

func (p *peer) replays(job agentprotocol.Job, n int) {
	p.Helper()
	p.tells(job.JobID, mine, "rebuild", 1, "state", running)
	p.tells(job.JobID, mine, "rebuild", 2, "result", result("failed", fmt.Sprint(n)))
}

func numbered(from, to int) (alerts []string) {
	for n := from; n < to; n++ {
		alerts = append(alerts, fmt.Sprintf("failed rebuild other %d", n))
	}
	return alerts
}

func numbers(from, to int) (out []int) {
	for n := from; n < to; n++ {
		out = append(out, n)
	}
	return out
}

// again starts another controller, which the peer connects to with these jobs.
func (p *peer) again(jobs ...agentprotocol.Job) {
	p.Helper()
	p.stopController()
	p.startController()
	p.network.Reach(p.hosts)
	p.returns(jobs...)
}

// TestAReplacedAgentsReplaySendsNoAlertTwice has another controller get the end of a job
// whose alert was sent, and the agent replaced, while the webhook's address does not
// answer.
func TestAReplacedAgentsReplaySendsNoAlertTwice(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		p.quiet = true
		old := p.fails(0)[0]
		r.hears(numbered(0, 1)...)
		p.again(old)
		r.holds = make(chan struct{})
		p.fails(1)
		r.hears(numbered(0, 2)...)
		p.replays(old, 0)
		p.restarts()
		close(r.holds)
		r.hears(numbered(0, 2)...)
	})
}

// TestAReplacedAgentsHeldResultSendsNoAlertTwice has another controller get the end of a
// create whose alert was sent, and hold it because the database is in use and the name
// cannot be released. The agent is replaced before it can.
func TestAReplacedAgentsHeldResultSendsNoAlertTwice(t *testing.T) {
	const failed = "failed create other k"
	for name, busy := range map[string]func(r *rig) func(){"busy": (*rig).locked, "slow": (*rig).occupied} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				p := r.peerOn(otherHost)
				p.quiet = true
				job := agentprotocol.Job{JobID: agentprotocol.NewID(), Workspace: mine, Operation: "create", LastEventID: 2, Ended: true}
				fails := func() {
					p.tells(job.JobID, mine, "create", 1, "state", running)
					p.tells(job.JobID, mine, "create", 2, "result", result("failed", "k"))
				}
				fails()
				r.hears(failed)
				p.again(job)
				over := busy(r)
				fails()
				if held, _ := r.hosts.Get(job.JobID); held.Snapshot().State != jobs.Running {
					r.Fatalf("the result is not held: %s", held.Snapshot().State)
				}
				p.restarts()
				over()
				r.hears(failed)
				if ended, _ := r.hosts.Get(job.JobID); ended.Snapshot().State != jobs.Failed {
					r.Errorf("the job is %s", ended.Snapshot().State)
				}
			})
		})
	}
}

// TestARecordThatComesAfterItsAgentWasReplacedIsPrunedByTheNext has the attempt of an
// alert end after the hello of an agent that does not know the job.
func TestARecordThatComesAfterItsAgentWasReplacedIsPrunedByTheNext(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		p.quiet, r.unrecorded = true, true
		id := p.fails(0)[0].JobID
		recorded := func(want int) {
			r.Helper()
			if rows, err := r.data.Alerts(r.Context()); err != nil || len(rows) != want || want > 0 && rows[0].Job != id {
				r.Errorf("the records are %+v, not %d: %v", rows, want, err)
			}
		}
		p.restarts()
		r.attempts[0](r.Context())
		recorded(1)
		p.restarts()
		recorded(0)
		r.hears(numbered(0, 1)...)
	})
}

// TestQueuedPoliciesAreAppliedByTheLastOfThreeAgents replaces an agent twice while the
// database is in use and the policies of two workspaces are queued. Nobody may be asked
// to apply them who is gone before the command can be sent, or they are lost.
func TestQueuedPoliciesAreAppliedByTheLastOfThreeAgents(t *testing.T) {
	const second = "other-2"
	// Whichever of the two is looked for first is tried, and the other keeps the
	// session.
	other := func() func(string) bool {
		var first atomic.Pointer[string]
		return func(workspace string) bool {
			return !first.CompareAndSwap(nil, &workspace) && *first.Load() != workspace
		}
	}
	cases := map[string]func(p *peer){
		// The second agent goes as the host is still told to be there, because its
		// session has not finished what it does first.
		"while its session ends": func(p *peer) {
			p.restarts()
			over := p.lingers(other())
			p.cut()
			over()
			p.restarts()
		},
		"while its session ends, and returns": func(p *peer) {
			p.restarts()
			over := p.lingers(other())
			p.cut()
			over()
			p.returns()
		},
		"after a minute": func(p *peer) {
			p.restarts()
			time.Sleep(time.Minute)
			p.restarts()
		},
	}
	for name, replaced := range cases {
		for database, busy := range map[string]func(r *rig) func(){"busy": (*rig).locked, "slow": (*rig).occupied} {
			t.Run(name+"/"+database, func(t *testing.T) {
				amongPeers(t, func(r *rig) {
					p := r.peerOn(otherHost)
					p.quiet = true
					r.has(mine, second)
					for _, workspace := range []string{mine, second} {
						if job, err := r.hosts.ApplyPolicies(r.Context(), workspace); job != nil || err != nil {
							r.Fatalf("the policies of %s are not queued: %v, %v", workspace, job, err)
						}
					}
					over := busy(r)
					replaced(p)
					p.quiet = false
					over()
					applied := map[string]int{}
					for range 2 {
						start, a := next[agentprotocol.StartJob](p)
						workspace := start.Assignment.Workspace
						applied[start.Operation+" "+workspace]++
						a.with(agentprotocol.StartJobResult{JobID: start.JobID}, nil)
						p.tells(start.JobID, workspace, start.Operation, 1, "state", running)
						p.tells(start.JobID, workspace, start.Operation, 2, "result", result("succeeded", ""))
					}
					p.idle()
					if want := map[string]int{"apply-policies " + mine: 1, "apply-policies " + second: 1}; !maps.Equal(applied, want) {
						r.Errorf("applied are %v, not %v", applied, want)
					}
					for _, job := range r.hosts.List() {
						if job.State != jobs.Succeeded {
							r.Errorf("a job of %s is %s", job.Workspace, job.State)
						}
					}
					r.hears()
					r.mu.Lock()
					defer r.mu.Unlock()
					for _, line := range r.logged {
						if strings.Contains(line, "were not applied") {
							r.Error(line)
						}
					}
				})
			})
		}
	}
}

// TestACommandThatWasNeverSentGoesWithItsSession has a command wait for its assignment,
// because the database is in use, or in its session for its turn to be written, and the
// agent gone before that. No agent has the job, so it is as if the host had been away: a
// manager is told so and nothing stays reserved, and a policy change is applied once by
// who connects next.
func TestACommandThatWasNeverSentGoesWithItsSession(t *testing.T) {
	policies := func(r *rig) func() string {
		out := make(chan string, 1)
		go func() {
			job, err := r.hosts.ApplyPolicies(r.Context(), mine)
			out <- fmt.Sprint(job != nil, err)
		}()
		return func() string {
			synctest.Wait()
			select {
			case got := <-out:
				return got
			default:
				return ""
			}
		}
	}
	const queued = "false <nil>"
	// The database is free again when the next agent has connected, or while a call of
	// the session that is over still goes on.
	early := map[string]func(p *peer, over func()){
		"": func(*peer, func()) {},
		"while its session ends": func(p *peer, over func()) {
			returns := p.lingers(func(workspace string) bool { return workspace == "alpha" })
			p.tells(agentprotocol.NewID(), "alpha", "commit", 1, "log", line)
			p.cut()
			over()
			synctest.Wait()
			returns()
		},
	}
	create := func(s *scene) func() string {
		return func() string {
			if got := s.outcome(s.waits); got != "-" {
				return got
			}
			return ""
		}
	}
	for name, begins := range map[string]func(r *rig, p *peer) (got func() string, want string, over func()){
		"a policy change behind other lines": func(r *rig, p *peer) (func() string, string, func()) {
			over := p.slowly()
			return policies(r), queued, over
		},
		"a create behind other lines": func(r *rig, p *peer) (func() string, string, func()) {
			over, s := p.slowly(), &scene{peer: p}
			s.starts("create")
			return create(s), "offline", over
		},
		"a queued policy change": func(r *rig, p *peer) (func() string, string, func()) {
			got := policies(r)
			_, a := p.any()
			a.with(nil, &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: agentprotocol.NewID()})
			// The next session tries it: it looks for the host of what is queued, and
			// then again as the agent is asked.
			var looks atomic.Int32
			held := r.lingers(func(string) bool { return looks.Add(1) == 2 })
			p.returns()
			over := r.occupied()
			held()
			return got, queued, over
		},
		"a policy change in an open session": func(r *rig, _ *peer) (func() string, string, func()) {
			var got func() string
			over := r.unread(func() { got = policies(r) })
			return got, queued, over
		},
		"a create": func(r *rig, p *peer) (func() string, string, func()) {
			s := &scene{peer: p}
			s.startsUnsent()
			return create(s), "offline", s.thaw
		},
	} {
		for last, connects := range map[string]func(p *peer){"another process": (*peer).restarts, "the same process": func(p *peer) { p.returns() }} {
			for when, ends := range early {
				t.Run(strings.Join([]string{name, last, when}, "/"), func(t *testing.T) {
					amongPeers(t, func(r *rig) {
						p := r.peerOn(otherHost)
						if !strings.HasPrefix(name, "a create") {
							r.has(mine)
						}
						got, want, over := begins(r, p)
						over = sync.OnceFunc(over)
						p.idle()
						ends(p, over)
						connects(p)
						over()
						if at := got(); at != want {
							r.Errorf("who asked gets %q, not %q", at, want)
						}
						if strings.HasPrefix(name, "a create") {
							p.idle()
							if exists, err := r.data.Exists(r.Context(), mine); err != nil || exists {
								r.Errorf("its name is reserved: %v, %v", exists, err)
							}
							if left := r.hosts.List(); len(left) > 0 {
								r.Errorf("it leaves %s", text(left))
							}
						} else {
							start, a := next[agentprotocol.StartJob](p)
							a.with(agentprotocol.StartJobResult{JobID: start.JobID}, nil)
							p.tells(start.JobID, mine, start.Operation, 1, "state", running)
							p.tells(start.JobID, mine, start.Operation, 2, "result", result("succeeded", ""))
							p.idle()
							if list := r.hosts.List(); len(list) != 1 || list[0].State != jobs.Succeeded {
								r.Errorf("the jobs are %s", text(list))
							}
						}
						r.hears()
					})
				})
			}
		}
	}
}

// TestACommandIsForTheSessionThatIsOpenThen has the session end while the host of the
// workspace is looked for. Until that is known the command is for none.
func TestACommandIsForTheSessionThatIsOpenThen(t *testing.T) {
	for name, returns := range map[string]bool{"away": false, "back": true} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				p := r.peerOn(otherHost)
				var looks atomic.Int32
				over := r.lingers(func(string) bool { return looks.Add(1) == 1 })
				asked := r.ask("create", mine)
				p.cut()
				if returns {
					p.restarts()
				}
				over()
				if !returns {
					if s := r.result(asked); !errors.Is(s.err, controller.ErrOffline) {
						r.Errorf("who asked gets %+v", s)
					}
				} else {
					start, a := next[agentprotocol.StartJob](p)
					a.with(agentprotocol.StartJobResult{JobID: start.JobID}, nil)
					p.tells(start.JobID, mine, "create", 1, "state", waiting)
					if s := r.result(asked); s.err != nil || s.job.ID() != start.JobID {
						r.Errorf("who asked gets %+v", s)
					}
				}
				p.idle()
				if exists, err := r.data.Exists(r.Context(), mine); err != nil || exists != returns {
					r.Errorf("its name is reserved: %v, %v", exists, err)
				}
			})
		})
	}
}

// TestACreateWhoseSessionEndsAsItIsPreparedReachesNobody has the agent of this process, or
// one that replaces it, connect again while the preparation of a create holds the
// transaction. The session that the create was for is over, and no other gets it. Who then has
// the data first is not said, so each is done several times.
func TestACreateWhoseSessionEndsAsItIsPreparedReachesNobody(t *testing.T) {
	for name, connects := range map[string]func(r *rig){
		"the same process": func(r *rig) { r.network.Cut(); r.connect() },
		"another process":  (*rig).restartAgent,
		"none":             func(r *rig) { r.network.Cut(); synctest.Wait() },
	} {
		for i := range 10 {
			t.Run(fmt.Sprint(name, ", ", i), func(t *testing.T) {
				inBubble(t, func(r *rig) {
					preparing, prepared := make(chan struct{}), make(chan struct{})
					r.prepares = func(string) { close(preparing); <-prepared }
					asked := r.ask("create", "alpha")
					<-preparing
					connects(r)
					close(prepared)
					if s := r.result(asked); !errors.Is(s.err, controller.ErrOffline) {
						r.Errorf("who asked gets %+v, %v", s, s.err)
					}
					if exists, err := r.data.Exists(r.Context(), "alpha"); err != nil || exists {
						r.Errorf("its name is reserved: %v, %v", exists, err)
					}
					if left := r.hosts.List(); len(left) > 0 || r.ran() > 0 {
						r.Errorf("it leaves %s, and %d jobs ran", text(left), r.ran())
					}
					r.hears()
					r.prepares = nil
					r.connect()
					r.start("create", "alpha")
					r.end("alpha", nil)
					if r.ran() != 1 {
						r.Errorf("%d jobs ran", r.ran())
					}
				})
			})
		}
	}
}

// TestACommandOnASessionThatEndsIsNotLost has each command that an agent is sent made
// while its session is over and its host still told to be there, and sent again on a
// session that ends before the reply. The process then returns once more, or another
// one does.
func TestACommandOnASessionThatEndsIsNotLost(t *testing.T) {
	interview := agentprotocol.Job{JobID: agentprotocol.NewID(), Workspace: mine, Operation: "create", LastEventID: 1}
	said := func(job *controller.Job, err error) string {
		switch {
		case err != nil:
			return err.Error()
		case job == nil:
			return "queued"
		case job.Snapshot().Error != nil:
			return job.Snapshot().Error.Kind
		}
		return string(job.Snapshot().State)
	}
	start := func(p *peer, params agentprotocol.Params, a *asking) {
		s := params.(agentprotocol.StartJob)
		a.with(agentprotocol.StartJobResult{JobID: s.JobID}, nil)
		p.tells(s.JobID, mine, s.Operation, 1, "state", running)
	}
	for name, c := range map[string]struct {
		knows []agentprotocol.Job
		makes func(p *peer) string
		// answers has the agent do it.
		answers func(p *peer, params agentprotocol.Params, a *asking)
		// ending is what who asks as the session ends gets at once, "" for
		// nothing. returned and restarted come later.
		ending, returned, restarted string
	}{
		"start-job": {nil, func(p *peer) string { return said(p.hosts.Start(p.Context(), p.command("rebuild", mine))) }, start,
			controller.ErrOffline.Error(), "running", controller.KindAgentRestarted},
		"start-job of a create": {nil, func(p *peer) string { return said(p.hosts.Start(p.Context(), p.command("create", mine))) }, start,
			controller.ErrOffline.Error(), "running", controller.KindAgentRestarted},
		"answer-job": {[]agentprotocol.Job{interview}, func(p *peer) string {
			_, err := p.hosts.Answer(p.Context(), interview.JobID, json.RawMessage(`{}`), json.RawMessage(`{}`))
			return fmt.Sprint(err)
		}, func(_ *peer, _ agentprotocol.Params, a *asking) {
			a.with(agentprotocol.AnswerJobResult{Reply: json.RawMessage(`{}`)}, nil)
		}, "", "<nil>", controller.ErrNotWaiting.Error()},
		"cancel-job": {[]agentprotocol.Job{interview}, func(p *peer) string { return fmt.Sprint(p.hosts.Cancel(p.Context(), interview.JobID)) },
			func(p *peer, _ agentprotocol.Params, a *asking) {
				a.with(agentprotocol.CancelJobResult{}, nil)
				p.tells(interview.JobID, mine, "create", 2, "result", result("ended", ""))
			}, "", "<nil>", controller.ErrNotWaiting.Error()},
		"apply-policies": {nil, func(p *peer) string { return said(p.hosts.ApplyPolicies(p.Context(), mine)) }, start,
			"queued", "running", controller.KindAgentRestarted},
	} {
		for _, restarts := range []bool{false, true} {
			last := func(p *peer) {
				if restarts {
					p.restarts()
				} else {
					p.returns(c.knows...)
				}
			}
			run := func(when string, test func(r *rig, p *peer, begin func() (got func() string))) {
				t.Run(fmt.Sprintf("%s/%s/restarts %v", name, when, restarts), func(t *testing.T) {
					amongPeers(t, func(r *rig) {
						p := r.peerOn(otherHost)
						if name == "start-job" || name == "apply-policies" {
							r.has(mine)
						}
						for _, job := range c.knows {
							p.tells(job.JobID, mine, job.Operation, 1, "state", waiting)
						}
						test(r, p, func() func() string {
							out := make(chan string, 1)
							go func() { out <- c.makes(p) }()
							return func() string {
								synctest.Wait()
								select {
								case got := <-out:
									return got
								default:
									return ""
								}
							}
						})
					})
				})
			}
			run("as its session ends", func(r *rig, p *peer, begin func() func() string) {
				over := p.lingers(func(workspace string) bool { return workspace == "alpha" })
				p.tells(agentprotocol.NewID(), "alpha", "commit", 1, "log", line)
				p.cut()
				got := begin()
				if at := got(); at != c.ending {
					r.Errorf("it gets %q, not %q", at, c.ending)
				}
				if exists, err := r.data.Exists(r.Context(), mine); err != nil || exists && strings.Contains(name, "create") {
					r.Errorf("its name is reserved: %v, %v", exists, err)
				}
				if left := r.hosts.List(); len(left) != len(c.knows) {
					r.Errorf("the jobs are %s", text(left))
				}
				over()
				last(p)
				switch {
				case strings.HasPrefix(name, "start-job"):
				case name == "apply-policies" || !restarts:
					params, a := p.any()
					c.answers(p, params, a)
					if at := got(); c.ending == "" && at != c.returned {
						r.Errorf("it gets %q, not %q", at, c.returned)
					}
				default:
					if at := got(); at != c.restarted {
						r.Errorf("it gets %q, not %q", at, c.restarted)
					}
				}
				p.idle()
			})
			run("sent again on one that ends", func(r *rig, p *peer, begin func() func() string) {
				got := begin()
				first, _ := p.any()
				p.returns(c.knows...)
				again, _ := p.any()
				last(p)
				want := c.restarted
				if !restarts {
					third, a := p.any()
					if text(first) != text(again) || text(first) != text(third) {
						r.Errorf("sent are %s, %s and %s", text(first), text(again), text(third))
					}
					c.answers(p, third, a)
					want = c.returned
				}
				if at := got(); at != want {
					r.Errorf("it gets %q, not %q", at, want)
				}
				p.idle()
			})
		}
	}
}

// TestACommandWaitsForItsAssignment has a command sent again while the database is busy
// for longer than one look at it waits.
func TestACommandWaitsForItsAssignment(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		asked := r.ask("rebuild", mine)
		first, _ := p.any()
		over := r.locked()
		p.returns()
		time.Sleep(time.Minute)
		p.idle()
		over()
		again, a := next[agentprotocol.StartJob](p)
		if text(first) != text(again) {
			r.Errorf("sent are %s and %s", text(first), text(again))
		}
		a.with(agentprotocol.StartJobResult{JobID: again.JobID}, nil)
		p.tells(again.JobID, mine, "rebuild", 1, "state", running)
		if s := r.result(asked); s.err != nil || s.job.Snapshot().State != jobs.Running {
			r.Errorf("it gets %+v", s)
		}
	})
}

// TestAlertsSentBeforeTakeNoPlaceInTheQueue has another controller get the ends of more
// jobs than the queue has places, whose alerts were sent, and then of one that failed
// meanwhile. The database is in use.
func TestAlertsSentBeforeTakeNoPlaceInTheQueue(t *testing.T) {
	const before = alerts.QueueSize + 1
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		p.quiet = true
		sent := p.fails(numbers(0, before)...)
		r.hears(numbered(0, before)...)
		p.again(sent...)
		over := r.occupied()
		for n, job := range sent {
			p.replays(job, n)
		}
		p.fails(before)
		over()
		r.hears(numbered(0, before+1)...)
	})
}

// TestAlertsThatFoundTheQueueFullAreSentByTheNextController raises more alerts than can
// wait while the webhook's address does not answer.
func TestAlertsThatFoundTheQueueFullAreSentByTheNextController(t *testing.T) {
	// One is being delivered, and the others wait.
	const raised, sent = alerts.QueueSize + 10, alerts.QueueSize + 1
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		p.quiet, r.holds = true, make(chan struct{})
		failed := p.fails(numbers(0, raised)...)
		r.hears(numbered(0, 1)...)
		dropped := 0
		for _, line := range r.logged {
			if strings.HasSuffix(line, fmt.Sprintf("dropped: %d alerts already wait", alerts.QueueSize)) {
				dropped++
			}
		}
		if dropped != raised-sent {
			r.Errorf("the log has %d alerts that are dropped", dropped)
		}
		close(r.holds)
		r.hears(numbered(0, sent)...)
		for range 2 {
			p.again(failed...)
			for n, job := range failed {
				p.replays(job, n)
			}
			r.hears(numbered(0, raised)...)
		}
	})
}

// TestWhatIsRecordedAsASessionStartsStays has a job fail, and its request be refused, while the
// controller still waits for the events of another job that the hello named. The next controller
// gets that job's events again and its request too: it sends no second alert, and gives the same
// answer although the repository is registered by then.
func TestWhatIsRecordedAsASessionStartsStays(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		r.has(mine)
		named := agentprotocol.Job{JobID: agentprotocol.NewID(), Workspace: mine, Operation: "commit", LastEventID: 1, Ended: true}
		p.returns(named)
		_, replay := next[agentprotocol.JobEvents](p)
		job := agentprotocol.Job{JobID: agentprotocol.NewID(), Workspace: mine, Operation: "move-backup", LastEventID: 2, Ended: true}
		request := agentprotocol.RecordBackupRepository{JobID: job.JobID, Workspace: mine, WorkspaceID: r.idOf(mine), RepositoryID: "later", URL: "https://git.example.test/later.git"}
		p.tells(job.JobID, mine, "move-backup", 1, "state", running)
		_, refused := p.records(request)
		if refused == nil {
			r.Fatal("the record is not refused")
		}
		p.tells(job.JobID, mine, "move-backup", 2, "result", result("failed", "backup-move-failed"))
		r.hears("failed move-backup " + mine + " backup-move-failed")
		replay.with(agentprotocol.JobEventsResult{LastEventID: 1}, nil)

		r.repositories("later")
		r.stopController()
		r.startController()
		p.network.Reach(r.hosts)
		p.returns(named, job)
		for range 2 {
			_, replay := next[agentprotocol.JobEvents](p)
			replay.with(agentprotocol.JobEventsResult{LastEventID: 2}, nil)
		}
		p.tells(job.JobID, mine, "move-backup", 1, "state", running)
		p.tells(job.JobID, mine, "move-backup", 2, "result", result("failed", "backup-move-failed"))
		r.hears("failed move-backup " + mine + " backup-move-failed")
		if _, again := p.records(request); again == nil || again.Error() != refused.Error() {
			r.Errorf("again it is answered %v, and first %v", again, refused)
		}
	})
}

// TestAControllerThatCannotReadItsDataDoesNotStart starts one while each part cannot be
// read that says what an earlier controller did: which alerts it sent, which repositories
// it recorded and which creates it began.
func TestAControllerThatCannotReadItsDataDoesNotStart(t *testing.T) {
	amongPeers(t, func(r *rig) {
		db, err := sql.Open("sqlite", "file:"+r.data.Path())
		if err != nil {
			r.Fatal(err)
		}
		defer db.Close()
		starts := func() error {
			ctx, stop := context.WithCancel(r.Context())
			defer stop()
			c, err := controller.New(ctx, controller.Options{Version: "1.0.0", Data: r.data})
			if err == nil {
				stop()
				c.Wait()
			}
			return err
		}
		for _, table := range []string{"job_alerts", "recorded_jobs", "workspaces"} {
			if _, err := db.Exec(`ALTER TABLE ` + table + ` RENAME TO away`); err != nil {
				r.Fatal(err)
			}
			if starts() == nil {
				r.Errorf("it starts without %s", table)
			}
			if _, err := db.Exec(`ALTER TABLE away RENAME TO ` + table); err != nil {
				r.Fatal(err)
			}
		}
		if err := starts(); err != nil {
			r.Errorf("it does not start with all: %v", err)
		}
	})
}
