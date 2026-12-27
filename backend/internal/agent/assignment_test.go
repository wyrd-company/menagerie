package agent_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

func text(s string) *string { return &s }

func at(name, repository string) agentprotocol.Assignment {
	a := assignment(name)
	a.BackupRepository = &agentprotocol.BackupRepository{ID: repository, Name: repository, URL: "https://git.example.test/" + repository + ".git"}
	return a
}

// TestAnAssignIsStoredOnce repeats an assign after its reply was lost with the session, and
// sends one that is older: each is answered with the revision that is stored, and the
// hello names it.
func TestAnAssignIsStoredOnce(t *testing.T) {
	inBubble(t, none, func(r *rig) {
		s := r.session()
		if s.Hello().AssignmentRevision != 0 {
			r.Errorf("the first hello has the assignments %d", s.Hello().AssignmentRevision)
		}
		first := agentprotocol.Assign{Revision: 7, Assignments: []agentprotocol.Assignment{at("alpha", "one")}}
		release := r.busy()
		lost := make(chan error, 1)
		go func() { lost <- second(ask(r, s, first)) }()
		synctest.Wait()
		r.controller.End("host-a", agentprotocol.Replaced)
		if err := <-lost; !errors.Is(err, agentsession.ErrEnded) {
			r.Fatalf("the first: %v", err)
		}
		release()
		s = r.session()
		for range 2 {
			if got, err := ask(r, s, first); err != nil || got != `{"revision":7}` {
				r.Errorf("again: %s, %v", got, err)
			}
			if got, err := ask(r, s, agentprotocol.Assign{Revision: 6, Assignments: []agentprotocol.Assignment{at("alpha", "older")}}); err != nil || got != `{"revision":7}` {
				r.Errorf("an older one: %s, %v", got, err)
			}
			if a, err := r.data.Assignment(r.Context(), "alpha"); err != nil || a.BackupRepository.ID != "one" {
				r.Errorf("the agent has %+v, %v", a.BackupRepository, err)
			}
			if s = r.again(); s.Hello().AssignmentRevision != 7 {
				r.Errorf("the hello has the assignments %d", s.Hello().AssignmentRevision)
			}
		}
		if got, err := ask(r, s, agentprotocol.Assign{Revision: 8}); err != nil || got != `{"revision":8}` {
			r.Errorf("the next: %s, %v", got, err)
		}
		if _, err := r.data.Assignment(r.Context(), "alpha"); !errors.Is(err, agentstore.ErrNotAssigned) {
			r.Errorf("a workspace that is no longer assigned: %v", err)
		}
	}, func(r *rig) { r.makes("alpha") })
}

