package agent_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

const (
	kit     = "gh:example-org/kit"
	commit1 = "1000000000000000000000000000000000000001"
	commit2 = "2000000000000000000000000000000000000002"
)

func none(*rig) agent.Operations { return nil }

// said is a report in short: "alpha=running" or "alpha gone", and an inventory in brackets.
func said(reports []agentprotocol.Report) string {
	short := func(w agentprotocol.ReportedWorkspace) string {
		if w.State == agentprotocol.StateNoFolder && len(w.BoundNames) == 0 && w.XolotlKey == nil {
			return w.Workspace + " gone"
		}
		return w.Workspace + "=" + w.State
	}
	var out []string
	for _, report := range reports {
		switch m := report.(type) {
		case agentprotocol.Inventory:
			var all []string
			for _, w := range m.Workspaces {
				all = append(all, short(w))
			}
			out = append(out, "["+strings.Join(all, " ")+"]")
		case agentprotocol.WorkspaceReport:
			out = append(out, short(m.Report))
		case agentprotocol.JobEvent:
			if m.Event.Type == jobs.EventResult {
				out = append(out, m.Workspace+" ended")
			}
		}
	}
	return strings.Join(out, ", ")
}

// rootProblem is why the host cannot use its workspace root, by the last inventory of reports.
func rootProblem(t *testing.T, reports []agentprotocol.Report) string {
	t.Helper()
	for _, report := range slices.Backward(reports) {
		if m, ok := report.(agentprotocol.Inventory); ok {
			if m.Host.WorkspaceRootProblem == nil {
				return ""
			}
			return m.Host.WorkspaceRootProblem.Message
		}
	}
	t.Fatal("no inventory came")
	return ""
}

func (r *rig) wants(what, want string) {
	r.Helper()
	if got := said(r.reports()); got != want {
		r.Errorf("%s: the agent reports %q, not %q", what, got, want)
	}
}

// TestTheInventoryIsWhatIsOnTheHost reports each folder and each workspace that the host
// still holds something for, and says of each what the host has of it.
func TestTheInventoryIsWhatIsOnTheHost(t *testing.T) {
	inBubble(t, none, func(r *rig) {
		r.session()
		reports := r.reports()
		if len(reports) != 1 {
			r.Fatalf("a session begins with %s", said(reports))
		}
		inventory := reports[0].(agentprotocol.Inventory)
		if got := said(reports); got != "[alpha=running beta=no-container gone=no-folder]" {
			r.Fatalf("the host has %s", got)
		}
		alpha := inventory.Workspaces[0]
		if *alpha.ContainerID != "of-alpha" || *alpha.AppliedRecord.Ref != "1.0.0" || alpha.AppliedRecord.Commit != commit1 || alpha.AppliedRecord.Source != kit ||
			!slices.Equal(alpha.BoundNames, []string{"alpha"}) || *alpha.XolotlKey != "workspaces/alpha" || alpha.Values["team"] != "crew" ||
			*alpha.AppliedRevision != 3 || alpha.ApplyFailure.Kind != "binding-pending" || *alpha.FailedRevision != 4 || !alpha.Removing || alpha.Binding != nil {
			r.Errorf("alpha is %+v", alpha)
		}
		if beta := inventory.Workspaces[1]; beta.ContainerID != nil || beta.AppliedRecord != nil || beta.XolotlKey != nil || beta.Removing {
			r.Errorf("beta is %+v", beta)
		}
		if gone := inventory.Workspaces[2]; !slices.Equal(gone.BoundNames, []string{"gone"}) || gone.XolotlKey == nil || *gone.XolotlKey != "workspaces/gone" {
			r.Errorf("gone is %+v", gone)
		}
		if inventory.Host.WorkspaceRoot != "/srv/workspaces" {
			r.Errorf("the host is %+v", inventory.Host)
		}
	}, func(r *rig) {
		r.applies("alpha", kit, "1.0.0", commit1)
		r.makes("beta", ".hidden")
		r.states["alpha"] = "running"
		revision := int64(3)
		r.ok(r.data.Update(context.Background(), func(tx *agentstore.Tx) error {
			return tx.Add(agentstore.Workspace{Name: "alpha", Held: agentstore.Held{Names: []agentstore.Name{{Name: "alpha", Agent: "a", Current: true}}},
				Named: agentstore.Named{Key: "workspaces/alpha", Values: map[string]string{"team": "crew"}}, Removing: "1:2",
				AppliedRevision: &revision, Failure: &agentstore.ApplyFailure{Kind: "binding-pending"}, SelectionRevision: 4})
		}), r.data.HoldName(context.Background(), "gone", "gone", "a", true), r.data.HoldKey(context.Background(), "gone", agentstore.Key{Policy: "workspaces", Name: "gone"}))
		alpha := assignment("alpha")
		alpha.SelectionRevision = 4
		r.assigned(alpha)
	})
}

