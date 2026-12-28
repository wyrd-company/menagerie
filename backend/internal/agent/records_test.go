package agent_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// moves is an operation that has the controller record the repository "new".
func moves(r *rig) agent.Operations {
	return agent.Operations{"rebuild": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
		return func(ctx context.Context, run *jobs.Run) error {
			return run.Final(func() error {
				return r.records.BackupRepository(ctx, run.JobID(), at("alpha", "old"), newBackups)
			})
		}, nil
	}}
}

// newBackups is the repository that the jobs move the backups of alpha to.
var newBackups = agentprotocol.BackupRepository{ID: "new", Name: "new", URL: "https://git.example.test/new.git"}

// recorder is the controller's part: it records once, sends the assignments, waits until
// they are stored, and answers. lose ends the session at a point of that.
type recorder struct {
	r        *rig
	asked    int
	recorded int
	refuse   *agentprotocol.Error
	lose     string
}

func (c *recorder) answer(ctx context.Context, s *agentsession.Session, p agentprotocol.Params) (agentprotocol.Result, error) {
	request := p.(agentprotocol.RecordBackupRepository)
	if request.JobID != jobA || request.Workspace != "alpha" || request.RepositoryID != newBackups.ID || request.URL != newBackups.URL {
		c.r.Errorf("the agent asks %+v", request)
	}
	c.asked++
	lose := func(point string) {
		if c.lose == point {
			c.lose = ""
			time.Sleep(time.Millisecond) // The command of the job is answered first.
			c.r.controller.End("host-a", agentprotocol.Replaced)
			<-ctx.Done()
		}
	}
	lose("before it is recorded")
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if c.refuse != nil {
		return nil, c.refuse
	}
	if c.recorded == 0 {
		c.recorded++
	}
	lose("before the assignments are sent")
	c.r.revision++
	if _, err := agentsession.Call(ctx, s, agentprotocol.Assign{Revision: c.r.revision, Assignments: []agentprotocol.Assignment{at("alpha", "new")}}); err != nil {
		return nil, err
	}
	lose("before the answer")
	return agentprotocol.RecordBackupRepositoryResult{}, ctx.Err()
}

// TestAMoveKeepsItsSlotUntilItIsRecorded loses the connection at each point between the
// job's request and its answer. The assignments are stored while the job has the slot, so
// neither waits for the other. The job asks again, is recorded once, and gives back the
// slot when the host has the new repository.
func TestAMoveKeepsItsSlotUntilItIsRecorded(t *testing.T) {
	for _, lose := range []string{"", "before it is recorded", "before the assignments are sent", "before the answer"} {
		t.Run("lost "+lose, func(t *testing.T) {
			inBubble(t, moves, func(r *rig) {
				c := &recorder{r: r, lose: lose}
				r.answer = c.answer
				s := r.session()
				command := start(jobA, "rebuild", "alpha")
				command.Assignment = at("alpha", "old")
				if _, err := ask(r, s, command); err != nil {
					r.Fatal(err)
				}
				r.session()
				job, _ := r.jobs.Get(jobA)
				<-job.Done()
				if snap := job.Snapshot(); snap.State != jobs.Succeeded || c.recorded != 1 {
					r.Fatalf("the job is %+v %+v, recorded %d times", snap, snap.Error, c.recorded)
				}
				if want := map[bool]int{true: 1, false: 2}[lose == ""]; c.asked != want {
					r.Errorf("the controller was asked %d times, not %d", c.asked, want)
				}
				if a, err := r.data.BackedUp(r.Context(), "alpha"); err != nil || a.BackupRepository.ID != "new" {
					r.Errorf("the host backs up to %+v, %v", a.BackupRepository, err)
				}
			}, func(r *rig) { r.there(at("alpha", "old")) })
		})
	}
}

