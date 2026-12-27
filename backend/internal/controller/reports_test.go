package controller_test

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// These tests have a host report its workspaces, and look at what the controller takes
// from that and what it does then.

func ref[T any](v T) *T { return &v }

// required has every workspace need these policies.
func (r *rig) required(policies ...string) {
	r.Helper()
	settings, _, err := r.data.Policies(r.Context())
	if err != nil {
		r.Fatal(err)
	}
	settings.Required = policies
	if _, err := r.data.SavePolicySettings(r.Context(), settings, []string{"base", "read", "write"}); err != nil {
		r.Fatal(err)
	}
}

func (r *rig) selection(workspace string) store.Selection {
	r.Helper()
	selection, err := r.data.Selection(r.Context(), workspace)
	if err != nil {
		r.Fatal(err)
	}
	return selection
}

// has checks a workspace's selection.
func (r *rig) selects(workspace string, imported bool, policies []string, values map[string]string) (revision int64) {
	r.Helper()
	synctest.Wait()
	got := r.selection(workspace)
	if got.Imported != imported || !slices.Equal(got.Policies, policies) || !maps.Equal(got.Values, values) {
		r.Errorf("the selection is %+v", got)
	}
	return got.Revision
}

// TestADiscoveryKeepsThePoliciesOfItsBinding has a folder be found whose host holds a
// container name for it. Its selection is what the binding holds, with the required
// policies. Until the agent has read that, nobody can edit the selection and its
// assignment says that it is not imported.
func TestADiscoveryKeepsThePoliciesOfItsBinding(t *testing.T) {
	amongPeers(t, func(r *rig) {
		r.required("base")
		p := r.peerOn(otherHost)
		p.quiet = true
		found := agentprotocol.ReportedWorkspace{Workspace: mine, State: "running", ContainerID: ref("c"), BoundNames: []string{mine},
			XolotlKey: ref("workspace/other"), Values: map[string]string{"team": "blue"}, AppliedRevision: ref(int64(4))}
		p.sends(agentprotocol.Inventory{Host: p.hello.Host, Workspaces: []agentprotocol.ReportedWorkspace{found}})
		values := map[string]string{"team": "blue"}
		unread := r.selects(mine, false, []string{"base"}, values)
		if a := p.assigned.Assignments; len(a) != 1 || a[0].SelectionImported || len(a[0].Policies) > 0 || a[0].XolotlKey == nil || *a[0].XolotlKey != "workspace/other" {
			r.Errorf("the host is assigned %s", text(a))
		}
		if _, err := r.data.SaveSelection(r.Context(), mine, []string{"base"}, unread, nil); err == nil {
			r.Error("a selection that the controller does not have is edited")
		}
		if p.tried.Load() != 0 {
			r.Error("the policies are applied before the binding was read")
		}

		found.Binding = &agentprotocol.Binding{Policies: []string{"read"}, Values: map[string]string{"team": "red", "area": "north"}}
		p.sends(agentprotocol.WorkspaceReport{Report: found})
		values["area"] = "north"
		taken := r.selects(mine, true, []string{"base", "read"}, values)
		if taken <= unread {
			r.Errorf("the revision %d follows %d", taken, unread)
		}
		if a := p.assigned.Assignments; !a[0].SelectionImported || !slices.Equal(a[0].Policies, []string{"base", "read"}) || a[0].SelectionRevision != taken {
			r.Errorf("the host is assigned %s", text(a))
		}
		// The binding lacks the required policy.
		if p.tried.Swap(0) != 1 {
			r.Error("the taken selection is not applied")
		}

		// The same report comes again, with what the binding holds by then, also after an edit.
		found.Binding = &agentprotocol.Binding{Policies: []string{"write"}, Values: map[string]string{}}
		p.sends(agentprotocol.WorkspaceReport{Report: found})
		if again := r.selects(mine, true, []string{"base", "read"}, values); again != taken {
			r.Errorf("the selection is taken again, as revision %d", again)
		}
		if _, err := r.data.SaveSelection(r.Context(), mine, []string{"base"}, taken, nil); err != nil {
			r.Fatal(err)
		}
		p.sends(agentprotocol.WorkspaceReport{Report: found})
		r.selects(mine, true, []string{"base"}, values)
	})
}

var commitA, commitB = strings.Repeat("a", 40), strings.Repeat("b", 40)

