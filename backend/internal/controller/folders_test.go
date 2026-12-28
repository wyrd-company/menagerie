package controller_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// These tests have folders, and the root that they are in, come and go at a real agent, and
// look at what the controller makes of it.

// unmount puts an empty folder in the place of the workspace root, as a mount that is missing
// leaves it, and returns what brings the root back.
func (r *rig) unmount() (back func()) {
	r.Helper()
	root := r.root.Path()
	if err := errors.Join(os.Rename(root, root+".away"), os.Mkdir(root, 0o755)); err != nil {
		r.Fatal(err)
	}
	return func() {
		r.Helper()
		if err := errors.Join(os.Remove(root), os.Rename(root+".away", root)); err != nil {
			r.Fatal(err)
		}
	}
}

// idOf is the workspace that has a name, "" for none.
func (r *rig) idOf(name string) (id string) {
	r.Helper()
	if err := r.data.Update(r.Context(), func(tx *store.Tx) (err error) { id, err = tx.WorkspaceID(name); return err }); err != nil {
		r.Fatal(err)
	}
	return id
}

func (r *rig) removes(workspace string) {
	r.Helper()
	if err := os.RemoveAll(filepath.Join(r.root.Path(), workspace)); err != nil {
		r.Fatal(err)
	}
}

// facts are all that the controller's data have of a workspace, but for what its host reports.
func (r *rig) facts(name string) string {
	r.Helper()
	synctest.Wait()
	var out []any
	if err := r.data.Update(r.Context(), func(tx *store.Tx) error {
		out = nil
		id, err := tx.WorkspaceID(name)
		if err != nil || id == "" {
			return err
		}
		host, hostErr := tx.Host(name)
		repository, _, repositoryErr := tx.WorkspaceBackupRepository(name)
		selection, selectionErr := tx.Selection(name)
		template, templateErr := tx.WorkspaceTemplate(name)
		out = []any{id, host, repository.ID, selection, template}
		return errors.Join(hostErr, repositoryErr, selectionErr, templateErr)
	}); err != nil {
		r.Fatal(err)
	}
	return text(out)
}

// TestAMissingMountTakesNothing has an empty folder in the place of the workspace root for a
// while, as the agent runs, over a restart of it and over one of both sides. Each workspace
// keeps all it had, one that holds a key without a folder too. A create meanwhile makes
// nothing and leaves its name free.
func TestAMissingMountTakesNothing(t *testing.T) {
	for name, meanwhile := range map[string]func(r *rig){
		"as the agent runs":             func(*rig) {},
		"over a restart of the agent":   (*rig).restartAgent,
		"over a cut":                    func(r *rig) { r.network.Cut(); r.connect() },
		"over a restart of both":        func(r *rig) { r.stopController(); r.startController(); r.restartAgent() },
		"over one of the controller":    func(r *rig) { r.stopController(); r.startController(); r.connect() },
		"and the agent starts anew now": func(r *rig) { r.restartAgent(); r.restartAgent() },
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				r.has("alpha", "beta")
				old := r.repositories("old")[0]
				r.backsUp("alpha", old)
				if err := r.own.HoldName(r.Context(), "beta", "container-beta", "", true); err != nil {
					r.Fatal(err)
				}
				time.Sleep(3 * time.Second)
				before := map[string]string{"alpha": r.facts("alpha"), "beta": r.facts("beta")}
				back := r.unmount()
				time.Sleep(5 * time.Second)
				meanwhile(r)
				time.Sleep(5 * time.Second)
				for name, want := range before {
					if got := r.facts(name); got != want {
						r.Errorf("while its root is away %s has %s, not %s", name, got, want)
					}
				}
				var problem string
				if err := r.data.Update(r.Context(), func(tx *store.Tx) (err error) { problem, err = tx.RootProblem("host-a"); return err }); err != nil || !strings.Contains(problem, workspace.AcceptName) {
					r.Errorf("the host's problem is %q, %v", problem, err)
				}
				for _, asks := range [][2]string{{"create", "new"}, {"commit", "alpha"}} {
					var refused *agentprotocol.Error
					if s := r.result(r.ask(asks[0], asks[1])); !errors.As(s.err, &refused) || refused.Kind != workspace.KindUnusable {
						r.Errorf("%s: %v", asks[0], s.err)
					}
				}
				if left, err := os.ReadDir(r.root.Path()); err != nil || len(left) != 0 || r.exists("new") {
					r.Errorf("a create left %v and its name %v, %v", left, r.exists("new"), err)
				}
				back()
				time.Sleep(5 * time.Second)
				for name, want := range before {
					if got := r.facts(name); got != want {
						r.Errorf("with its root back %s has %s, not %s", name, got, want)
					}
				}
				if a, err := r.own.BackedUp(r.Context(), "alpha"); err != nil || a.BackupRepository.ID != old.ID {
					r.Errorf("the host backs up to %+v, %v", a.BackupRepository, err)
				}
				r.start("rebuild", "alpha")
			})
		})
	}
}

