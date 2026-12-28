package agent_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// These tests have the workspace root be away, or another folder in its place, and folders
// come and go in it.

// replaced puts another folder in the place of the workspace root, with these folders in it,
// and returns what puts the root back.
func (r *rig) replaced(folders ...string) (back func()) {
	r.Helper()
	root := r.root.Path()
	away := root + ".away"
	r.ok(os.Rename(root, away), os.Mkdir(root, 0o755))
	r.makes(folders...)
	return func() { r.ok(os.RemoveAll(root), os.Rename(away, root)) }
}

// TestAbsenceCountsOnlyInTheHostsRoot has another folder in the place of the workspace root.
// One that has none of the host's workspaces, as a mountpoint has while its mount is
// missing, is not the root: every workspace is unknown, and nothing runs. Neither is one in
// which Docker made the sources of bind mounts, as it does for containers that it starts
// again by itself. One that has a workspace of the host is, as after a reboot that numbered
// the devices anew: the others are gone.
func TestAbsenceCountsOnlyInTheHostsRoot(t *testing.T) {
	for name, c := range map[string]struct {
		has []string
		// docker are folders that Docker made there.
		docker   []string
		reported string
		is       bool
	}{
		"an empty one":                    {nil, nil, "[alpha=unknown beta=unknown]", false},
		"one with other workspaces":       {[]string{"gamma"}, nil, "[alpha=unknown beta=unknown]", false},
		"one with sources of bind mounts": {nil, []string{"alpha", "beta/.git"}, "[alpha=unknown beta=unknown]", false},
		"one with a workspace":            {[]string{"beta"}, nil, "alpha gone, beta=no-container", true},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"stop": r.waiting, "create": r.waiting} }, func(r *rig) {
				s := r.session()
				r.wants("a new session", "[alpha=no-container beta=running]")
				back := r.replaced(c.has...)
				for _, name := range c.docker {
					r.ok(os.MkdirAll(r.folder(name), 0o755))
				}
				r.with(func() { delete(r.states, "beta") })
				r.containers <- "beta"
				time.Sleep(5 * time.Second)
				reports := r.reports()
				if got := said(reports); c.is && got != "beta=no-container, alpha gone" && got != c.reported || !c.is && got != c.reported {
					r.Errorf("the host reports %q", got)
				}
				_, known := r.data.BackedUp(r.Context(), "alpha")
				if c.is {
					if known == nil {
						r.Error("the host backs up a workspace that is gone")
					}
					return
				}
				if known != nil {
					r.Errorf("the host forgets where a workspace backs up to: %v", known)
				}
				if problem := rootProblem(r.T, reports); !strings.Contains(problem, r.root.Path()) || !strings.Contains(problem, workspace.AcceptName) {
					r.Errorf("the problem is %q", problem)
				}
				for _, command := range []agentprotocol.StartJob{start(jobA, "stop", "alpha"), create(jobB)} {
					if _, err := ask(r, s, command); kind(err) != workspace.KindUnusable {
						r.Errorf("%s is answered %v", command.Operation, err)
					}
				}
				if _, err := r.data.See(r.Context(), r.root); !errors.As(err, new(*workspace.Unusable)) {
					r.Errorf("a commit sees %v", err)
				}
				r.again()
				r.wants("the next session", "[alpha=unknown beta=unknown]")
				back()
				r.with(func() { r.states["beta"] = "running" })
				time.Sleep(3 * time.Second)
				reports = r.reports()
				if got, problem := said(reports), rootProblem(r.T, reports); got != "[alpha=no-container beta=running]" || problem != "" {
					r.Errorf("with its root back the host reports %q, and the problem %q", got, problem)
				}
				for _, name := range []string{"alpha", "beta"} {
					if a, err := r.data.BackedUp(r.Context(), name); err != nil || a.BackupRepository.ID != "one" {
						r.Errorf("%s backs up to %+v, %v", name, a.BackupRepository, err)
					}
				}
				command := start(agentprotocol.NewID(), "stop", "alpha")
				command.Assignment = at("alpha", "one")
				if _, err := ask(r, r.session(), command); err != nil {
					r.Errorf("a command then: %v", err)
				}
			}, func(r *rig) {
				r.makes("alpha", "beta")
				r.states["beta"] = "running"
				r.assigned(at("alpha", "one"), at("beta", "one"))
			})
		})
	}
}