// TestADiscoveryWithoutANameHasTheRequiredPolicies has a folder be found that no container
// was ever bound for.
func TestADiscoveryWithoutANameHasTheRequiredPolicies(t *testing.T) {
	amongPeers(t, func(r *rig) {
		r.required("base")
		if _, err := r.data.RegisterTemplate(r.Context(), store.Template{Name: "Base", Address: "gh:example/base", Source: "https://github.com/example/base", CurrentVersion: "1.1.0", CurrentTag: "1.1.0", CurrentCommit: commitB, CheckedAt: time.Now(), Versions: []store.Version{{Version: "1.0.0", Tag: "1.0.0", Commit: commitA}, {Version: "1.1.0", Tag: "1.1.0", Commit: commitB}}}); err != nil {
			r.Fatal(err)
		}
		p := r.peerOn(otherHost)
		found := agentprotocol.ReportedWorkspace{Workspace: mine, State: "no-container", AppliedRecord: &agentprotocol.AppliedRecord{Source: "https://github.com/example/base", Ref: ref("1.0.0"), Commit: commitA}}
		p.sends(agentprotocol.WorkspaceReport{Report: found})
		r.selects(mine, true, []string{"base"}, map[string]string{})
		p.idle()
		if a := p.assigned.Assignments; len(a) != 1 || a[0].Template == nil || a[0].Applied == nil || a[0].Applied.Version == nil || *a[0].Applied.Version != "1.0.0" || a[0].BackupRepository != nil {
			r.Errorf("the host is assigned %s", text(a))
		}
		// Its folder says another version later.
		found.AppliedRecord = &agentprotocol.AppliedRecord{Source: "https://github.com/example/base", Ref: ref("1.1.0"), Commit: commitB}
		p.sends(agentprotocol.WorkspaceReport{Report: found})
		if applied, err := r.data.AppliedVersion(r.Context(), mine); err != nil || applied != (store.AppliedVersion{Version: "1.1.0", Commit: commitB}) {
			r.Errorf("the applied version is %+v, %v", applied, err)
		}
		if a := p.assigned.Assignments; a[0].Applied == nil || a[0].Applied.Version == nil || *a[0].Applied.Version != "1.1.0" {
			r.Errorf("the host is assigned %s", text(a))
		}
	})
}

// TestAStartAppliesWhatIsNotApplied has a controller start with workspaces whose binding does
// not have their selection. Each is tried once, with the host's first inventory.
func TestAStartAppliesWhatIsNotApplied(t *testing.T) {
	for name, c := range map[string]struct {
		has   agentprotocol.ReportedWorkspace
		tries int64
	}{
		"nothing known":    {agentprotocol.ReportedWorkspace{State: "running"}, 1},
		"another one":      {agentprotocol.ReportedWorkspace{State: "running", AppliedRevision: ref(int64(1))}, 1},
		"the present one":  {agentprotocol.ReportedWorkspace{State: "running", AppliedRevision: ref(int64(2))}, 0},
		"no folder":        {agentprotocol.ReportedWorkspace{State: "no-folder", BoundNames: []string{mine}}, 0},
		"not on this host": {agentprotocol.ReportedWorkspace{State: "no-folder"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				r.has(mine)
				if err := r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.SetCreateSelection(mine, []string{"read"}, []string{"read"}) }); err != nil {
					r.Fatal(err)
				}
				if _, err := r.data.SaveSelection(r.Context(), mine, []string{"read", "write"}, 1, []string{"write"}); err != nil {
					r.Fatal(err)
				}
				p := r.peerOn(otherHost)
				p.quiet = true
				c.has.Workspace = mine
				inventory := agentprotocol.Inventory{Host: p.hello.Host, Workspaces: []agentprotocol.ReportedWorkspace{c.has}}
				tried := func(want int64) {
					r.Helper()
					if got := p.tried.Swap(0); got != want {
						r.Errorf("the policies are tried %d times, not %d", got, want)
					}
				}
				tried(0)
				p.sends(inventory)
				tried(c.tries)
				// The agent was busy, so they stay queued: its next session has them tried, and not
				// its next inventory.
				p.sends(inventory)
				tried(0)
			})
		})
	}
}

// TestPoliciesWaitForTheFirstAssignments has a host send its inventory before it has answered the
// first assignments of its session. What the controller starts by itself waits for that answer, or
// for the session after when this one ends before.
func TestPoliciesWaitForTheFirstAssignments(t *testing.T) {
	for name, ends := range map[string]bool{"they are answered": false, "the session ends": true} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				p := r.peerOn(otherHost)
				r.has(mine)
				if err := r.data.Update(r.Context(), func(tx *store.Tx) error {
					return tx.SetCreateSelection(mine, []string{"read"}, []string{"read"})
				}); err != nil {
					r.Fatal(err)
				}
				synctest.Wait()
				p.cut()
				stored := make(chan struct{})
				p.assigns = func(a agentprotocol.Assign) (agentprotocol.Result, error) {
					<-stored
					p.assigned = a
					return agentprotocol.AssignResult{Revision: a.Revision}, nil
				}
				p.waits()
				p.sends(agentprotocol.Inventory{Host: p.hello.Host, Workspaces: []agentprotocol.ReportedWorkspace{{Workspace: mine, State: "running"}}})
				p.idle()
				if ends {
					p.network.Cut()
					synctest.Wait()
				}
				close(stored)
				if ends {
					p.waits()
				}
				if start, _ := next[agentprotocol.StartJob](p); start.Operation != agentprotocol.OperationApplyPolicies {
					r.Errorf("asked for %s", start.Operation)
				}
				p.idle()
			})
		})
	}
}