// TestAHostWithoutItsRootSaysNothingOfWhatItLeavesOut has a host leave its workspaces out of an
// inventory that says that its workspace root cannot be used.
func TestAHostWithoutItsRootSaysNothingOfWhatItLeavesOut(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		r.has(mine)
		before := r.facts(mine)
		host := p.hello.Host
		host.WorkspaceRootProblem = &agentprotocol.WorkspaceRootProblem{Message: "it is away"}
		p.sends(agentprotocol.Inventory{Host: host})
		if got := r.facts(mine); got != before {
			r.Errorf("the workspace has %s, not %s", got, before)
		}
		p.sends(agentprotocol.Inventory{Host: p.hello.Host})
		if r.exists(mine) {
			r.Error("a workspace that is gone stays")
		}
	})
}

// TestAFolderIsAnotherAfterItWasGone has a folder go and another of its name come while the
// controller hears nothing, so that it only hears of the second: that is a new workspace,
// which backs up nowhere, whose ID the agent then takes. The controller is told at any
// moment, and by an agent that has restarted.
func TestAFolderIsAnotherAfterItWasGone(t *testing.T) {
	for name, tells := range map[string]func(r *rig, change func()){
		"in one session":     func(_ *rig, change func()) { change() },
		"during a cut":       func(r *rig, change func()) { r.network.Cut(); change(); r.connect() },
		"before its restart": func(r *rig, change func()) { r.network.Cut(); change(); r.restartAgent() },
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				r.has("alpha")
				old := r.repositories("old")[0]
				r.backsUp("alpha", old)
				time.Sleep(3 * time.Second)
				before := r.facts("alpha")
				tells(r, func() {
					r.removes("alpha")
					time.Sleep(3 * time.Second)
					if err := os.Mkdir(filepath.Join(r.root.Path(), "alpha"), 0o755); err != nil {
						r.Fatal(err)
					}
					time.Sleep(3 * time.Second)
					synctest.Wait()
					if a, err := r.own.BackedUp(r.Context(), "alpha"); err == nil && a.BackupRepository != nil {
						r.Errorf("the next folder backs up to %+v", a.BackupRepository)
					}
				})
				time.Sleep(3 * time.Second)
				after := r.facts("alpha")
				if after == before || strings.Contains(after, `"old"`) {
					r.Errorf("the next workspace has %s, and the one before had %s", after, before)
				}
				a, err := r.own.Assignment(r.Context(), "alpha")
				if err != nil || !strings.Contains(after, a.WorkspaceID) {
					r.Errorf("the agent takes the folder for %s, %v", a.WorkspaceID, err)
				}
				// It can be used as any other.
				r.start("rebuild", "alpha")
			})
		})
	}
}