// TestARootThatWasReplacedOnPurposeIsAccepted does what the problem says.
func TestARootThatWasReplacedOnPurposeIsAccepted(t *testing.T) {
	inBubble(t, none, func(r *rig) {
		r.session()
		r.reports()
		r.replaced("fresh")
		time.Sleep(3 * time.Second)
		r.wants("it is replaced", "[alpha=unknown beta=unknown]")
		r.ok(os.WriteFile(r.folder(workspace.AcceptName), nil, 0o644))
		time.Sleep(3 * time.Second)
		reports := r.reports()
		if got := said(reports); got != "[fresh=no-container]" || rootProblem(r.T, reports) != "" {
			r.Errorf("the host reports %q", got)
		}
		if _, err := os.Lstat(r.folder(workspace.AcceptName)); !os.IsNotExist(err) {
			r.Errorf("the file stays: %v", err)
		}
	}, func(r *rig) {
		r.makes("alpha", "beta")
		r.assigned(assignment("alpha"), assignment("beta"))
	})
}

// TestTheFileIsRemovedFromTheHostsOwnRoot has someone make the file in the root that is the
// host's already, as after the disk that was missing is back. The next listing removes it, and so
// does a look at one workspace before that. One that cannot be removed says nothing, and hides no
// workspace. All the while the data say when the root was last there.
func TestTheFileIsRemovedFromTheHostsOwnRoot(t *testing.T) {
	for name, c := range map[string]struct{ looks, stays bool }{
		"the next listing removes it":    {},
		"a look at a workspace does":     {looks: true},
		"it cannot be removed":           {stays: true},
		"it cannot be removed by a look": {looks: true, stays: true},
	} {
		stays := c.stays
		t.Run(name, func(t *testing.T) {
			if stays && os.Getuid() == 0 {
				t.Skip("root removes a file from any folder")
			}
			inBubble(t, none, func(r *rig) {
				r.session()
				r.wants("a new session", "[alpha=no-container]")
				r.ok(os.WriteFile(r.folder(workspace.AcceptName), nil, 0o644))
				if stays {
					r.ok(os.Chmod(r.root.Path(), 0o555))
					defer func() { r.ok(os.Chmod(r.root.Path(), 0o755)) }()
				}
				if c.looks {
					r.containers <- "alpha"
					synctest.Wait()
				} else {
					time.Sleep(3 * time.Second)
				}
				if _, err := os.Lstat(r.folder(workspace.AcceptName)); os.IsNotExist(err) == stays {
					r.Errorf("the file: %v", err)
				}
				r.wants("then", "")
				time.Sleep(3 * time.Minute)
				r.wants("and later", "")
				if known, err := r.data.Known(r.Context()); err != nil || time.Since(known.Seen) > agentstore.SeenEvery+3*time.Second {
					r.Errorf("the root was last seen %s ago, %v", time.Since(known.Seen), err)
				}
			}, func(r *rig) {
				r.makes("alpha")
				r.assigned(assignment("alpha"))
			})
		})
	}
}

// TestAProcessThatStartsWithoutItsRootConcludesNothing has another folder in the place of the
// workspace root as the agent's process starts, whose data know the folders and, after the
// first start of this release, no root yet. It is empty, or Docker has made the sources of bind
// mounts in it, for containers that it started again before.
func TestAProcessThatStartsWithoutItsRootConcludesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		seen   bool
		docker []string
	}{
		"a root that was seen": {true, nil},
		"none yet":             {false, nil},
		"a root that was seen, and folders of Docker's": {true, []string{"alpha/.git", "held"}},
		"none yet, and folders of Docker's":             {false, []string{"alpha/.git", "held"}},
	} {
		t.Run(name, func(t *testing.T) {
			var back func()
			inBubble(t, none, func(r *rig) {
				reports := r.reports()
				if got := said(reports); got != "[alpha=unknown held=unknown]" || rootProblem(r.T, reports) == "" {
					r.Errorf("the host reports %q", got)
				}
				back()
				time.Sleep(3 * time.Second)
				r.wants("with its root back", "[alpha=no-container held=no-folder]")
			}, func(r *rig) {
				r.makes("alpha")
				r.assigned(assignment("alpha"))
				if c.seen {
					if _, err := r.data.See(context.Background(), r.root); err != nil {
						r.Fatal(err)
					}
				}
				r.ok(r.data.Update(context.Background(), func(tx *agentstore.Tx) error { return tx.HasFolder("alpha") }), r.data.HoldName(context.Background(), "held", "held", "a", true))
				back = r.replaced()
				for _, name := range c.docker {
					r.ok(os.MkdirAll(r.folder(name), 0o755))
				}
			})
		})
	}
}

