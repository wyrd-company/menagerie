package controller_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// These tests have a job move the backups of a workspace between the agent and the
// controller themselves, over a network that loses each line of that in turn.

// moving is a workspace that backs up to old, and a job that moves its backups to new.
type moving struct {
	*rig
	old, new store.BackupRepository
	job      string
	// did is what the job's record came to.
	did chan error
	// moved is the ID of the workspace.
	moved string
}

// moves runs a test on a job that is about to ask for its record.
func moves(t *testing.T, test func(m *moving)) {
	inBubble(t, func(r *rig) {
		r.has("alpha")
		repositories := r.repositories("old", "new")
		m := &moving{rig: r, old: repositories[0], new: repositories[1], did: make(chan error, 1)}
		r.backsUp("alpha", m.old)
		synctest.Wait()
		if got := m.backsUpTo(); got != m.old.ID {
			r.Fatalf("the host backs up to %s before the move", got)
		}
		m.moved = r.idOf("alpha")
		m.job = r.start("move-backup", "alpha").ID()
		test(m)
	})
}

// asks has the job do its last step, as a move does, and end. It returns when nothing moves.
func (m *moving) asks() {
	m.Helper()
	records, ctx := m.records, m.context
	m.script("alpha") <- func(run *jobs.Run) (bool, error) {
		err := run.Final(func() error {
			return records.BackupRepository(ctx, run.JobID(), agentprotocol.Assignment{Workspace: "alpha", WorkspaceID: m.moved}, controller.BackupRepository(m.new))
		})
		m.did <- err
		return true, err
	}
	synctest.Wait()
}

// backsUpTo is the repository that the host commits to, or why it does not.
func (m *moving) backsUpTo() string {
	m.Helper()
	a, err := m.own.BackedUp(m.Context(), "alpha")
	switch {
	case errors.Is(err, agentstore.ErrUndecided):
		return "undecided"
	case err != nil:
		return err.Error()
	case a.BackupRepository == nil:
		return "none"
	}
	return a.BackupRepository.ID
}

// recorded is the repository that the controller has recorded, and how many of the host's
// jobs asked for one.
func (m *moving) recorded() (id string, records int) {
	m.Helper()
	b, _, err := m.data.WorkspaceBackupRepository(m.Context(), "alpha")
	if err != nil {
		m.Fatal(err)
	}
	all, err := m.data.JobRecords(m.Context())
	if err != nil {
		m.Fatal(err)
	}
	return b.ID, len(all)
}

// after names the lines that go over the connection from the job's request to its answer, in
// their order, with what has been recorded and stored once each is lost.
var after = []struct {
	lost     string
	from     agentprotocol.Side
	method   string
	recorded string
}{
	{lost: "nothing", recorded: "new"},
	{"the request", agentprotocol.Agent, "record-backup-repository", "old"},
	{"the assignments", agentprotocol.Controller, "assign", "new"},
	{"that they are stored", agentprotocol.Agent, "assign", "new"},
	{"the answer", agentprotocol.Controller, "record-backup-repository", "new"},
}