// TestPoliciesWaitForTheRoot has policies be applied while the workspace root is away, and has it
// go while they are being applied. They stay queued, nobody tries them meanwhile, and they are
// applied once the root is back, with nobody asking again.
func TestPoliciesWaitForTheRoot(t *testing.T) {
	for name, goes := range map[string]func(r *rig) (back func()){
		"it is away": func(r *rig) func() {
			back := r.unmount()
			time.Sleep(3 * time.Second)
			if job, err := r.hosts.ApplyPolicies(r.Context(), "alpha"); job != nil || err != nil {
				r.Errorf("whoever asked gets %+v, %v", job, err)
			}
			return back
		},
		"it goes meanwhile": func(r *rig) func() {
			if job, err := r.hosts.ApplyPolicies(r.Context(), "alpha"); job == nil || err != nil {
				r.Errorf("whoever asked gets %+v, %v", job, err)
			}
			synctest.Wait()
			back := r.unmount()
			r.end("alpha", nil) // What it did last says nothing without the root.
			return back
		},
		"it is away as the controller starts": func(r *rig) func() {
			if err := r.data.Update(r.Context(), func(tx *store.Tx) error {
				return tx.SetCreateSelection("alpha", []string{"ssh"}, []string{"ssh"})
			}); err != nil {
				r.Fatal(err)
			}
			back := r.unmount()
			time.Sleep(3 * time.Second)
			r.stopController()
			r.startController()
			r.connect()
			return back
		},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				r.has("alpha")
				time.Sleep(3 * time.Second)
				running := func() (n int) {
					for _, job := range r.jobs.All() {
						if snap := job.Snapshot(); snap.Operation == agentprotocol.OperationApplyPolicies && !snap.State.Terminal() {
							n++
						}
					}
					return n
				}
				back := goes(r)
				time.Sleep(3 * time.Second)
				asked := len(r.network.Sent(agentprotocol.Controller, `"operation":"apply-policies"`))
				time.Sleep(time.Minute)
				if n := running(); n != 0 {
					r.Errorf("%d jobs apply them without the root", n)
				}
				if again := len(r.network.Sent(agentprotocol.Controller, `"operation":"apply-policies"`)); again != asked {
					r.Errorf("%d commands were sent while it was away", again-asked)
				}
				back()
				time.Sleep(3 * time.Second)
				synctest.Wait()
				if n := running(); n != 1 {
					r.Fatalf("%d jobs apply them with the root back", n)
				}
				r.end("alpha", nil)
			})
		})
	}
}

// TestTheReturnOfTheRootHasItsPoliciesTried has the agent decide the policies of a workspace, and
// its host say with an inventory that it has its root, in either order. Only what waits for the
// root is sent again, and only once it can be there.
func TestTheReturnOfTheRootHasItsPoliciesTried(t *testing.T) {
	away := &agentprotocol.Error{Kind: workspace.KindUnusable, Message: "the root is away"}
	busy := &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: agentprotocol.NewID()}
	refuses := func(why error) func(p *peer, id string, a *asking) {
		return func(_ *peer, _ string, a *asking) { a.with(nil, why) }
	}
	fails := func(kind string) func(p *peer, id string, a *asking) {
		return func(p *peer, id string, a *asking) {
			a.with(agentprotocol.StartJobResult{JobID: id}, nil)
			p.tells(id, mine, "apply-policies", 1, "state", running)
			p.tells(id, mine, "apply-policies", 2, "result", result("failed", kind))
		}
	}
	for name, c := range map[string]struct {
		before  bool // The inventory comes before the decision.
		decides func(p *peer, id string, a *asking)
		after   *agentprotocol.WorkspaceRootProblem
		silent  bool // No inventory comes after it.
		again   bool
	}{
		"refused, and it is back":                      {decides: refuses(away), again: true},
		"refused, and it is away still":                {decides: refuses(away), after: &agentprotocol.WorkspaceRootProblem{Message: "away"}},
		"refused, after it was back":                   {decides: refuses(away), before: true, silent: true, again: true},
		"busy, and the root is there":                  {decides: refuses(busy)},
		"busy, after the root was there":               {decides: refuses(busy), before: true},
		"it went for a moment as they were applied":    {decides: fails(workspace.KindUnusable), silent: true, again: true},
		"applying them failed, and the root was there": {decides: fails("operation-failed")},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				p := r.peerOn(otherHost)
				r.has(mine)
				p.quiet = true
				says := func(problem *agentprotocol.WorkspaceRootProblem) {
					host := p.hello.Host
					host.WorkspaceRootProblem = problem
					p.sends(agentprotocol.Inventory{Host: host, Workspaces: []agentprotocol.ReportedWorkspace{{Workspace: mine, State: "stopped"}}})
				}
				says(nil)
				p.quiet = false
				go func() { _, _ = r.hosts.ApplyPolicies(r.Context(), mine) }()
				start, a := next[agentprotocol.StartJob](p)
				if c.before {
					says(nil)
				}
				c.decides(p, start.JobID, a)
				if !c.silent {
					says(c.after)
				}
				if !c.again {
					p.idle()
					return
				}
				if again, _ := next[agentprotocol.StartJob](p); again.Operation != agentprotocol.OperationApplyPolicies {
					r.Errorf("asked for %s", again.Operation)
				}
				p.idle()
			})
		})
	}
}