// TestAChangeIsReportedOnce follows what a session hears after its inventory: only what
// changed, whether a job, a container or a hand changed it.
func TestAChangeIsReportedOnce(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations {
		return agent.Operations{"stop": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
			return func(context.Context, *jobs.Run) error { r.with(func() { r.states["alpha"] = "stopped" }); return nil }, nil
		}, "start": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
			return func(context.Context, *jobs.Run) error { return nil }, nil
		}}
	}, func(r *rig) {
		s := r.session()
		r.wants("a new session", "[alpha=running]")
		time.Sleep(time.Minute)
		r.wants("nothing", "")
		if _, err := ask(r, s, start(jobA, "stop", "alpha")); err != nil {
			r.Fatal(err)
		}
		r.wants("a job", "alpha=stopped, alpha ended")
		if _, err := ask(r, s, start(jobB, "start", "alpha")); err != nil {
			r.Fatal(err)
		}
		r.wants("a job that changes nothing", "alpha ended")
		r.with(func() { r.states["alpha"] = "running" })
		time.Sleep(time.Minute)
		r.wants("a container that nobody told of", "")
		r.containers <- "alpha"
		r.wants("a container that changed", "alpha=running")
		r.containers <- "alpha"
		r.wants("the same again", "")
		r.makes("beta")
		time.Sleep(3 * time.Second)
		r.wants("a folder made by hand", "beta=no-container")
		// It is a clone, whose files come later.
		r.applies("beta", kit, "1.0.0", commit1)
		time.Sleep(time.Minute)
		if reports := r.reports(); len(reports) != 1 {
			r.Errorf("an applied record that came later: %s", said(reports))
		} else if beta := reports[0].(agentprotocol.WorkspaceReport).Report; beta.Workspace != "beta" || beta.AppliedRecord == nil || beta.AppliedRecord.Commit != commit1 {
			r.Errorf("an applied record that came later: %+v", beta)
		}
		r.ok(os.RemoveAll(r.folder("beta")))
		time.Sleep(3 * time.Second)
		r.wants("a folder removed by hand", "beta gone")
		r.again()
		r.wants("the next session", "[alpha=running]")
	}, func(r *rig) {
		r.applies("alpha", kit, "1.0.0", commit1)
		r.states["alpha"] = "running"
		r.assigned(assignment("alpha"))
	})
}

// TestNothingIsConcludedWhileTheHostDoesNotAnswer has Docker Engine away and then the
// workspace root: the folders are not gone, and their containers are not stopped.
func TestNothingIsConcludedWhileTheHostDoesNotAnswer(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations {
		return agent.Operations{"stop": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
			return func(context.Context, *jobs.Run) error { return nil }, nil
		}}
	}, func(r *rig) {
		s := r.session()
		r.wants("a new session", "[alpha=running]")
		r.with(func() { r.away = true })
		r.containers <- ""
		reports := r.reports()
		if said(reports) != "alpha=unknown" {
			r.Fatalf("while Docker Engine is away: %s", said(reports))
		}
		if alpha := reports[0].(agentprotocol.WorkspaceReport).Report; alpha.AppliedRecord == nil || alpha.AppliedRecord.Commit != commit1 {
			r.Errorf("the report lacks what the folder says: %+v", alpha)
		}
		if _, err := ask(r, s, start(jobA, "stop", "alpha")); err != nil {
			r.Fatal(err)
		}
		r.wants("a job meanwhile", "alpha ended")
		r.with(func() { r.away = false })
		r.containers <- ""
		r.wants("Docker Engine is back", "alpha=running")
		away := r.root.Path() + ".away"
		r.ok(os.Rename(r.root.Path(), away))
		time.Sleep(time.Minute)
		r.containers <- "alpha"
		r.wants("the workspace root is away", "[alpha=unknown]")
		r.again()
		r.wants("a session meanwhile", "[alpha=unknown]")
		r.ok(os.Rename(away, r.root.Path()))
		time.Sleep(3 * time.Second)
		r.wants("the workspace root is back", "[alpha=running]")
	}, func(r *rig) {
		r.applies("alpha", kit, "1.0.0", commit1)
		r.states["alpha"] = "running"
		r.assigned(assignment("alpha"))
	})
}