// TestAMovedRepositoryIsRecordedOnce loses each line between a move's request and its answer.
// While the job waits it keeps the slot and nothing of the workspace is committed, also
// once the controller has recorded the move. The job then asks again, and gets the same
// answer. What was recorded since then stays.
func TestAMovedRepositoryIsRecordedOnce(t *testing.T) {
	for _, c := range after {
		for _, moved := range []bool{false, true} {
			if moved && (c.recorded != "new" || c.method == "") {
				continue // Nothing can come between.
			}
			t.Run(fmt.Sprintf("lost %s, and moved since %v", c.lost, moved), func(t *testing.T) {
				moves(t, func(m *moving) {
					if c.method != "" {
						m.lose(c.from, c.method)
					}
					m.asks()
					if c.method != "" {
						if len(m.did) > 0 {
							m.Fatalf("the record came to %v", <-m.did)
						}
						if got := m.backsUpTo(); got != "undecided" {
							m.Errorf("meanwhile the host backs up to %s", got)
						}
						if _, busy := m.jobs.Active("alpha"); !busy {
							m.Error("the job has given back the slot")
						}
						if got, n := m.recorded(); got != c.recorded || n != map[string]int{"old": 0, "new": 1}[c.recorded] {
							m.Errorf("recorded is %s, for %d jobs", got, n)
						}
						if moved {
							m.backsUp("alpha", m.old)
						}
						time.Sleep(3 * time.Hour)
						m.connect()
					}
					if len(m.did) == 0 {
						m.Fatal("the job still waits")
					}
					if err := <-m.did; err != nil {
						m.Errorf("the record came to %v", err)
					}
					want := m.new.ID
					if moved {
						want = m.old.ID
					}
					if got, n := m.recorded(); got != want || n != 1 {
						m.Errorf("recorded is %s, for %d jobs", got, n)
					}
					if got := m.backsUpTo(); got != want {
						m.Errorf("the host backs up to %s, not %s", got, want)
					}
					m.whole(m.job)
					if job, _ := m.hosts.Get(m.job); job.Snapshot().State != jobs.Succeeded {
						m.Errorf("the job is %s", text(job.Snapshot()))
					}
					asked := m.network.Sent(agentprotocol.Agent, `"method":"record-backup-repository"`)
					if want := map[bool]int{true: 1, false: 2}[c.method == ""]; len(asked) != want {
						m.Errorf("the controller was asked %d times, not %d", len(asked), want)
					}
					m.hears()
				})
			})
		}
	}
}

// TestARefusedRecordStaysRefused has the repository of a move removed before the job asks, and
// the refusal lost. The repository is registered again before the job repeats its request,
// which is refused as the first was, and the workspace backs up as before.
func TestARefusedRecordStaysRefused(t *testing.T) {
	for name, lost := range map[string]bool{"heard": false, "lost": true} {
		t.Run(name, func(t *testing.T) {
			moves(t, func(m *moving) {
				if err := m.data.RemoveBackupRepository(m.Context(), m.new.ID); err != nil {
					m.Fatal(err)
				}
				if lost {
					m.lose(agentprotocol.Controller, "record-backup-repository")
				}
				m.asks()
				if lost {
					m.repositories("new")
					m.connect()
				}
				var refused *agentprotocol.Error
				if err := <-m.did; !errors.As(err, &refused) || refused.Kind != "unknown-backup-repository" {
					m.Errorf("the record came to %v", err)
				}
				if got, n := m.recorded(); got != m.old.ID || n != 1 {
					m.Errorf("recorded is %s, for %d jobs", got, n)
				}
				if got := m.backsUpTo(); got != m.old.ID {
					m.Errorf("the host backs up to %s", got)
				}
				m.whole(m.job)
				m.stopController()
				m.startController()
				m.connect()
				m.whole(m.job)
				if job, _ := m.hosts.Get(m.job); job.Snapshot().State != jobs.Failed {
					m.Errorf("the job is %s", text(job.Snapshot()))
				}
			})
		})
	}
}