// comesToAnEnd are the ends of a create, each with what its agent says of it.
var comesToAnEnd = map[string]func(r *rig){
	"it is cancelled": func(r *rig) { r.end("alpha", jobs.ErrEnded) },
	"it fails":        func(r *rig) { r.end("alpha", errors.New("the template service does not answer")) },
	"it finds the folder": func(r *rig) {
		r.end("alpha", &jobs.Failure{Kind: "workspace-exists", Err: errors.New("someone made it")})
	},
	"it says that it succeeded": func(r *rig) { r.end("alpha", nil) },
	"its agent restarts":        (*rig).restartAgent,
	"both sides restart":        func(r *rig) { r.stopController(); r.startController(); r.restartAgent() },
	"it fails without the root": func(r *rig) {
		back := r.unmount()
		r.end("alpha", errors.New("gone"))
		time.Sleep(5 * time.Second)
		back()
	},
	"it fails while nobody hears": func(r *rig) { r.network.Cut(); r.end("alpha", errors.New("gone")); r.connect() },
	"it fails, and the controller restarts": func(r *rig) {
		r.stopController()
		r.end("alpha", errors.New("gone"))
		r.startController()
		r.connect()
	},
}

// TestAFolderMadeByHandIsNotTheCreates has someone make a folder of the name while its create
// waits, before its host has the assignment or after that, and the create come to each of its
// ends. The folder is a workspace that was found: it gets neither the backup repository nor
// anything else that the create was asked with.
func TestAFolderMadeByHandIsNotTheCreates(t *testing.T) {
	for name, end := range comesToAnEnd {
		for when, before := range map[string]bool{"before the assignment": true, "after it": false} {
			t.Run(name+", "+when, func(t *testing.T) {
				inBubble(t, func(r *rig) {
					r.backups = r.repositories("old")[0].ID
					time.Sleep(3 * time.Second)
					byHand := func() {
						if err := os.Mkdir(filepath.Join(r.root.Path(), "alpha"), 0o755); err != nil {
							r.Fatal(err)
						}
					}
					if before {
						byHand()
					}
					r.start("create", "alpha")
					asked := r.facts("alpha")
					if !strings.Contains(asked, r.backups) {
						r.Fatalf("the create has %s", asked)
					}
					if !before {
						byHand()
					}
					time.Sleep(3 * time.Second)
					end(r)
					time.Sleep(5 * time.Second)
					found := r.facts("alpha")
					if found == "null" || strings.Contains(found, r.backups) || found[:len(`["0123`)] == asked[:len(`["0123`)] {
						r.Errorf("the folder has %s, and the create was asked with %s", found, asked)
					}
					if a, err := r.own.BackedUp(r.Context(), "alpha"); err == nil && a.BackupRepository != nil {
						r.Errorf("its host backs it up to %+v", a.BackupRepository)
					}
					// It is one like any other.
					if a, err := r.own.Assignment(r.Context(), "alpha"); err != nil || a.Role != agentprotocol.RoleActive {
						r.Errorf("its host has the assignment %+v, %v", a, err)
					}
				})
			})
		}
	}
}