// TestALookThatHangsKeepsNothingElse has the container of one workspace never answer: each
// other is reported, its own jobs end with what is known without it, and no more looks
// wait than one.
func TestALookThatHangsKeepsNothingElse(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations {
		return agent.Operations{"stop": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
			return func(context.Context, *jobs.Run) error { return nil }, nil
		}}
	}, func(r *rig) {
		s := r.session()
		r.wants("a new session", "[alpha=no-container beta=no-container]")
		blocked, let := make(chan struct{}), make(chan struct{})
		looks := 0
		agent.Hang(r.agent, func(name string) {
			if name == "alpha" {
				if looks++; looks == 1 {
					close(blocked)
				}
				<-let
			}
		})
		r.containers <- "alpha"
		<-blocked
		for range 5 {
			r.containers <- "alpha"
		}
		r.with(func() { r.states["beta"] = "running" })
		r.containers <- "beta"
		r.wants("another workspace", "beta=running")
		if _, err := ask(r, s, start(jobA, "stop", "alpha")); err != nil {
			r.Fatal(err)
		}
		r.wants("its job, at first", "")
		time.Sleep(11 * time.Second)
		r.wants("its job", "alpha=unknown, alpha ended")
		if looks != 1 {
			r.Errorf("%d looks run at once", looks)
		}
		waited := make(chan struct{})
		for range 3 {
			go func() { r.agent.Look(); waited <- struct{}{} }()
			synctest.Wait()
		}
		close(let)
		synctest.Wait()
		for i := range 3 {
			select {
			case <-waited:
			default:
				r.Fatalf("%d of 3 who asked for a look meanwhile get none", 3-i)
			}
		}
		r.wants("it answers", "alpha=no-container")
		if looks > 3 {
			r.Errorf("%d looks ran", looks)
		}
	}, func(r *rig) {
		r.makes("alpha", "beta")
		r.assigned(assignment("alpha"), assignment("beta"))
	})
}

// TestTheEndOfAJobComesAfterWhatItLeft cuts the connection at each point between the end of
// a job's work and the event that says so. The host is reported before the slot is given
// back, and in each session before the end: a controller never hears of the end first,
// also when the inventory waits for another workspace.
func TestTheEndOfAJobComesAfterWhatItLeft(t *testing.T) {
	for _, point := range []string{"nowhere", "before the work ends", "as the host is looked at", "once it is reported", "before a look at another workspace hangs"} {
		t.Run("cut "+point, func(t *testing.T) {
			inBubble(t, func(r *rig) agent.Operations {
				return agent.Operations{"rebuild": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
					return func(context.Context, *jobs.Run) error {
						<-r.release
						r.with(func() { r.states["alpha"] = "running" })
						return nil
					}, nil
				}}
			}, func(r *rig) {
				s := r.session()
				if _, err := ask(r, s, start(jobA, "rebuild", "alpha")); err != nil {
					r.Fatal(err)
				}
				r.wants("while it works", "[alpha=no-container]")
				ends := 0
				cut := func() {
					if ends++; ends == 1 {
						r.controller.End("host-a", agentprotocol.Replaced)
						time.Sleep(time.Millisecond)
					}
				}
				var slot []string
				let := make(chan struct{})
				defer close(let)
				agent.Hang(r.agent, func(name string) {
					if name == "beta" {
						<-let
					}
					if _, busy := r.jobs.Active("alpha"); busy && name != "" {
						slot = append(slot, "looked at in the slot")
					}
					if name != "" && point == "as the host is looked at" {
						cut()
					}
				})
				switch point {
				case "before the work ends":
					cut()
				case "before a look at another workspace hangs":
					r.makes("beta")
					cut()
				case "once it is reported":
					agent.Reported(r.agent, cut)
				}
				close(r.release)
				r.jobs.Wait()
				first := r.reports()
				if len(slot) == 0 {
					r.Error("the slot was given back before the host was looked at")
				}
				if point == "nowhere" {
					if got := said(first); got != "alpha=running, alpha ended" {
						r.Errorf("the session hears %q", got)
					}
					return
				}
				if got := said(first); strings.Contains(got, "ended") && !strings.HasPrefix(got, "alpha=running") {
					r.Errorf("the session that is cut hears %q", got)
				}
				s = r.session()
				if _, err := ask(r, s, agentprotocol.JobEvents{JobID: jobA}); err != nil {
					r.Fatal(err)
				}
				got := said(r.reports())
				if point == "before a look at another workspace hangs" && got != "alpha=running, alpha ended" {
					r.Errorf("before its inventory the next session hears %q", got)
				}
				if ended, running := strings.Index(got, "alpha ended"), strings.Index(got, "alpha=running"); ended < 0 || running < 0 || running > ended {
					r.Errorf("the next session hears %q", got)
				}
			}, func(r *rig) {
				r.makes("alpha")
				r.assigned(assignment("alpha"))
			})
		})
	}
}