// TestAMoveToARegistrationThatWasReplacedIsRefused has the repository of a move removed after
// the job verified it, and registered again at the same URL, with a credential of its own by
// then: the job verified the first, so its record is refused, a repetition too, and the
// workspace backs up on both sides as before.
func TestAMoveToARegistrationThatWasReplacedIsRefused(t *testing.T) {
	for name, lost := range map[string]bool{"heard": false, "lost": true} {
		t.Run(name, func(t *testing.T) {
			moves(t, func(m *moving) {
				if err := m.data.RemoveBackupRepository(m.Context(), m.new.ID); err != nil {
					m.Fatal(err)
				}
				if again := m.repositories("new")[0]; again.ID == m.new.ID || again.URL != m.new.URL {
					m.Fatalf("the repository is registered again as %+v", again)
				}
				if lost {
					m.lose(agentprotocol.Controller, "record-backup-repository")
				}
				m.asks()
				if lost {
					m.connect()
				}
				var refused *agentprotocol.Error
				if err := <-m.did; !errors.As(err, &refused) || refused.Kind != "unknown-backup-repository" {
					m.Errorf("the record came to %v", err)
				}
				if got, n := m.recorded(); got != m.old.ID || n != 1 {
					m.Errorf("recorded is %s, for %d jobs", got, n)
				}
				if got := m.backsUpTo(); got != m.old.ID {
					m.Errorf("the host backs up to %s", got)
				}
				m.whole(m.job)
			})
		})
	}
}

// TestAMoveWhoseAgentRestartsIsAsRecorded has the agent's process end while its job waits for
// the answer, with each line lost before. The next process backs up nothing of the
// workspace until the controller has told it the repository. A job whose record the
// controller has did what it was to do: it is shown as succeeded, and nobody is alerted.
func TestAMoveWhoseAgentRestartsIsAsRecorded(t *testing.T) {
	for _, c := range after[1:] {
		for name, restarts := range map[string]func(m *moving){
			"the agent restarts": func(*moving) {},
			// The next controller knows the job from its agent, if from anything.
			"the controller restarted before": func(m *moving) {
				m.stopController()
				m.startController()
			},
		} {
			t.Run("lost "+c.lost+"/"+name, func(t *testing.T) {
				moves(t, func(m *moving) {
					m.lose(c.from, c.method)
					m.asks()
					restarts(m)
					m.stopAgent()
					if err := <-m.did; !errors.Is(err, context.Canceled) {
						m.Errorf("the record came to %v", err)
					}
					// The process that comes next is not connected yet.
					m.startAgent()
					synctest.Wait()
					if got := m.backsUpTo(); got != "undecided" {
						m.Errorf("the next process backs up to %s before it is told where", got)
					}
					m.connect()
					want := map[string]string{"old": m.old.ID, "new": m.new.ID}[c.recorded]
					if got, _ := m.recorded(); got != want {
						m.Errorf("recorded is %s, not %s", got, want)
					}
					if got := m.backsUpTo(); got != want {
						m.Errorf("the next process backs up to %s, not %s", got, want)
					}
					job, shown := m.hosts.Get(m.job)
					if name != "the agent restarts" {
						if shown {
							m.Errorf("a job that nobody names is %s", text(job.Snapshot()))
						}
						return
					}
					if c.recorded == "new" {
						if job.Snapshot().State != jobs.Succeeded || job.Snapshot().Error != nil {
							m.Errorf("the job is %s", text(job.Snapshot()))
						}
						m.hears()
						return
					}
					if job.Snapshot().State != jobs.Failed {
						m.Errorf("the job is %s", text(job.Snapshot()))
					}
					m.hears("failed move-backup alpha agent-restarted")
				})
			})
		}
	}
}

// TestAJobThatIsRecordedHasSucceeded has the end of a recorded job come as a failure: its
// agent's process was ending. A controller that starts again shows it in the same way,
// and forgets the record with the agent's process.
func TestAJobThatIsRecordedHasSucceeded(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		p.quiet = true
		r.has(mine)
		to := r.repositories("new")[0]
		job := agentprotocol.Job{JobID: agentprotocol.NewID(), Workspace: mine, Operation: "move-backup", LastEventID: 2, Ended: true}
		p.tells(job.JobID, mine, "move-backup", 1, "state", running)
		if _, err := p.records(agentprotocol.RecordBackupRepository{JobID: job.JobID, Workspace: mine, WorkspaceID: r.idOf(mine), RepositoryID: to.ID, URL: to.URL}); err != nil {
			r.Fatal(err)
		}
		shows := func(when string) {
			r.Helper()
			p.tells(job.JobID, mine, "move-backup", 2, "result", result("failed", "interrupted"))
			if got, ok := r.hosts.Get(job.JobID); !ok || got.Snapshot().State != jobs.Succeeded || got.Snapshot().Error != nil {
				r.Errorf("%s the job is %s", when, text(got.Snapshot()))
			}
			r.hears()
		}
		shows("at once")
		p.again(job)
		p.tells(job.JobID, mine, "move-backup", 1, "state", running)
		shows("at the next controller")
		p.restarts()
		if left, err := r.data.JobRecords(r.Context()); err != nil || len(left) != 0 {
			r.Errorf("the records are %+v, %v", left, err)
		}
	})
}