// TestARootThatCannotBeListedIsAProblem has the workspace root be there and not be a folder.
func TestARootThatCannotBeListedIsAProblem(t *testing.T) {
	inBubble(t, none, func(r *rig) {
		r.session()
		r.wants("a new session", "[alpha=no-container]")
		// The root is there and cannot be read.
		r.ok(os.Rename(r.root.Path(), r.root.Path()+".away"), os.WriteFile(r.root.Path(), nil, 0o644))
		time.Sleep(3 * time.Second)
		reports := r.reports()
		if got := said(reports); got != "[alpha=unknown]" || !strings.HasPrefix(rootProblem(r.T, reports), "read workspace root: ") {
			r.Errorf("the host reports %q, %q", got, rootProblem(r.T, reports))
		}
		r.ok(os.Remove(r.root.Path()), os.Rename(r.root.Path()+".away", r.root.Path()))
		time.Sleep(3 * time.Second)
		r.wants("it can be read", "[alpha=no-container]")
	}, func(r *rig) {
		r.makes("alpha")
		r.assigned(assignment("alpha"))
	})
}

// TestARootThatDoesNotAnswerIsAProblem has a listing of the workspace root hang, as on a share
// whose server is away: before a session, whose inventory waits for it no longer than for a
// look, and in one. A command is refused then, and each workspace is as it was afterwards.
func TestARootThatDoesNotAnswerIsAProblem(t *testing.T) {
	for _, when := range []string{"before a session", "in a session"} {
		t.Run(when, func(t *testing.T) {
			inBubble(t, moves, func(r *rig) {
				s := r.session()
				r.wants("a new session", "[alpha=no-container]")
				let := make(chan struct{})
				answers := sync.OnceFunc(func() { close(let) })
				defer answers()
				agent.Hang(r.agent, func(name string) {
					if name == "" {
						<-let
					}
				})
				if when == "before a session" {
					r.again()
					s = r.session()
				}
				time.Sleep(9 * time.Second)
				r.wants("while it can still answer", "")
				time.Sleep(5 * time.Second)
				if reports := r.reports(); rootProblem(r.T, reports) != "read workspace root: it does not answer" || said(reports[len(reports)-1:]) != "[alpha=unknown]" {
					r.Errorf("the host reports %q, %q", said(reports), rootProblem(r.T, reports))
				}
				command := start(jobA, "rebuild", "alpha")
				command.Assignment = at("alpha", "old")
				if _, err := ask(r, s, command); kind(err) != workspace.KindUnusable {
					r.Errorf("a command comes to %v", err)
				}
				answers()
				time.Sleep(3 * time.Second)
				reports := r.reports()
				if rootProblem(r.T, reports) != "" || said(reports[len(reports)-1:]) != "[alpha=no-container]" {
					r.Errorf("then the host reports %q, %q", said(reports), rootProblem(r.T, reports))
				}
				if known, err := r.data.Known(r.Context()); err != nil || len(known.Folders) != 1 {
					r.Errorf("the host knows %+v, %v", known, err)
				}
			}, func(r *rig) { r.there(at("alpha", "old")) })
		})
	}
}