// TestAnOutdatedAssignmentDecidesNothing sends a start-job with what a workspace had
// before a job changed it, for each part a job can change. The agent reports what the
// controller lacks before it refuses.
func TestAnOutdatedAssignmentDecidesNothing(t *testing.T) {
	before := func() agentprotocol.Assignment {
		a := at("alpha", "old")
		a.Template = &agentprotocol.Template{ID: "kit", Source: kit}
		a.Applied = &agentprotocol.AppliedVersion{Version: text("1.0.0"), Commit: text(commit1)}
		a.SelectionRevision, a.Values = 2, map[string]string{"name": "alpha"}
		return a
	}
	named := func(r *rig, names []string, key string) {
		_, err := r.data.NameFor(r.Context(), agentprotocol.Assignment{Workspace: "alpha"}, names, key)
		r.ok(err)
	}
	for name, c := range map[string]struct {
		// change is what happened since on the host, and present what the controller has once
		// it knows.
		change  func(r *rig)
		present func(a *agentprotocol.Assignment)
		command func(a *agentprotocol.Assignment)
		// reported says that the host has something the controller has to be told.
		outdated, reported bool
	}{
		"the repository": {change: func(r *rig) { a := before(); a.BackupRepository.ID = "new"; r.assign(a) },
			present: func(a *agentprotocol.Assignment) { a.BackupRepository.ID = "new" }, outdated: true},
		"no repository any more": {change: func(r *rig) { a := before(); a.BackupRepository = nil; r.assign(a) },
			present: func(a *agentprotocol.Assignment) { a.BackupRepository = nil }, outdated: true},
		"the selection": {change: func(r *rig) { a := before(); a.SelectionRevision = 3; r.assign(a) },
			present: func(a *agentprotocol.Assignment) { a.SelectionRevision = 3 }, outdated: true},
		"the applied version": {change: func(r *rig) { r.applies("alpha", kit, "1.1.0", commit2) },
			present: func(a *agentprotocol.Assignment) {
				a.Applied = &agentprotocol.AppliedVersion{Version: text("1.1.0"), Commit: text(commit2)}
			}, outdated: true, reported: true},
		"another version of the same commit": {change: func(r *rig) { r.applies("alpha", kit, "v1.0.1", commit1) },
			present: func(a *agentprotocol.Assignment) { a.Applied.Version = text("1.0.1") }, outdated: true, reported: true},
		"a commit without a version": {change: func(r *rig) { r.applies("alpha", kit, "main", commit2) },
			present: func(a *agentprotocol.Assignment) { a.Applied = &agentprotocol.AppliedVersion{Commit: text(commit2)} }, outdated: true, reported: true},
		"another template": {change: func(r *rig) { r.applies("alpha", "gh:example-org/other", "1.0.0", commit1) },
			present: func(a *agentprotocol.Assignment) { a.Applied = nil }, outdated: true, reported: true},
		"a value": {change: func(r *rig) { named(r, []string{"team"}, "") },
			present: func(a *agentprotocol.Assignment) { a.Values["team"] = "alpha" }, outdated: true, reported: true},
		"the key": {change: func(r *rig) { named(r, nil, "workspaces/alpha") },
			present: func(a *agentprotocol.Assignment) { a.XolotlKey = text("workspaces/alpha") }, outdated: true, reported: true},
		// The controller is the first to know what a manager changed.
		"nothing, and the command has a newer selection": {command: func(a *agentprotocol.Assignment) { a.SelectionRevision = 3 }},
		"nothing, and the command has a new credential": {command: func(a *agentprotocol.Assignment) {
			a.BackupRepository.Credential = &agentprotocol.Credential{SSHKey: "k"}
		}},
		// What the controller knows less of is not older: its checks found no tag there.
		"nothing, and the controller knows no version": {command: func(a *agentprotocol.Assignment) { a.Applied.Version = nil }},
		"the applied record cannot be read": {change: func(r *rig) {
			r.ok(os.WriteFile(filepath.Join(r.folder("alpha"), applied.FileName), []byte("{"), 0o644))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"rebuild": r.waiting} }, func(r *rig) {
				s := r.session()
				r.reports()
				if c.change != nil {
					c.change(r)
				}
				r.reports()
				command := start(jobA, "rebuild", "alpha")
				command.Assignment = before()
				if c.command != nil {
					c.command(&command.Assignment)
				}
				_, err := ask(r, s, command)
				if !c.outdated {
					if err != nil {
						r.Error(err)
					}
					return
				}
				if kind(err) != agentprotocol.KindAssignmentOutdated || len(r.jobs.All()) != 0 {
					r.Fatalf("answered %v, and %d jobs run", err, len(r.jobs.All()))
				}
				if got := said(r.reports()); (got == "alpha=no-container") != c.reported {
					r.Errorf("with the refusal it reports %q", got)
				}
				present := command
				present.Assignment = before()
				c.present(&present.Assignment)
				if _, err := ask(r, s, present); err != nil {
					r.Errorf("the command with the present assignment: %v", err)
				}
				// It is decided now, whatever a repetition says.
				if _, err := ask(r, s, command); err != nil || len(r.jobs.All()) != 1 {
					r.Errorf("the command again: %v, and %d jobs run", err, len(r.jobs.All()))
				}
			}, func(r *rig) {
				r.applies("alpha", kit, "1.0.0", commit1)
				r.assigned(before())
			})
		})
	}
}

// TestACommandCanBeNewerThanTheAssignments creates a workspace that the agent has not been
// assigned yet: the command came first.
func TestACommandCanBeNewerThanTheAssignments(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"create": r.waiting} }, func(r *rig) {
		command := create(jobA)
		command.Assignment = at("alpha", "one")
		if _, err := ask(r, r.session(), command); err != nil {
			r.Error(err)
		}
	})
}