// TestARefusalOfARecordIsKept has an agent ask for a repository that is registered only after
// that. The job gets the answer that it had, on which its agent may have acted.
func TestARefusalOfARecordIsKept(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		r.has(mine)
		request := agentprotocol.RecordBackupRepository{JobID: agentprotocol.NewID(), Workspace: mine, WorkspaceID: r.idOf(mine), RepositoryID: "later", URL: "https://git.example.test/later.git"}
		_, err := p.records(request)
		var refused *agentprotocol.Error
		if !errors.As(err, &refused) || refused.Kind != "unknown-backup-repository" {
			r.Fatalf("answered %v", err)
		}
		if b := r.repositories("later")[0]; b.ID != request.RepositoryID || b.URL != request.URL {
			r.Fatalf("registered as %+v", b)
		}
		if _, again := p.records(request); again == nil || again.Error() != err.Error() {
			r.Errorf("again it is answered %v, and first %v", again, err)
		}
		if b, has, err := r.data.WorkspaceBackupRepository(r.Context(), mine); err != nil || has {
			r.Errorf("the workspace backs up to %s, %v", b.ID, err)
		}
	})
}

// TestARecordIsOfTheWorkspaceThatWasMoved has another folder come in the place of the workspace
// before the controller hears that its backups moved. The one that has the name by then does not
// get the backup repository, in which the branch of that name has the backups of the one that
// is gone.
func TestARecordIsOfTheWorkspaceThatWasMoved(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		r.has(mine)
		to := r.repositories("new")[0]
		moved := r.idOf(mine)
		p.sends(agentprotocol.WorkspaceReport{Report: agentprotocol.ReportedWorkspace{Workspace: mine, State: "stopped", EndedWorkspaceID: &moved}})
		if now := r.idOf(mine); now == "" || now == moved {
			r.Fatalf("the name is of the workspace %q, and %s has ended", now, moved)
		}
		request := agentprotocol.RecordBackupRepository{JobID: agentprotocol.NewID(), Workspace: mine, WorkspaceID: moved, RepositoryID: to.ID, URL: to.URL}
		for range 2 {
			var refused *agentprotocol.Error
			if _, err := p.records(request); !errors.As(err, &refused) || refused.Kind != "workspace-not-found" {
				r.Errorf("answered %v", err)
			}
		}
		if b, ok, err := r.data.WorkspaceBackupRepository(r.Context(), mine); err != nil || ok {
			r.Errorf("the workspace that has the name backs up to %+v, %v", b, err)
		}
	})
}