// TestAnAssignmentIsNotOfALaterFolder removes the folder of a workspace, and makes one of its
// name again while the host has not heard that it is no longer the workspace's: neither the
// assignments that it has, nor one that comes later or again, nor a command gives it the
// backup repository, the key or the values of the one before. Assignments that name another
// workspace do.
func TestAnAssignmentIsNotOfALaterFolder(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"stop": r.waiting} }, func(r *rig) {
		s := r.session()
		r.reports()
		of := func(what string, want *string, ended bool) {
			r.Helper()
			report := latest(r.T, r.reports(), "alpha")
			if (report.WorkspaceID == nil) != (want == nil) || want != nil && *report.WorkspaceID != *want || (report.EndedWorkspaceID != nil) != ended || ended && *report.EndedWorkspaceID != idOf("alpha") {
				r.Errorf("%s: the folder is reported as %s, with %s ended", what, orNone(report.WorkspaceID), orNone(report.EndedWorkspaceID))
			}
		}
		if _, err := r.data.NameFor(r.Context(), at("alpha", "old"), []string{"team"}, "workspaces/alpha"); err != nil {
			r.Fatal(err)
		}
		r.ok(os.RemoveAll(r.folder("alpha")))
		time.Sleep(3 * time.Second)
		r.wants("it is removed", "alpha gone")
		r.makes("alpha")
		time.Sleep(3 * time.Second)
		of("a later folder", nil, true)
		for _, what := range []string{"with the assignments it has", "with later ones", "and again"} {
			if a, err := r.data.BackedUp(r.Context(), "alpha"); err == nil {
				r.Errorf("%s a later folder backs up to %+v", what, a.BackupRepository)
			}
			if named, err := r.data.Named(r.Context(), "alpha"); err != nil || named.Key != "" || len(named.Values) != 0 {
				r.Errorf("%s a later folder has %+v, %v", what, named, err)
			}
			r.assign(at("alpha", "old"))
		}
		r.wants("it stays so", "")
		command := start(jobA, "stop", "alpha")
		command.Assignment = at("alpha", "old")
		if _, err := ask(r, s, command); kind(err) != agentprotocol.KindAssignmentOutdated {
			r.Errorf("a command of the workspace before: %v", err)
		}
		next := at("alpha", "new")
		next.WorkspaceID = idOf("the next alpha")
		r.assign(next)
		of("the next workspace", &next.WorkspaceID, false)
		if a, err := r.data.BackedUp(r.Context(), "alpha"); err != nil || a.BackupRepository.ID != "new" {
			r.Errorf("the next workspace backs up to %+v, %v", a.BackupRepository, err)
		}
	}, func(r *rig) { r.there(at("alpha", "old")) })
}

// latest is the last report of a workspace.
func latest(t *testing.T, reports []agentprotocol.Report, name string) (out agentprotocol.ReportedWorkspace) {
	t.Helper()
	for _, report := range reports {
		switch m := report.(type) {
		case agentprotocol.WorkspaceReport:
			if m.Report.Workspace == name {
				out = m.Report
			}
		case agentprotocol.Inventory:
			for _, w := range m.Workspaces {
				if w.Workspace == name {
					out = w
				}
			}
		}
	}
	if out.Workspace == "" {
		t.Fatalf("%s is not reported: %s", name, said(reports))
	}
	return out
}

func orNone(s *string) string {
	if s == nil {
		return "none"
	}
	return *s
}

// TestAnAssignmentThatIsNotKnownIsTaken has a controller that lost its data name a workspace
// anew, by its assignments and by a command that comes before them.
func TestAnAssignmentThatIsNotKnownIsTaken(t *testing.T) {
	for name, byCommand := range map[string]bool{"assignments": false, "a command": true} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) agent.Operations { return agent.Operations{"stop": r.waiting} }, func(r *rig) {
				s := r.session()
				if first := latest(r.T, r.reports(), "alpha"); orNone(first.WorkspaceID) != idOf("alpha") {
					r.Fatalf("the folder is %s", orNone(first.WorkspaceID))
				}
				next := at("alpha", "new")
				next.WorkspaceID = idOf("alpha by another controller")
				if byCommand {
					command := start(jobA, "stop", "alpha")
					command.Assignment = next
					if _, err := ask(r, s, command); err != nil {
						r.Errorf("its command: %v", err)
					}
					if holding, err := r.data.Holding(r.Context(), "alpha"); err != nil || holding.Folder.ID != next.WorkspaceID {
						r.Errorf("by its command the folder is %+v, %v", holding.Folder, err)
					}
				}
				r.assign(next)
				time.Sleep(time.Second)
				if a, err := r.data.BackedUp(r.Context(), "alpha"); err != nil || a.BackupRepository.ID != "new" {
					r.Errorf("it backs up to %+v, %v", a.BackupRepository, err)
				}
				// The one before has ended.
				r.assign(at("alpha", "old"))
				if a, err := r.data.BackedUp(r.Context(), "alpha"); err == nil {
					r.Errorf("by an assignment of the one before it backs up to %+v", a.BackupRepository)
				}
			}, func(r *rig) { r.there(at("alpha", "old")) })
		})
	}
}