// TestNothingIsConcludedWhileDockerIsAway has the container's state stay what it was.
func TestNothingIsConcludedWhileDockerIsAway(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		says := func(report agentprotocol.ReportedWorkspace, state, container string, silent bool) {
			r.Helper()
			report.Workspace = mine
			p.sends(agentprotocol.WorkspaceReport{Report: report})
			if err := r.data.Update(r.Context(), func(tx *store.Tx) error {
				got, found, err := tx.Report(otherHost, mine)
				if !found || got.State != state || got.ContainerID != container || got.Silent != silent {
					r.Errorf("the report is %+v, %v", got, found)
				}
				return err
			}); err != nil {
				r.Error(err)
			}
		}
		says(agentprotocol.ReportedWorkspace{State: "unknown"}, "", "", true)
		says(agentprotocol.ReportedWorkspace{State: "running", ContainerID: ref("c")}, "running", "c", false)
		says(agentprotocol.ReportedWorkspace{State: "unknown"}, "running", "c", true)
		says(agentprotocol.ReportedWorkspace{State: "unknown"}, "running", "c", true)
		says(agentprotocol.ReportedWorkspace{State: "no-container"}, "no-container", "", false)
	})
}

// TestTheEndOfAJobComesAfterWhatItLeft has the data in use as a job's reports and its end
// arrive. Whoever sees the end finds what was reported before it.
func TestTheEndOfAJobComesAfterWhatItLeft(t *testing.T) {
	for _, operation := range []string{"create", "rebuild"} {
		for database, begins := range databases {
			t.Run(operation+"/"+database, func(t *testing.T) {
				amongPeers(t, func(r *rig) {
					p := r.peerOn(otherHost)
					if operation != "create" {
						r.has(mine)
					}
					asked := r.ask(operation, mine)
					start, a := next[agentprotocol.StartJob](p)
					a.with(agentprotocol.StartJobResult{JobID: start.JobID}, nil)
					p.tells(start.JobID, mine, operation, 1, "state", running)
					job := r.result(asked).job
					saw := make(chan store.HostReport, 1)
					go func() {
						<-job.Done()
						_ = r.data.Update(r.Context(), func(tx *store.Tx) error {
							reports, err := tx.ReportsOf(mine)
							if len(reports) == 1 {
								saw <- reports[0]
							}
							return err
						})
					}()
					over := begins(r)
					for _, state := range []string{"no-container", "running"} {
						p.sends(agentprotocol.WorkspaceReport{Report: agentprotocol.ReportedWorkspace{Workspace: mine, State: state}})
					}
					p.tells(start.JobID, mine, operation, 2, "result", result("succeeded", ""))
					if database != "" {
						time.Sleep(time.Second)
						if job.Snapshot().State.Terminal() {
							r.Error("the job has ended before what it left is recorded")
						}
					}
					over()
					synctest.Wait()
					select {
					case report := <-saw:
						if report.State != "running" {
							r.Errorf("at the end the host has %+v", report)
						}
					default:
						r.Errorf("the job is %s, and nothing was reported before", job.Snapshot().State)
					}
					if on, err := r.data.Host(r.Context(), mine); err != nil || on != otherHost {
						r.Errorf("the workspace is on %q, %v", on, err)
					}
				})
			})
		}
	}
}

// TestACreateOfAnEarlierReleaseIsSettledByTheFirstInventory has a create in the data whose
// process is gone, as an upgrade leaves it.
func TestACreateOfAnEarlierReleaseIsSettledByTheFirstInventory(t *testing.T) {
	for _, has := range []string{"nothing", "something"} {
		t.Run(has, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				if err := errors.Join(r.data.AddHost(r.Context(), otherHost), r.data.Update(r.Context(), func(tx *store.Tx) error {
					return tx.BeginCreate(store.Create{Workspace: sample, Host: otherHost}, "", "")
				})); err != nil {
					r.Fatal(err)
				}
				p := r.peerOn(otherHost)
				if !r.exists(sample) {
					r.Fatal("the name is released before the host has said what it has")
				}
				p.inventories(has)
				if r.exists(sample) != (has == "something") {
					r.Errorf("the workspace is there: %v", r.exists(sample))
				}
				if left, err := r.data.Creates(r.Context()); err != nil || len(left) > 0 {
					r.Errorf("the creates are %+v, %v", left, err)
				}
			})
		})
	}
}