// TestWhatAFolderMadeByHandHasIsNotTheCreates has the host report a folder of the name while its
// create waits, with an applied record, a key, values and a binding. The workspace that is being
// created takes nothing of it, and takes what the folder that its create made has.
func TestWhatAFolderMadeByHandHasIsNotTheCreates(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		if _, err := r.data.RegisterTemplate(r.Context(), store.Template{Name: "Base", Address: "gh:example/base", Source: "https://github.com/example/base", CurrentVersion: "1.0.0", CurrentTag: "1.0.0", CurrentCommit: commitB, CheckedAt: time.Now(), Versions: []store.Version{{Version: "1.0.0", Tag: "1.0.0", Commit: commitB}}}); err != nil {
			r.Fatal(err)
		}
		asked := r.ask("create", mine)
		start, a := next[agentprotocol.StartJob](p)
		a.with(agentprotocol.StartJobResult{JobID: start.JobID}, nil)
		p.tells(start.JobID, mine, "create", 1, "state", waiting)
		r.result(asked)
		has := func() string {
			version, err := r.data.AppliedVersion(r.Context(), mine)
			if err != nil {
				r.Fatal(err)
			}
			return r.facts(mine) + text(version)
		}
		before := has()
		report := agentprotocol.ReportedWorkspace{Workspace: mine, State: "stopped", XolotlKey: ref("host/someones"), Values: map[string]string{"owner": "someone"},
			AppliedRecord: &agentprotocol.AppliedRecord{Source: "https://github.com/example/base", Commit: commitB}, Binding: &agentprotocol.Binding{Policies: []string{"someones"}}}
		p.sends(agentprotocol.WorkspaceReport{Report: report})
		if after := has(); after != before {
			r.Errorf("it was %s and is %s", before, after)
		}
		report.WorkspaceID = &start.Assignment.WorkspaceID
		p.sends(agentprotocol.WorkspaceReport{Report: report})
		if after := has(); !strings.Contains(after, "host/someones") || !strings.Contains(after, commitB) {
			r.Errorf("with the folder that its create made it is %s", after)
		}
	})
}

// TestACreateKeepsTheFolderThatItMade is the other side: whatever the end, the folder that the
// create made is the workspace that was asked for, and a job on it goes on from there.
func TestACreateKeepsTheFolderThatItMade(t *testing.T) {
	for name, end := range comesToAnEnd {
		if name == "it finds the folder" {
			continue // It has made none then.
		}
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				r.backups = r.repositories("old")[0].ID
				time.Sleep(3 * time.Second)
				r.start("create", "alpha")
				asked := r.facts("alpha")
				r.do("alpha", func(*jobs.Run) { r.makes("alpha") })
				end(r)
				time.Sleep(5 * time.Second)
				if has := r.facts("alpha"); has != asked {
					r.Errorf("the workspace has %s, and was asked for with %s", has, asked)
				}
				if a, err := r.own.BackedUp(r.Context(), "alpha"); err != nil || a.BackupRepository == nil || a.BackupRepository.ID != r.backups || a.Role != agentprotocol.RoleActive {
					r.Errorf("its host has the assignment %+v, %v", a, err)
				}
			})
		})
	}
}