// TestACreateIsOfTheWorkspaceThatItMakes looks for the folder of a create before it is there and
// once it is made. The folder is the workspace of the create, which has not ended because it
// was not there before.
func TestACreateIsOfTheWorkspaceThatItMakes(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations {
		return agent.Operations{"create": func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
			return func(ctx context.Context, run *jobs.Run) error {
				<-r.steps2
				if err := run.Make(ctx, command.Assignment.WorkspaceID); err != nil {
					return err
				}
				<-r.steps2
				return nil
			}, nil
		}}
	}, func(r *rig) {
		s := r.session()
		r.wants("a new session", "[]")
		created := at("alpha", "one")
		created.Role = agentprotocol.RoleCreating
		r.assign(created)
		command := create(jobA)
		command.Assignment = created
		if _, err := ask(r, s, command); err != nil {
			r.Fatal(err)
		}
		r.agent.Look()
		if holding, err := r.data.Holding(r.Context(), "alpha"); err != nil || holding.Ended != "" || holding.Folder.There {
			r.Errorf("before it is made the host holds %+v, %v", holding, err)
		}
		r.steps2 <- struct{}{}
		synctest.Wait()
		r.agent.Look()
		if got := latest(r.T, r.reports(), "alpha"); orNone(got.WorkspaceID) != idOf("alpha") {
			r.Errorf("the folder is %s, not %s", orNone(got.WorkspaceID), idOf("alpha"))
		}
		if _, err := r.data.BackedUp(r.Context(), "alpha"); err != nil {
			r.Errorf("it is not backed up: %v", err)
		}
		r.steps2 <- struct{}{}
		r.wants("then", "alpha ended")
	})
}

// TestAFolderThatSomeoneMakesIsNotTheOneOfTheCreate has a folder of the name come while its
// workspace is being created, before the assignment that says so and after it. No look, no
// document and no command makes it that workspace, and the create refuses to make it.
func TestAFolderThatSomeoneMakesIsNotTheOneOfTheCreate(t *testing.T) {
	created := at("alpha", "one")
	created.Role = agentprotocol.RoleCreating
	for name, order := range map[string]func(r *rig){
		"before the assignment": func(r *rig) { r.makes("alpha"); r.agent.Look(); r.assign(created) },
		"after the assignment":  func(r *rig) { r.assign(created); r.makes("alpha"); r.agent.Look() },
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) agent.Operations {
				return agent.Operations{"stop": r.waiting, "create": func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
					return func(ctx context.Context, run *jobs.Run) error {
						<-r.steps2
						return run.Make(ctx, command.Assignment.WorkspaceID)
					}, nil
				}}
			}, func(r *rig) {
				s := r.session()
				r.wants("a new session", "[]")
				command := create(jobA)
				command.Assignment = created
				if _, err := ask(r, s, command); err != nil {
					r.Fatal(err)
				}
				order(r)
				is := func(what string) {
					r.Helper()
					r.agent.Look()
					if holding, err := r.data.Holding(r.Context(), "alpha"); err != nil || holding.Folder != (agentstore.Folder{There: true}) {
						r.Errorf("%s the folder is %+v, %v", what, holding.Folder, err)
					}
					if a, err := r.data.BackedUp(r.Context(), "alpha"); err == nil {
						r.Errorf("%s it backs up to %+v", what, a.BackupRepository)
					}
				}
				is("while the create waits")
				other := start(jobB, "stop", "alpha")
				other.Assignment = created
				if _, err := ask(r, s, other); kind(err) != agent.KindWorkspaceNotFound {
					r.Errorf("a command of the workspace is answered %v", err)
				}
				is("after a command")
				r.steps2 <- struct{}{}
				synctest.Wait()
				if job, _ := r.jobs.Get(jobA); job.Snapshot().State != jobs.Failed {
					r.Errorf("the create is %s", job.Snapshot().State)
				}
				is("after the create")
				if got := latest(r.T, r.reports(), "alpha"); got.WorkspaceID != nil || got.EndedWorkspaceID != nil {
					r.Errorf("it is reported as %s, with %s ended", orNone(got.WorkspaceID), orNone(got.EndedWorkspaceID))
				}
			})
		})
	}
}