// TestARecordIsOfAWorkspaceOfItsHost has an agent ask for a workspace of another host, and
// again when its own host has the name. The job gets the answer that it had.
func TestARecordIsOfAWorkspaceOfItsHost(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		r.has("alpha")
		repositories := r.repositories("old", "new")
		r.backsUp("alpha", repositories[0])
		request := agentprotocol.RecordBackupRepository{JobID: agentprotocol.NewID(), Workspace: "alpha", WorkspaceID: r.idOf("alpha"), RepositoryID: repositories[1].ID, URL: repositories[1].URL}
		_, err := p.records(request)
		var refused *agentprotocol.Error
		if !errors.As(err, &refused) || refused.Kind != "workspace-not-found" {
			r.Errorf("answered %v", err)
		}
		if b, _, err := r.data.WorkspaceBackupRepository(r.Context(), "alpha"); err != nil || b.ID != repositories[0].ID {
			r.Errorf("the other host's workspace backs up to %s, %v", b.ID, err)
		}
		if err := r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.RemoveWorkspace("alpha") }); err != nil {
			r.Fatal(err)
		}
		p.sends(agentprotocol.WorkspaceReport{Report: agentprotocol.ReportedWorkspace{Workspace: "alpha", State: "stopped"}})
		if on, err := r.data.Host(r.Context(), "alpha"); err != nil || on != otherHost {
			r.Fatalf("alpha is on %s, %v", on, err)
		}
		if _, again := p.records(request); again == nil || again.Error() != err.Error() {
			r.Errorf("again it is answered %v, and first %v", again, err)
		}
		if b, has, err := r.data.WorkspaceBackupRepository(r.Context(), "alpha"); err != nil || has {
			r.Errorf("the workspace backs up to %s, %v", b.ID, err)
		}
	})
}

// assigned are the names in the last document that the agent stored.
func (r *rig) assigned(names ...string) []string {
	r.Helper()
	var out []string
	for _, name := range names {
		if _, err := r.own.Assignment(r.Context(), name); err == nil {
			out = append(out, name)
		} else if !errors.Is(err, agentstore.ErrNotAssigned) {
			r.Fatal(err)
		}
	}
	return out
}

// TestTheAssignmentsAreStoredThoughALineIsLost loses the document and the answer to it, as the
// first of a session and as a later one. The next session sends a newer document, also
// when nothing changed, and one that the agent has is not sent again.
func TestTheAssignmentsAreStoredThoughALineIsLost(t *testing.T) {
	for name, from := range map[string]agentprotocol.Side{"the document": agentprotocol.Controller, "the answer": agentprotocol.Agent} {
		for when, first := range map[string]bool{"as a session begins": true, "later": false} {
			t.Run(name+" "+when, func(t *testing.T) {
				inBubble(t, func(r *rig) {
					if first {
						r.network.Cut()
						synctest.Wait()
					}
					r.lose(from, "assign")
					r.has("alpha")
					if first {
						r.network.Restore()
						time.Sleep(time.Minute)
					}
					synctest.Wait()
					if got := r.assigned("alpha"); (len(got) == 1) != (from == agentprotocol.Agent) {
						r.Errorf("the agent has the assignments of %q", got)
					}
					before, err := r.own.Revision(r.Context())
					if err != nil {
						r.Fatal(err)
					}
					r.connect()
					if got := r.assigned("alpha"); len(got) != 1 {
						r.Error("the agent does not have the assignment")
					}
					now, err := r.own.Revision(r.Context())
					if err != nil || now <= before {
						r.Errorf("the document %d follows %d: %v", now, before, err)
					}
					sent := len(r.network.Sent(agentprotocol.Controller, `"method":"assign"`))
					r.has("alpha")
					time.Sleep(time.Hour)
					if again := len(r.network.Sent(agentprotocol.Controller, `"method":"assign"`)); again != sent {
						r.Errorf("%d documents say nothing new", again-sent)
					}
				})
			})
		}
	}
}

// TestTheAssignmentsAreNumberedAboveTheAgents has an agent with the document of a database that
// is lost, whose number is above those of the present one.
func TestTheAssignmentsAreNumberedAboveTheAgents(t *testing.T) {
	inBubble(t, func(r *rig) {
		r.network.Cut()
		synctest.Wait()
		if _, _, err := r.own.Assign(r.Context(), 4000, []agentprotocol.Assignment{{Workspace: "gone", Role: agentprotocol.RoleActive}}, "an earlier process"); err != nil {
			r.Fatal(err)
		}
		r.has("alpha")
		r.connect()
		if got := r.assigned("alpha", "gone"); !slices.Equal(got, []string{"alpha"}) {
			r.Errorf("the agent has the assignments of %q", got)
		}
		if revision, err := r.own.Revision(r.Context()); err != nil || revision != 4001 {
			r.Errorf("the document has the number %d, %v", revision, err)
		}
	})
}