// TestAFolderOfWhichNothingWasStoredIsFound has the agent's process end between the two steps
// with which a create makes a folder: the folder is there and empty, and nothing says whose it
// is. Without it the name is free, and the workspace can be created again.
func TestAFolderOfWhichNothingWasStoredIsFound(t *testing.T) {
	inBubble(t, func(r *rig) {
		r.backups = r.repositories("old")[0].ID
		time.Sleep(3 * time.Second)
		r.start("create", "alpha")
		if err := os.Mkdir(filepath.Join(r.root.Path(), "alpha"), 0o755); err != nil {
			r.Fatal(err)
		}
		r.restartAgent()
		time.Sleep(3 * time.Second)
		if has := r.facts("alpha"); has == "null" || strings.Contains(has, r.backups) {
			r.Errorf("the folder has %s", has)
		}
		r.removes("alpha")
		time.Sleep(3 * time.Second)
		if r.exists("alpha") {
			r.Fatal("the name is not free")
		}
		r.start("create", "alpha")
		r.do("alpha", func(*jobs.Run) { r.makes("alpha") })
		r.end("alpha", nil)
		time.Sleep(3 * time.Second)
		if a, err := r.own.BackedUp(r.Context(), "alpha"); err != nil || a.BackupRepository == nil || a.BackupRepository.ID != r.backups {
			r.Errorf("the workspace has the assignment %+v, %v", a, err)
		}
	})
}

// TestACreateThatAnEarlierReleaseDidNotFinishIsOver has a controller start with a row that such a
// release left of a create, which names no job: it had made no folder. One of the name is a
// workspace that is found, and without one the name is free.
func TestACreateThatAnEarlierReleaseDidNotFinishIsOver(t *testing.T) {
	for name, there := range map[string]bool{"a folder of the name is there": true, "none is there": false} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				backups := r.repositories("old")[0].ID
				r.network.Cut()
				r.stopController()
				if err := r.data.Update(r.Context(), func(tx *store.Tx) error {
					return tx.BeginCreate(store.Create{Workspace: "alpha", Host: hostOf("alpha")}, "", backups)
				}); err != nil {
					r.Fatal(err)
				}
				asked := r.facts("alpha")
				if there {
					if err := os.Mkdir(filepath.Join(r.root.Path(), "alpha"), 0o755); err != nil {
						r.Fatal(err)
					}
				}
				r.startController()
				r.connect()
				time.Sleep(5 * time.Second)
				if found := r.facts("alpha"); there == (found == "null") || strings.Contains(found, backups) {
					r.Errorf("the name has %s, and the create was asked with %s", found, asked)
				}
			})
		})
	}
}

// TestACreateOfANameWhoseCreateFailedEnds has a create name a key and fail before it issues
// it. Once its folder is removed the name is free, and nothing of the key is left that a
// later create could be out of date with.
func TestACreateOfANameWhoseCreateFailedEnds(t *testing.T) {
	inBubble(t, func(r *rig) {
		r.start("create", "alpha")
		r.do("alpha", func(run *jobs.Run) {
			r.makes("alpha")
			if _, err := r.own.NameFor(r.context, agentprotocol.Assignment{Workspace: "alpha"}, []string{"team"}, "workspaces/alpha"); err != nil {
				r.Error(err)
			}
		})
		r.end("alpha", errors.New("Xolotl does not answer"))
		time.Sleep(3 * time.Second)
		r.removes("alpha")
		time.Sleep(3 * time.Second)
		if r.exists("alpha") {
			r.Fatal("the name is not free")
		}
		before := len(r.network.Sent(agentprotocol.Controller, `"method":"start-job"`))
		if s := r.result(r.ask("create", "alpha")); s.err != nil {
			r.Errorf("the create came to %v", s.err)
		}
		if sent := len(r.network.Sent(agentprotocol.Controller, `"method":"start-job"`)) - before; sent != 1 {
			r.Errorf("%d commands were sent", sent)
		}
	})
}