// TestAFolderIsReportedGoneWhateverReportedIt has a folder be reported by a job or by Docker
// Engine's word of its container and removed before the root is listed again.
func TestAFolderIsReportedGoneWhateverReportedIt(t *testing.T) {
	for _, by := range []string{"a job", "a container", "the inventory"} {
		t.Run(by, func(t *testing.T) {
			inBubble(t, func(r *rig) agent.Operations {
				return agent.Operations{"create": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
					return func(context.Context, *jobs.Run) error { r.makes("alpha"); return nil }, nil
				}}
			}, func(r *rig) {
				s := r.session()
				r.wants("a new session", "[]")
				want := "alpha=no-container"
				switch by {
				case "a job":
					want = "alpha=no-container, alpha ended"
					if _, err := ask(r, s, create(jobA)); err != nil {
						r.Fatal(err)
					}
				case "a container":
					r.makes("alpha")
					r.containers <- "alpha"
				case "the inventory":
					want = "[alpha=no-container]"
					r.makes("alpha")
					r.again()
				}
				r.wants(by, want)
				r.ok(os.RemoveAll(r.folder("alpha")))
				time.Sleep(3 * time.Second)
				r.wants("it is removed", "alpha gone")
			})
		})
	}
}

// anew gives the agent a database that no start has told which workspaces the host has, as on
// a host whose data volume is new.
func anew(r *rig) {
	r.ok(r.data.Close())
	var err error
	r.data, err = agentstore.Open(r.data.Path() + ".anew")
	r.ok(err)
	r.jobs = jobs.NewManager(context.Background(), jobs.Options{Place: agent.Places(r.data, r.root)})
}

// TestTheFirstAssignmentsSayWhatAnAgentHasToHave has an agent whose data are new, as one that
// takes the place of another after its key was replaced. It has looked at its root for long
// when its controller first assigns it workspaces. Only a root that has one of them with its
// repository is the host's. Nothing is reported as gone before that, and the operator's
// file is the way out.
func TestTheFirstAssignmentsSayWhatAnAgentHasToHave(t *testing.T) {
	assigned := []agentprotocol.Assignment{at("alpha", "one"), at("beta", "one")}
	creating := at("alpha", "one")
	creating.Role = agentprotocol.RoleCreating
	for name, c := range map[string]struct {
		// has are the workspaces in the root, and docker the folders that Docker made there.
		has, docker []string
		first       []agentprotocol.Assignment
		reported    string
		is          bool
	}{
		"an empty root":                         {nil, nil, assigned, "[alpha=unknown beta=unknown]", false},
		"the root of another host":              {[]string{"gamma"}, nil, assigned, "[alpha=unknown beta=unknown gamma=unknown]", false},
		"a root with sources of bind mounts":    {nil, []string{"alpha", "beta/.git"}, assigned, "[alpha=unknown beta=unknown]", false},
		"its own root":                          {[]string{"alpha", "beta"}, nil, assigned, "[alpha=no-container beta=no-container]", true},
		"its own root, a workspace is gone":     {[]string{"beta", "gamma"}, nil, assigned, "[beta=no-container gamma=no-container]", true},
		"a new host":                            {nil, nil, nil, "[]", true},
		"a new host with folders":               {[]string{"gamma"}, nil, nil, "[gamma=no-container]", true},
		"a new host on which one is created":    {nil, nil, []agentprotocol.Assignment{creating}, "[]", true},
		"one is created, a folder has its name": {[]string{"alpha"}, nil, []agentprotocol.Assignment{creating}, "[alpha=no-container]", true},
	} {
		t.Run(name, func(t *testing.T) {
			begun := func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
				return nil, errors.New("the job begins")
			}
			inBubble(t, func(*rig) agent.Operations { return agent.Operations{"stop": begun} }, func(r *rig) {
				r.session()
				time.Sleep(5 * time.Minute)
				for _, report := range r.reports() {
					r.Errorf("before its assignments the host reports %+v", report)
				}
				r.again()
				if got := r.reports(); len(got) != 0 {
					r.Errorf("so in the next session: %+v", got)
				}
				r.assign(c.first...)
				synctest.Wait()
				time.Sleep(3 * time.Second)
				reports := r.reports()
				if got := said(reports); got != c.reported {
					r.Errorf("the host reports %q, not %q", got, c.reported)
				}
				if problem := rootProblem(r.T, reports); (problem == "") != c.is || !c.is && !strings.Contains(problem, workspace.AcceptName) {
					r.Errorf("the problem is %q", problem)
				}
				if c.is {
					// What is assigned later is no reason to doubt the root.
					r.assign(append([]agentprotocol.Assignment{at("later", "one")}, c.first...)...)
					time.Sleep(3 * time.Second)
					r.again()
					reports := r.reports()
					if got, problem := said(reports), rootProblem(r.T, reports); got != c.reported || problem != "" {
						r.Errorf("after more assignments the host reports %q, and the problem %q", got, problem)
					}
					return
				}
				command := start(jobA, "stop", "alpha")
				command.Assignment = at("alpha", "one")
				if _, err := ask(r, r.session(), command); kind(err) != workspace.KindUnusable {
					r.Errorf("a command is answered %v", err)
				}
				r.again()
				r.wants("the next session", c.reported)

				// The right root comes: a disk is mounted.
				root := r.root.Path()
				r.ok(os.Rename(root, root+".wrong"), os.Mkdir(root, 0o755))
				r.makes("alpha")
				time.Sleep(3 * time.Second)
				reports = r.reports()
				if got := said(reports); got != "[alpha=no-container]" || rootProblem(r.T, reports) != "" {
					r.Errorf("in its own root the host reports %q", got)
				}
				if a, err := r.data.BackedUp(r.Context(), "alpha"); err != nil || a.BackupRepository.ID != "one" {
					r.Errorf("alpha backs up to %+v, %v", a.BackupRepository, err)
				}
			}, anew, func(r *rig) {
				r.makes(c.has...)
				for _, name := range c.docker {
					r.ok(os.MkdirAll(r.folder(name), 0o755))
				}
			})
		})
	}
}