// TestADocumentThatCannotBeSentIsTriedWithPauses has assignments that no message can carry. Each
// try numbers a document, which changes the data, and that is no reason for the next.
func TestADocumentThatCannotBeSentIsTriedWithPauses(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		r.has(mine)
		synctest.Wait()
		before := p.assigned.Revision
		selects := func(policies ...string) {
			if err := r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.SetCreateSelection(mine, policies, policies) }); err != nil {
				r.Fatal(err)
			}
		}
		// No message has what is not UTF-8.
		selects("\xff")
		time.Sleep(time.Minute)
		selects("read")
		time.Sleep(time.Minute)
		synctest.Wait()
		if a := p.assigned.Assignments; len(a) != 1 || !slices.Equal(a[0].Policies, []string{"read"}) {
			r.Fatalf("the agent has %s", text(a))
		}
		if tries := p.assigned.Revision - before; tries < 2 || tries > 20 {
			r.Errorf("the document that is sent is the %dth", tries)
		}
	})
}

// TestADocumentThatTheAgentDidNotStoreIsSentAgain has the agent fail at the assignments, which
// then say nothing new.
func TestADocumentThatTheAgentDidNotStoreIsSentAgain(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		failures := 3
		p.assigns = func(assign agentprotocol.Assign) (agentprotocol.Result, error) {
			if failures--; failures >= 0 {
				return nil, errors.New("the disk is full")
			}
			p.assigned = assign
			return agentprotocol.AssignResult{Revision: assign.Revision}, nil
		}
		r.has(mine)
		time.Sleep(time.Minute)
		synctest.Wait()
		if a := p.assigned.Assignments; len(a) != 1 || a[0].Workspace != mine || failures != -1 {
			r.Errorf("after %d failures the agent has %s", 3-failures, text(a))
		}
	})
}

// TestTwoCreatesOfOneNameOnTwoHostsGiveOneWorkspace asks for both at once.
func TestTwoCreatesOfOneNameOnTwoHostsGiveOneWorkspace(t *testing.T) {
	amongPeers(t, func(r *rig) {
		peers := map[string]*peer{controllertest.Host: r.peerOn(controllertest.Host), otherHost: r.peerOn(otherHost)}
		for range 20 {
			asked := map[string]chan started{}
			begin := make(chan struct{})
			for host := range peers {
				answered, command := make(chan started, 1), r.command("create", sample)
				asked[host], command.Host = answered, host
				go func() {
					<-begin
					job, err := r.hosts.Start(r.Context(), command)
					answered <- started{job, err}
				}()
			}
			synctest.Wait()
			close(begin)
			synctest.Wait()
			var on string
			for host, p := range peers {
				if len(p.asked) == 0 {
					if s := <-asked[host]; !errors.Is(s.err, store.ErrExists) {
						r.Fatalf("the create on %s gets %+v", host, s)
					}
					continue
				}
				if on != "" {
					r.Fatal("both hosts create the workspace")
				}
				on = host
			}
			if on == "" {
				r.Fatal("no host creates the workspace")
			}
			if has, err := r.data.Host(r.Context(), sample); err != nil || has != on {
				r.Fatalf("the workspace is on %q, not on %s: %v", has, on, err)
			}
			start, a := next[agentprotocol.StartJob](peers[on])
			a.with(nil, &agentprotocol.Error{Kind: "backup-failed", Message: "refused"})
			if s := <-asked[on]; s.err == nil || start.Assignment.Workspace != sample || r.exists(sample) {
				r.Fatalf("the refused create gets %+v", s)
			}
		}
	})
}