// TestACommandOnWhichTheTwoDoNotAgreeEnds has the agent refuse each command as out of date. It
// is sent again after what the agent reported is recorded, and whoever asked then gets the
// refusal. The next command begins anew.
func TestACommandOnWhichTheTwoDoNotAgreeEnds(t *testing.T) {
	const atHand = "with the data at hand"
	for database, begins := range map[string]func(r *rig) func(){atHand: func(*rig) func() { return func() {} }, "while the data is busy": (*rig).locked, "while the data is slow": (*rig).occupied} {
		t.Run(database, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				p := r.peerOn(otherHost)
				r.has(mine)
				refusal := &agentprotocol.Error{Kind: agentprotocol.KindAssignmentOutdated, Message: "this host has newer values"}
				reported := 0
				value := func() string { return "value-" + strconv.Itoa(reported) }
				for range 4 {
					asked := r.ask("rebuild", mine)
					for i := range 3 {
						command, a := next[agentprotocol.StartJob](p)
						if has := command.Assignment.Values; reported > 0 && has[value()] == "" {
							r.Errorf("command %d has the values %v, and the host reported %s before", i+1, has, value())
						}
						over := begins(r)
						reported++
						p.sends(agentprotocol.WorkspaceReport{Report: agentprotocol.ReportedWorkspace{Workspace: mine, State: "stopped", Values: map[string]string{value(): mine}}})
						a.with(nil, refusal)
						synctest.Wait()
						if database != atHand && i < 2 && len(p.asked) != 0 {
							r.Error("a command is made before the report is recorded")
						}
						over()
						time.Sleep(time.Second)
					}
					time.Sleep(time.Minute)
					p.idle()
					var refused *agentprotocol.Error
					if s := r.result(asked); !errors.As(s.err, &refused) || refused.Kind != agentprotocol.KindAssignmentOutdated || s.job != nil {
						r.Errorf("who asked gets %+v", s)
					}
					if left := r.hosts.List(); len(left) != 0 {
						r.Errorf("the jobs are %s", text(left))
					}
				}
			})
		})
	}
}

// TestACommandIsForTheWorkspaceThatItWasAskedFor has the workspace of a delete be replaced by
// another of its name before the agent takes the command.
func TestACommandIsForTheWorkspaceThatItWasAskedFor(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		r.has(mine)
		asked := r.ask("commit", mine)
		start, a := next[agentprotocol.StartJob](p)
		p.sends(agentprotocol.WorkspaceReport{Report: agentprotocol.ReportedWorkspace{Workspace: mine, State: "stopped", EndedWorkspaceID: &start.Assignment.WorkspaceID}})
		a.with(nil, &agentprotocol.Error{Kind: agentprotocol.KindAssignmentOutdated, Message: "this host has a newer folder"})
		time.Sleep(time.Second)
		p.idle()
		if s := r.result(asked); !errors.Is(s.err, workspace.ErrNotFound) {
			r.Errorf("who asked gets %v", s.err)
		}
	})
}

// TestACommandOfAJobThatEndedIsNotSentAgain has a job's end come before the answer to its
// command, which is lost with the connection. The workspace is there, so nothing but the end
// keeps the command from being sent once more.
func TestACommandOfAJobThatEndedIsNotSentAgain(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		r.has(mine)
		asked := r.ask("rebuild", mine)
		command, _ := next[agentprotocol.StartJob](p)
		p.tells(command.JobID, mine, "rebuild", 1, "state", running)
		p.tells(command.JobID, mine, "rebuild", 2, "result", result("succeeded", ""))
		if s := r.result(asked); s.err != nil || s.job == nil {
			r.Errorf("who asked gets %+v", s)
		}
		p.returns(agentprotocol.Job{JobID: command.JobID, Workspace: mine, Operation: "rebuild", LastEventID: 2, Ended: true})
		time.Sleep(time.Minute)
		p.idle()
	})
}