// The controller has switched the repository, while the move still holds the
// slot because its agent has been unable to record the reply locally.
func TestAWorkspaceIsBusyWhileItsMoveRecordsTheReply(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations {
		operations := moves(r)
		operations["stop"] = r.waiting
		return operations
	}, func(r *rig) {
		c := &recorder{r: r}
		r.answer = c.answer
		s := r.session()
		db, err := sql.Open("sqlite", "file:"+r.data.Path())
		r.ok(err)
		defer db.Close()
		_, err = db.Exec(`CREATE TRIGGER hold_recorded BEFORE UPDATE OF recording_job ON workspaces
			WHEN old.recording_job IS NOT NULL AND new.recording_job IS NULL
			BEGIN SELECT raise(FAIL, 'test holds the local record'); END`)
		r.ok(err)
		move := start(jobA, "rebuild", "alpha")
		move.Assignment = at("alpha", "old")
		_, err = ask(r, s, move)
		r.ok(err)
		synctest.Wait()
		if _, err := r.data.BackedUp(r.Context(), "alpha"); c.recorded != 1 || !errors.Is(err, agentstore.ErrUndecided) {
			r.Fatalf("recorded %d times at the controller; agent reports %v", c.recorded, err)
		}
		job, active := r.jobs.Active("alpha")
		if !active || job.ID() != jobA {
			r.Fatal("the move no longer holds the slot")
		}
		stop := start(jobB, "stop", "alpha")
		stop.Assignment = at("alpha", "old")
		var refusal *agentprotocol.Error
		if _, err := ask(r, s, stop); !errors.As(err, &refusal) || refusal.Kind != agent.KindWorkspaceBusy || refusal.ActiveJobID != jobA {
			r.Fatalf("command during the move: %v", err)
		}
		_, err = db.Exec(`DROP TRIGGER hold_recorded`)
		r.ok(err)
		<-job.Done()
		if job.Snapshot().State != jobs.Succeeded {
			r.Fatalf("the move ended %+v", job.Snapshot())
		}
		if _, err := ask(r, s, stop); kind(err) != agent.KindWorkspaceBusy {
			r.Fatalf("a replay of the refused command: %v", err)
		}
		stop.JobID = agentprotocol.NewID()
		if _, err := ask(r, s, stop); kind(err) != agentprotocol.KindAssignmentOutdated {
			r.Fatalf("a fresh command with the old repository: %v", err)
		}
		stop.Assignment = at("alpha", "new")
		_, err = ask(r, s, stop)
		r.ok(err)
	}, func(r *rig) { r.there(at("alpha", "old")) })
}

// TestAMoveWaitsForTheConnection has no session as the job asks: it keeps the slot, no
// commit of the workspace runs, and no time limit ends it.
func TestAMoveWaitsForTheConnection(t *testing.T) {
	inBubble(t, moves, func(r *rig) {
		c := &recorder{r: r}
		r.answer = c.answer
		s := r.session()
		// The connection goes as the job begins, and comes back two hours later.
		r.welcoming = func() { time.Sleep(2 * time.Hour); r.welcoming = nil }
		r.controller.End("host-a", agentprotocol.Replaced)
		_ = s
		job, err := r.jobs.StartAs(jobA, "alpha", "move-backup", func(ctx context.Context, run *jobs.Run) error {
			return r.records.BackupRepository(ctx, run.JobID(), at("alpha", "old"), newBackups)
		})
		if err != nil {
			r.Fatal(err)
		}
		time.Sleep(time.Hour)
		if _, busy := r.jobs.Active("alpha"); !busy || c.asked != 0 {
			r.Fatalf("after an hour the job is %+v, and the controller was asked %d times", job.Snapshot(), c.asked)
		}
		if _, err := r.data.BackedUp(r.Context(), "alpha"); !errors.Is(err, agentstore.ErrUndecided) {
			r.Errorf("meanwhile the host backs up: %v", err)
		}
		<-job.Done()
		if snap := job.Snapshot(); snap.State != jobs.Succeeded || c.recorded != 1 {
			r.Errorf("the job is %+v %+v", snap, snap.Error)
		}
	}, func(r *rig) { r.there(at("alpha", "old")) })
}