// TestAJobIsReportedInItsSlotWhileTheInventoryWaits ends a job in a session whose inventory
// waits for another workspace, with a look at its own that began before. What it left is
// reported before it gives back the slot, and the inventory has it too.
func TestAJobIsReportedInItsSlotWhileTheInventoryWaits(t *testing.T) {
	inBubble(t, func(r *rig) agent.Operations {
		return agent.Operations{"rebuild": func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
			return func(context.Context, *jobs.Run) error {
				<-r.release
				r.with(func() { r.states["alpha"] = "running" })
				return nil
			}, nil
		}}
	}, func(r *rig) {
		s := r.session()
		if _, err := ask(r, s, start(jobA, "rebuild", "alpha")); err != nil {
			r.Fatal(err)
		}
		r.reports()
		let, ending, end := make(chan struct{}), make(chan struct{}), make(chan struct{})
		agent.Hang(r.agent, func(name string) {
			if name == "beta" {
				<-let
			}
		})
		r.makes("beta")
		r.again()
		r.wants("a session whose inventory waits", "")
		agent.Reported(r.agent, func() { close(ending); <-end })
		close(r.release)
		<-ending
		synctest.Wait()
		if _, busy := r.jobs.Active("alpha"); !busy {
			r.Fatal("the slot is free")
		}
		r.wants("in the slot", "alpha=running")
		close(end)
		r.wants("then", "alpha ended")
		close(let)
		r.wants("its inventory", "[alpha=running beta=no-container]")
	}, func(r *rig) {
		r.makes("alpha")
		r.assigned(assignment("alpha"))
	})
}

// TestALookThatAnswersAtTheLastMomentIsNotTakenBack has a look answer once the inventory that
// waited for it has given up, and before that has read what is known without it. What the look
// found is what stays.
func TestALookThatAnswersAtTheLastMomentIsNotTakenBack(t *testing.T) {
	inBubble(t, none, func(r *rig) {
		r.session()
		r.wants("a new session", "[alpha=no-container]")
		answers := make(chan struct{})
		r.with(func() { r.answers = answers })
		r.again()
		time.Sleep(9 * time.Second)
		// The look has read the data by now, and what the inventory reads waits for this.
		read, given := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(given)
			r.ok(r.data.Update(context.Background(), func(*agentstore.Tx) error { <-read; return nil }))
		}()
		time.Sleep(2 * time.Second)
		close(answers)
		synctest.Wait()
		close(read)
		<-given
		r.wants("after both", "[alpha=no-container]")
	}, func(r *rig) { r.makes("alpha") })
}