// TestAnOperatorAcceptsTheRootOfANewAgent makes the file in a root that is empty on purpose.
func TestAnOperatorAcceptsTheRootOfANewAgent(t *testing.T) {
	inBubble(t, none, func(r *rig) {
		r.session()
		r.assign(at("alpha", "one"))
		time.Sleep(3 * time.Second)
		r.wants("its root is empty", "[alpha=unknown]")
		r.ok(os.WriteFile(r.folder(workspace.AcceptName), nil, 0o644))
		time.Sleep(3 * time.Second)
		reports := r.reports()
		if got := said(reports); got != "[]" || rootProblem(r.T, reports) != "" {
			r.Errorf("the host reports %q", got)
		}
		if _, err := os.Stat(r.folder(workspace.AcceptName)); !errors.Is(err, os.ErrNotExist) {
			r.Errorf("the file: %v", err)
		}
		r.again()
		r.wants("the next session", "[]")
	}, anew)
}

// TestNothingIsGoneBeforeTheFirstAssignments has a new agent look at a workspace whose folder is
// not there before it has assignments, as when Docker Engine tells of a container. It finds
// that it does not know, so whatever comes before a report leaves says nothing else.
func TestNothingIsGoneBeforeTheFirstAssignments(t *testing.T) {
	inBubble(t, none, func(r *rig) {
		r.session()
		r.containers <- "alpha"
		time.Sleep(time.Second)
		if got := r.agent.Workspaces(); len(got) != 1 || got[0].Workspace != "alpha" || got[0].State != agentprotocol.StateUnknown {
			r.Errorf("the host has %+v", got)
		}
		if reports := r.reports(); len(reports) != 0 {
			r.Errorf("the host reports %q", said(reports))
		}
		r.assign()
		time.Sleep(3 * time.Second)
		r.wants("a host without workspaces", "[]")
	}, anew)
}

// deleting has a delete begin in the workspace root as it is at its path, and counts them.
func deleting(begun *int) func(*rig) agent.Operations {
	return func(*rig) agent.Operations {
		return agent.Operations{"delete": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
			*begun++
			return func(context.Context, *jobs.Run) error { return nil }, nil
		}}
	}
}