// TestARefusedMoveLeavesTheRepository has the controller refuse the record: the job gets the
// refusal, and the workspace is backed up as before.
func TestARefusedMoveLeavesTheRepository(t *testing.T) {
	inBubble(t, none, func(r *rig) {
		c := &recorder{r: r, refuse: &agentprotocol.Error{Kind: "unknown-backup-repository", Message: "it was removed"}}
		r.answer = c.answer
		r.session()
		err := r.records.BackupRepository(r.Context(), jobA, at("alpha", "old"), newBackups)
		if kind(err) != "unknown-backup-repository" || c.asked != 1 {
			r.Fatalf("answered %v after %d requests", err, c.asked)
		}
		if a, err := r.data.BackedUp(r.Context(), "alpha"); err != nil || a.BackupRepository.ID != "old" {
			r.Errorf("the host backs up to %+v, %v", a.BackupRepository, err)
		}
	}, func(r *rig) { r.there(at("alpha", "old")) })
}

// TestAControllerThatFailsAtARecordIsAskedAgain has the controller answer that it failed,
// which decides nothing.
func TestAControllerThatFailsAtARecordIsAskedAgain(t *testing.T) {
	inBubble(t, none, func(r *rig) {
		c := &recorder{r: r}
		failures := 3
		r.answer = func(ctx context.Context, s *agentsession.Session, p agentprotocol.Params) (agentprotocol.Result, error) {
			if failures--; failures >= 0 {
				return nil, errors.New("the disk is full")
			}
			return c.answer(ctx, s, p)
		}
		r.session()
		if err := r.records.BackupRepository(r.Context(), jobA, at("alpha", "old"), newBackups); err != nil || c.recorded != 1 {
			r.Errorf("answered %v, recorded %d times", err, c.recorded)
		}
	}, func(r *rig) { r.there(at("alpha", "old")) })
}

// TestAProcessThatStopsWhileItWaitsLeavesTheRepositoryUnknown stops the agent between its
// request and the answer. The next process neither commits nor takes a command for the
// workspace until the assignments of its session say which repository it has.
func TestAProcessThatStopsWhileItWaitsLeavesTheRepositoryUnknown(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"stop": r.waiting} }, func(r *rig) {
		s := r.session()
		if _, err := r.data.BackedUp(r.Context(), "alpha"); !errors.Is(err, agentstore.ErrUndecided) {
			r.Errorf("the next process backs up: %v", err)
		}
		command := start(jobA, "stop", "alpha")
		command.Assignment = at("alpha", "old")
		if _, err := ask(r, s, command); kind(err) != agentprotocol.KindAssignmentOutdated {
			r.Errorf("a command before the assignments: %v", err)
		}
		r.assign(at("alpha", "new"))
		if a, err := r.data.BackedUp(r.Context(), "alpha"); err != nil || a.BackupRepository.ID != "new" {
			r.Errorf("the host backs up to %+v, %v", a.BackupRepository, err)
		}
		command.Assignment = at("alpha", "new")
		if _, err := ask(r, s, command); err != nil {
			r.Errorf("a command after them: %v", err)
		}
	}, func(r *rig) {
		r.there(at("alpha", "old"))
		// An earlier process of the agent: its context ends while it waits for a session.
		ctx, stop := context.WithCancel(context.Background())
		records := agent.NewRecords()
		agent.New(ctx, agent.Options{Data: r.data, Records: records, Jobs: jobs.NewManager(ctx, jobs.Options{}), HostRequests: agent.HostRequests{Root: r.root}})
		stopped := make(chan error, 1)
		go func() { stopped <- records.BackupRepository(ctx, jobB, at("alpha", "old"), newBackups) }()
		synctest.Wait()
		stop()
		if err := <-stopped; !errors.Is(err, context.Canceled) {
			r.Errorf("the earlier process: %v", err)
		}
	})
}