// TestTheBindingIsReadForAControllerThatLacksTheSelection reports what a binding holds only
// while the assignment has no selection, or there is no assignment, and asks Wyrwood
// again after it did not answer.
func TestTheBindingIsReadForAControllerThatLacksTheSelection(t *testing.T) {
	lacking := assignment("alpha")
	lacking.SelectionImported = false
	bindings := func(reports []agentprotocol.Report) string {
		var out []string
		for _, report := range reports {
			var all []agentprotocol.ReportedWorkspace
			switch m := report.(type) {
			case agentprotocol.Inventory:
				all = m.Workspaces
			case agentprotocol.WorkspaceReport:
				all = append(all, m.Report)
			}
			for _, w := range all {
				if w.Binding != nil {
					out = append(out, fmt.Sprint(w.Workspace, w.Binding.Policies, w.Binding.Values))
				}
			}
		}
		return strings.Join(out, ", ")
	}
	inBubble(t, func(r *rig) agent.Operations {
		return agent.Operations{"start": r.waiting, "stop": r.waiting}
	}, func(r *rig) {
		s := r.session()
		if got := bindings(r.reports()); got != "found[ssh] map[team:crew]" {
			r.Errorf("a new session hears of the bindings %q", got)
		}
		r.with(func() { r.unread = true })
		r.assign(lacking, assignment("beta"))
		if got := bindings(r.reports()); got != "" {
			r.Errorf("while Wyrwood is away: %q", got)
		}
		// A job that needs it is not refused: it fails and says why, as before.
		command := start(jobA, "start", "alpha")
		command.Assignment = lacking
		if _, err := ask(r, s, command); err != nil {
			r.Errorf("a job that needs the selection, while Wyrwood is away: %v", err)
		}
		close(r.release)
		r.jobs.Wait()
		r.with(func() { r.unread = false })
		r.reports()
		time.Sleep(61 * time.Second)
		if got := bindings(r.reports()); got != "alpha[deploy] map[]" {
			r.Errorf("Wyrwood is back: %q", got)
		}
		// The controller has it on its way, so a command made before is out of date.
		command.JobID = jobB
		if _, err := ask(r, s, command); kind(err) != "assignment-outdated" {
			r.Errorf("a command made before: %v", err)
		}
		command.Operation = "stop"
		if _, err := ask(r, s, command); err != nil {
			r.Errorf("a job that needs no selection: %v", err)
		}
		r.assign(assignment("alpha"), assignment("beta"))
		r.containers <- ""
		r.again()
		if got := bindings(r.reports()); got != "found[ssh] map[team:crew]" {
			r.Errorf("once it is imported: %q", got)
		}
	}, func(r *rig) {
		for _, name := range []string{"alpha", "beta", "found"} {
			r.applies(name, kit, "1.0.0", commit1)
		}
		r.bindings["alpha"] = agentprotocol.Binding{Policies: []string{"deploy"}}
		r.bindings["beta"] = agentprotocol.Binding{Policies: []string{"never"}}
		r.bindings["found"] = agentprotocol.Binding{Policies: []string{"ssh"}, Values: map[string]string{"team": "crew"}}
		for _, name := range []string{"alpha", "beta", "found"} {
			r.ok(r.data.HoldName(context.Background(), name, name, "a", true))
		}
		r.assigned(assignment("alpha"), assignment("beta"))
	})
}

// TestASelectionThatNoBindingHasToHoldIsApplied is of a workspace without a current name:
// a discovered one counts as applied once it is assigned. A failed attempt does not, nor
// does a selection that the controller does not have yet.
func TestASelectionThatNoBindingHasToHoldIsApplied(t *testing.T) {
	inBubble(t, none, func(r *rig) {
		r.session()
		r.reports()
		lacking := assignment("lacking")
		lacking.SelectionImported = false
		r.assign(assignment("found"), assignment("failed"), assignment("bound"), lacking)
		applied := map[string]*int64{}
		for _, report := range r.reports() {
			w := report.(agentprotocol.WorkspaceReport).Report
			applied[w.Workspace] = w.AppliedRevision
		}
		if applied["found"] == nil || *applied["found"] != 1 || applied["failed"] != nil || applied["bound"] != nil || applied["lacking"] != nil {
			r.Errorf("applied are %v", applied)
		}
	}, func(r *rig) {
		r.makes("found", "failed", "bound", "lacking")
		r.ok(r.data.HoldName(context.Background(), "bound", "bound", "a", true),
			r.data.ApplyFailed(context.Background(), "failed", 1, agentstore.ApplyFailure{Kind: "policy-outside-grant"}))
	})
}

// TestASessionIsNotKeptByTheHost has the agent's data busy as a session begins: the session
// opens, and hears of the host once the data can be read.
func TestASessionIsNotKeptByTheHost(t *testing.T) {
	inBubble(t, none, func(r *rig) {
		r.session()
		r.wants("a new session", "[alpha=no-container]")
		var release func()
		r.welcoming = func() { release = r.busy(); r.welcoming = nil }
		s := r.again()
		if s == nil {
			r.Fatal("no session")
		}
		r.wants("while the data is busy", "")
		release()
		r.wants("then", "[alpha=no-container]")
	}, func(r *rig) {
		r.makes("alpha")
		r.assigned(assignment("alpha"))
	})
}