// TestTheRootFromBeforeTheFirstAssignmentsIsForgotten has a new agent see a root without any
// repository for a while, which nothing speaks against yet. Its first assignments name a
// workspace, and a command comes right after them, before any look at the workspace has ended.
// The command finds that the root is not the host's, and nothing that was read there is reported.
func TestTheRootFromBeforeTheFirstAssignmentsIsForgotten(t *testing.T) {
	begun := 0
	inBubble(t, deleting(&begun), func(r *rig) {
		s, let := r.session(), make(chan struct{})
		time.Sleep(3 * time.Second)
		agent.Hang(r.agent, func(name string) {
			if name == "alpha" {
				<-let
			}
		})
		r.assign(at("alpha", "one"))
		command := start(jobA, "delete", "alpha")
		command.Assignment = at("alpha", "one")
		if _, err := ask(r, s, command); kind(err) != workspace.KindUnusable || begun != 0 {
			r.Errorf("the command: %v, and %d began", err, begun)
		}
		close(let)
		synctest.Wait()
		for _, report := range r.reports() {
			if all, ok := report.(agentprotocol.Inventory); ok && (len(all.Workspaces) != 1 || all.Workspaces[0].AppliedRecord != nil) {
				r.Errorf("the host reports %+v", all.Workspaces)
			}
		}
	}, anew, func(r *rig) {
		// This folder is of another workspace of the name, or what is left of one.
		r.applies("alpha", "https://git.example.invalid/other", "v9", "9999999999999999999999999999999999999999")
		r.ok(os.RemoveAll(r.folder("alpha/.git")))
	})
}

// TestAListingFromBeforeTheFirstAssignmentsSaysNothingAfterThem has the assignments come while
// the root is being listed, after the data have said that it is the host's. By the time that
// listing ends, a look at the workspace has found that it is not, and that stands.
func TestAListingFromBeforeTheFirstAssignmentsSaysNothingAfterThem(t *testing.T) {
	begun := 0
	inBubble(t, deleting(&begun), func(r *rig) {
		s, reached, let := r.session(), make(chan struct{}), make(chan struct{})
		lists, then, held := 0, "", atomic.Bool{}
		agent.Hang(r.agent, func(name string) {
			switch name {
			case "":
				if lists++; lists == 2 {
					// The one that was under way has ended.
					then = agent.RootProblem(r.agent)
				}
			case agent.Decided:
				if !held.Swap(true) {
					close(reached)
					<-let
				}
			}
		})
		<-reached
		r.assign(at("alpha", "one"))
		synctest.Wait()
		problem := agent.RootProblem(r.agent)
		if !strings.Contains(problem, workspace.AcceptName) {
			r.Fatalf("the look at the workspace finds %q", problem)
		}
		command := start(jobA, "delete", "alpha")
		command.Assignment = at("alpha", "one")
		answered := make(chan error, 1)
		go func() { _, err := ask(r, s, command); answered <- err }()
		synctest.Wait()
		close(let)
		if err := <-answered; kind(err) != workspace.KindUnusable || begun != 0 {
			r.Errorf("the command: %v, and %d began", err, begun)
		}
		if then != problem {
			r.Errorf("once the listing has ended the problem is %q", then)
		}
		synctest.Wait()
		r.wants("the host", "[alpha=unknown]")

		// A listing that begins now does count.
		root := r.root.Path()
		r.ok(os.Rename(root, root+".wrong"), os.Mkdir(root, 0o755))
		r.makes("alpha")
		time.Sleep(3 * time.Second)
		if problem := agent.RootProblem(r.agent); problem != "" {
			r.Errorf("in its own root the problem is %q", problem)
		}
		r.wants("the host in its own root", "[alpha=no-container]")
	}, anew)
}

// TestNoJobRunsBeforeTheFirstAssignments sends a delete to a new agent before its assignments. In
// the root that it has by then the folder is not there, which says nothing: a disk can be
// missing. Once it has assignments, and its root is the host's, the same command runs.
func TestNoJobRunsBeforeTheFirstAssignments(t *testing.T) {
	begun := 0
	inBubble(t, deleting(&begun), func(r *rig) {
		s := r.session()
		time.Sleep(3 * time.Second)
		command := start(jobA, "delete", "alpha")
		command.Assignment = at("alpha", "one")
		if _, err := ask(r, s, command); kind(err) != workspace.KindUnusable {
			r.Errorf("the command: %v", err)
		}
		r.makes("alpha")
		r.assign(at("alpha", "one"))
		time.Sleep(3 * time.Second)
		command.JobID = agentprotocol.NewID()
		if _, err := ask(r, s, command); err != nil {
			r.Errorf("the command after the assignments: %v", err)
		}
	}, anew)
}