// TestAnAssignmentHoldsAsTheJobTakesTheSlot has a job that moves the backups end
// after the agent looked at the assignment of a rebuild, and before that takes the slot.
func TestAnAssignmentHoldsAsTheJobTakesTheSlot(t *testing.T) {
	checks := 0
	inBubble(t, func(r *rig) agent.Operations {
		return agent.Operations{
			"start": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
				return func(context.Context, *jobs.Run) error { <-r.release; r.assigned(at("alpha", "new")); return nil }, nil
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
		first, second := start(jobA, "start", "alpha"), start(jobB, "rebuild", "alpha")
		first.Assignment, second.Assignment = at("alpha", "old"), at("alpha", "old")
		if _, err := ask(r, s, first); err != nil {
			r.Fatal(err)
		}
		if _, err := ask(r, s, second); kind(err) != agentprotocol.KindAssignmentOutdated {
			r.Errorf("answered %v", err)
		}
		if all := r.jobs.All(); len(all) != 1 {
			r.Errorf("%d jobs ran", len(all))
		}
	}, func(r *rig) { r.there(at("alpha", "old")) })
}

// TestAnAssignmentThatCannotBeReadDecidesNothing has the host's data in use as a command
// comes, by this process or by another, for a while and until the session ends.
func TestAnAssignmentThatCannotBeReadDecidesNothing(t *testing.T) {
	for name, holds := range map[string]func(r *rig) (release func()){"slow": (*rig).busy, "busy": (*rig).locked} {
		t.Run(name, func(t *testing.T) { testAnAssignmentThatCannotBeRead(t, holds) })
	}
}

func testAnAssignmentThatCannotBeRead(t *testing.T, holds func(r *rig) (release func())) {
	inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"stop": r.waiting} }, func(r *rig) {
		s := r.session()
		asked := make(chan error, 1)
		release := holds(r)
		defer func() { release() }()
		go func() { asked <- second(ask(r, s, start(jobA, "stop", "alpha"))) }()
		time.Sleep(10 * time.Second)
		if len(asked) > 0 {
			r.Fatalf("answered %v", <-asked)
		}
		release()
		if err := <-asked; err != nil {
			r.Errorf("answered %v", err)
		}
		release = holds(r)
		go func() { asked <- second(ask(r, s, start(jobB, "stop", "beta"))) }()
		time.Sleep(10 * time.Second)
		r.controller.End("host-a", agentprotocol.Replaced)
		if err := <-asked; !errors.Is(err, agentsession.ErrEnded) {
			r.Errorf("answered %v", err)
		}
		release()
		if _, err := ask(r, r.session(), start(jobB, "stop", "beta")); err != nil {
			r.Errorf("the command again: %v", err)
		}
	})
}

// TestAHelloNamesWhatAnEarlierSessionLeft ends a session while the agent still decides a
// start-job, at each point of it. The next hello comes after that is over: it names the
// job, or no job of that command ever starts.
func TestAHelloNamesWhatAnEarlierSessionLeft(t *testing.T) {
	for _, during := range []string{"the check of the assignment", "the check of the host", "the start"} {
		t.Run(during, func(t *testing.T) {
			inBubble(t, func(r *rig) agent.Operations {
				return agent.Operations{"stop": func(ctx context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
					if during == "the check of the host" {
						<-ctx.Done()
						// It does not notice, and goes on for longer than the session.
						time.Sleep(time.Minute)
					}
					return r.waiting(ctx, command)
				}}
			}, func(r *rig) {
				s := r.session()
				release := func() {}
				if during == "the check of the assignment" {
					release = r.busy()
				}
				asked := make(chan error, 1)
				go func() { asked <- second(ask(r, s, start(jobA, "stop", "alpha"))) }()
				synctest.Wait()
				r.controller.End("host-a", agentprotocol.Replaced)
				go func() { time.Sleep(30 * time.Second); release() }()
				if err := <-asked; during != "the start" && !errors.Is(err, agentsession.ErrEnded) {
					r.Errorf("answered %v", err)
				}
				s = r.session()
				named, running := len(s.Hello().Jobs) == 1, len(r.jobs.All()) == 1
				if named != running {
					r.Fatalf("the hello names %+v, and %d jobs run", s.Hello().Jobs, len(r.jobs.All()))
				}
				time.Sleep(time.Hour)
				if later := len(r.jobs.All()) == 1; later != named {
					r.Errorf("a job of the earlier session started after the hello")
				}
				close(r.release)
			}, func(r *rig) { r.assigned(assignment("alpha")) })
		})
	}
}
