// ---
// relationships:
//   implements: [controller-and-agents, workspace-api]
//   references: agent-protocol
// ---

package controller

import (
	"maps"
	"slices"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// nameState is where a workspace's name is, by its name in the table of the package
// documentation. The tests make their cases from that table.
type nameState string

const (
	free     nameState = "free"
	creating nameState = "creating"
	held     nameState = "held"
)

// nameHappening is what can happen to a name, by its name in the table.
type nameHappening string

const (
	createIsOver    nameHappening = "its create is over"
	isReported      nameHappening = "its host reports"
	isReportedLater nameHappening = "a later process of its host reports"
	isElsewhere     nameHappening = "another host reports"
)

// presenceOf is what a host has of a name, by its last report.
type presenceOf string

const (
	nothing presenceOf = "nothing"
	// itself is the folder that the host says is this very workspace.
	itself presenceOf = "itself"
	// something is a folder, or a name or a key that is still held for one.
	something presenceOf = "something"
	// another is the folder of another workspace: the host has found the folder of the one
	// that has the name gone, and then this one.
	another presenceOf = "another"
	// unsaid is a folder whose container Docker Engine says nothing of, or a copy that a move
	// left or is making.
	unsaid presenceOf = "a folder, Docker away"
)

// has is what a report says of the name of a workspace, which is known by its ID, "" for a
// name that is free.
func has(r store.Report, found bool, id string) presenceOf {
	switch {
	case !found:
		return nothing
	case r.Copy != nil:
		// It is no workspace. The host that a move has given the workspace to says that of its
		// folder until it has the assignment.
		return unsaid
	case id != "" && r.WorkspaceID == id:
		return itself
	case r.Silent:
		return unsaid
	case id != "" && r.Ended == id && r.HasFolder():
		return another
	}
	return something
}

// after is the table of the package documentation: who has a name after something
// happened to it, where its host has what there says.
func (s nameState) after(h nameHappening, there presenceOf) nameState {
	switch {
	case s == creating && (h == createIsOver || h == isReportedLater):
		// Only the create could make the folder that is the workspace.
		if there == itself {
			return held
		}
		return free
	case s == held && (h == isReported || h == isReportedLater):
		if there == nothing || there == another {
			return free
		}
	}
	return s
}

// nameEvent is one happening with whose it is.
type nameEvent struct {
	// job is the create that is over.
	job string
	// host and process are those of a report. host is "" for the others.
	host, process string
}

// of names what happens to a name that a host has, or that is being created there.
func (x nameEvent) of(on string, create store.Create) nameHappening {
	switch {
	case x.host == "" && create.Job != x.job:
		// It is another create's end.
		return ""
	case x.host == "":
		return createIsOver
	case x.host != on:
		return isElsewhere
	case create.Workspace != "" && create.Process != x.process:
		return isReportedLater
	}
	return isReported
}

// settled is what followed for a name.
type settled struct {
	// discovered is the host on which a workspace was found, "" for none, and taken says
	// that the controller took its selection from its binding.
	discovered string
	taken      bool
	// dropped is the host that has ended the workspace that had the name, and has another
	// folder of it, "" for none. backups is the repository that the workspace had, by its name.
	dropped, backups string
}

// settle has something happen to a name, in the transaction in which it does. It is
// the one place where a workspace gets its data but by a create, and the one where it
// loses them.
func settle(tx *store.Tx, name string, x nameEvent) (out settled, err error) {
	on, err := tx.Host(name)
	if err != nil {
		return out, err
	}
	create, isBeingCreated, err := tx.Creating(name)
	if err != nil {
		return out, err
	}
	from := held
	switch {
	case on == "":
		from = free
	case isBeingCreated:
		from = creating
	}
	// gone is the workspace that had the name until now, by its ID.
	gone := ""
	if from != free {
		report, found, err := tx.Report(on, name)
		if err != nil {
			return out, err
		}
		id, err := tx.WorkspaceID(name)
		if err != nil {
			return out, err
		}
		there := has(report, found, id)
		to := from.after(x.of(on, create), there)
		if to == free {
			// What becomes of the name while the workspace is moved, the move decides.
			if _, moving, err := tx.UnfinishedMove(name); err != nil {
				return out, err
			} else if moving {
				to = from
			}
		}
		switch {
		case to == free:
			if from == held && there == another {
				had, _, err := tx.WorkspaceBackupRepository(name)
				if err != nil {
					return out, err
				}
				out.dropped, out.backups = on, had.Name
			}
			if err := tx.RemoveWorkspace(name); err != nil {
				return out, err
			}
			from, gone = free, id
		case to == held && from == creating:
			if err := tx.EndCreate(name); err != nil {
				return out, err
			}
		}
		// What a report says of a folder that is not the workspace, as while its create has
		// made none, is nothing of the workspace.
		if (from == held || from == creating && has(report, found, id) == itself) && x.host == on && found && report.Copy == nil {
			out.taken, err = take(tx, name, report)
			return out, err
		}
	}
	if from != free {
		return out, nil
	}
	// A name that is free is the workspace's of the first host that has something of
	// it: also when another host's workspace had it until now.
	reports, err := tx.ReportsOf(name)
	if err != nil {
		return out, err
	}
	// What the source of a move holds is the workspace that has gone elsewhere.
	i := slices.IndexFunc(reports, func(r store.HostReport) bool { return has(r.Report, true, "") == something && r.HeldFor == "" })
	if i < 0 {
		return out, nil
	}
	found := reports[i]
	// It is the workspace that its host knows, also for a database that is put back later. The one
	// that has just gone is over, whatever another host says of a folder that was copied with its ID.
	known := found.WorkspaceID
	if known == gone {
		known = ""
	}
	if err := tx.AddFoundWorkspace(name, found.Host, known); err != nil {
		return out, err
	}
	if len(found.BoundNames) > 0 {
		// Its binding has policies that no selection here has.
		if err := tx.LackSelection(name); err != nil {
			return out, err
		}
	}
	out.discovered = found.Host
	out.taken, err = take(tx, name, found.Report)
	return out, err
}

// take has a workspace's data take what its host reports of it and the controller owns:
// the template and version its applied record gives, the key and the values that its
// agent named, and a selection that the controller does not have.
func take(tx *store.Tx, name string, r store.Report) (taken bool, err error) {
	if r.Record != nil {
		if err := tx.ReadRecord(name, *r.Record); err != nil {
			return false, err
		}
	}
	if r.HasFolder() {
		if err := tx.SetNamed(name, r.XolotlKey, r.Values); err != nil {
			return false, err
		}
	}
	if r.Binding == nil {
		return false, nil
	}
	return tx.TakeSelection(name, r.Binding.Policies, r.Binding.Values)
}

// reported is a report as the data keep it. While Docker Engine does not answer, the
// container's state is what it said before.
func reported(r agentprotocol.ReportedWorkspace, before store.Report) store.Report {
	out := store.Report{WorkspaceID: value(r.WorkspaceID), Ended: value(r.EndedWorkspaceID), State: r.State, ContainerID: value(r.ContainerID), BoundNames: r.BoundNames, XolotlKey: value(r.XolotlKey), Values: maps.Clone(r.Values),
		AppliedRevision: r.AppliedRevision, FailedRevision: r.FailedRevision, Removing: r.Removing, HeldFor: value(r.HeldFor)}
	if r.State == agentprotocol.StateUnknown {
		out.State, out.ContainerID, out.Silent = "", "", true
		if before.HasFolder() {
			out.State, out.ContainerID = before.State, before.ContainerID
		}
	}
	if r.AppliedRecord != nil {
		out.Record = &applied.Record{Source: r.AppliedRecord.Source, Ref: value(r.AppliedRecord.Ref), Commit: r.AppliedRecord.Commit}
	}
	if r.ApplyFailure != nil {
		out.Failure = &store.ApplyFailure{Kind: r.ApplyFailure.Kind, Message: r.ApplyFailure.Message}
	}
	if r.Copy != nil {
		out.Copy = &store.Copy{State: r.Copy.State, Bytes: r.Copy.Bytes, Volumes: append([]string{}, r.Copy.Volumes...), At: r.Copy.At}
	}
	if r.Binding != nil {
		out.Binding = &store.Binding{Policies: r.Binding.Policies, Values: r.Binding.Values}
	}
	return out
}

// isGone says that a report is of a workspace that is no longer on its host.
func isGone(r agentprotocol.ReportedWorkspace) bool {
	return r.State == agentprotocol.StateNoFolder && len(r.BoundNames) == 0 && r.XolotlKey == nil
}

// record records what a process of a host's agent reports of one workspace.
func record(tx *store.Tx, host, process string, r agentprotocol.ReportedWorkspace) (settled, error) {
	if isGone(r) {
		return recordGone(tx, host, process, r.Workspace)
	}
	before, _, err := tx.Report(host, r.Workspace)
	if err != nil {
		return settled{}, err
	}
	if err := tx.SetReport(host, r.Workspace, reported(r, before)); err != nil {
		return settled{}, err
	}
	return settle(tx, r.Workspace, nameEvent{host: host, process: process})
}

func recordGone(tx *store.Tx, host, process, workspace string) (settled, error) {
	if err := tx.RemoveReport(host, workspace); err != nil {
		return settled{}, err
	}
	return settle(tx, workspace, nameEvent{host: host, process: process})
}

// recordAll records the whole inventory of a host. What it leaves out is not there, unless
// the host cannot use its workspace root: then nothing is concluded from that.
func recordAll(tx *store.Tx, host, process string, inventory agentprotocol.Inventory) (map[string]settled, error) {
	out := map[string]settled{}
	problem := inventory.Host.WorkspaceRootProblem
	if problem == nil {
		problem = &agentprotocol.WorkspaceRootProblem{}
	}
	if err := tx.SetRootProblem(host, problem.Message); err != nil {
		return nil, err
	}
	missing := map[string]bool{}
	names, err := tx.WorkspacesOf(host)
	if err != nil {
		return nil, err
	}
	before, err := tx.ReportsBy(host)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		missing[name] = true
	}
	for _, r := range before {
		missing[r.Workspace] = true
	}
	for _, r := range inventory.Workspaces {
		delete(missing, r.Workspace)
		if out[r.Workspace], err = record(tx, host, process, r); err != nil {
			return nil, err
		}
	}
	if problem.Message != "" {
		return out, nil
	}
	for _, name := range slices.Sorted(maps.Keys(missing)) {
		if out[name], err = recordGone(tx, host, process, name); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
