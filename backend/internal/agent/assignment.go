// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
// ---

package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// errOutdated is what a refusal for an assignment that is out of date wraps.
var errOutdated = errors.New("the assignment is out of date")

// assign stores the controller's assignments in place of the ones before. It needs no
// workspace's slot: a job works from its command's, and one that waits for the
// controller to record its repository waits for just this.
func (a *Agent) assign(ctx context.Context, _ *agentsession.Session, p agentprotocol.Assign) (out agentprotocol.AssignResult, err error) {
	var added []string
	if err := retry.Until(ctx, a.logged("storing the assignments of this host"), func(ctx context.Context) (err error) {
		out.Revision, added, err = a.opts.Data.Assign(ctx, p.Revision, p.Assignments, a.process)
		return err
	}); err != nil {
		return out, err
	}
	a.looks.assigned()
	for _, name := range added {
		a.looks.at(name)
	}
	for _, assignment := range p.Assignments {
		if !assignment.SelectionImported {
			a.looks.at(assignment.Workspace)
		}
	}
	return out, nil
}

// current refuses an assignment that lacks what a job of the workspace changed, and what
// the controller is still to be told: that is reported before the refusal. A look at
// the data that fails says neither, so it is made again until the session ends.
func (a *Agent) current(ctx context.Context, operation string, given agentprotocol.Assignment) error {
	name := given.Workspace
	// The folder can have gone, or another can be there, since it was last looked at.
	if _, _, _, ok := a.looks.folder(ctx, name); !ok {
		return ctx.Err()
	}
	absent, moving := false, false
	var stored *agentprotocol.Assignment
	var named agentstore.Named
	var recording string
	var another bool
	if err := retry.Until(ctx, a.logged("reading the assignment of workspace "+name), func(ctx context.Context) error {
		return a.opts.Data.Update(ctx, func(tx *agentstore.Tx) (err error) {
			stored, another, absent = nil, false, false
			if moving, err = tx.Moving(name); err != nil || moving {
				return err
			}
			if operation != agentprotocol.OperationCreate {
				if another, err = isAnother(tx, given); err != nil || another {
					absent = given.Role == agentprotocol.RoleCreating
					return err
				}
			}
			assignment, err := tx.Assignment(name)
			switch {
			case err == nil && assignment.WorkspaceID == given.WorkspaceID:
				stored = &assignment
			case err != nil && !errors.Is(err, agentstore.ErrNotAssigned):
				return err
			}
			if named, err = tx.Named(name); err != nil {
				return err
			}
			recording, err = tx.RecordingJob(name)
			return err
		})
	}); err != nil {
		return err
	}
	if moving {
		return &agentprotocol.Error{Kind: KindWorkspaceMoving, Message: fmt.Sprintf("workspace %s is being moved to another host", name)}
	}
	if absent {
		// Its create has not made it, and a folder of its name is someone else's.
		return &agentprotocol.Error{Kind: KindWorkspaceNotFound, Message: fmt.Sprintf("%v: %s", workspace.ErrNotFound, name)}
	}
	// The process that is recording holds the slot. Another command is busy
	// even while the old and new assignments differ.
	if active, ok := a.opts.Jobs.Active(name); recording != "" && ok && active.ID() == recording {
		busy := &jobs.BusyError{Workspace: name, ActiveJobID: recording}
		return &agentprotocol.Error{Kind: KindWorkspaceBusy, Message: busy.Error(), ActiveJobID: recording}
	}
	part := outdated(given, stored, named, a.record(name))
	if another {
		part = "folder"
	}
	switch {
	case part != "":
		a.looks.await(name)
	case recording != "":
		part = "backup repository"
	case !given.SelectionImported && changesBinding[operation]:
		// The controller can have it once the binding is read.
		if a.looks.await(name); a.looks.hasBinding(name) {
			part = "policy selection"
		}
	}
	if part == "" {
		return nil
	}
	return fmt.Errorf("%w: %w", errOutdated, &agentprotocol.Error{Kind: agentprotocol.KindAssignmentOutdated,
		Message: fmt.Sprintf("this host has a newer %s of workspace %s than this command", part, name)})
}

// isAnother says that the folder that is there is not the workspace that a command is of,
// whose own has gone or is still to be made by its create. The folder is that workspace
// otherwise, also when this host has not heard so before.
func isAnother(tx *agentstore.Tx, given agentprotocol.Assignment) (bool, error) {
	folder, err := tx.Folder(given.Workspace)
	if err != nil || !folder.There {
		return false, err
	}
	if ended, err := tx.Ended(given.WorkspaceID); err != nil || ended {
		return ended, err
	}
	if given.Role == agentprotocol.RoleCreating {
		return folder.ID != given.WorkspaceID, nil
	}
	_, err = tx.Take(given.Workspace, given.WorkspaceID, given.Role)
	return false, err
}

// changesBinding are the operations that can change a workspace's binding, for which
// the controller has to have its selection.
var changesBinding = map[string]bool{
	agentprotocol.OperationStart: true, agentprotocol.OperationRebuild: true, agentprotocol.OperationUpgrade: true,
	agentprotocol.OperationChangeAnswers: true,
	agentprotocol.OperationApplyBranch:   true, agentprotocol.OperationApplyPolicies: true,
}

// record is a workspace's applied record, nil for none that can be read.
func (a *Agent) record(name string) *applied.Record {
	folder, err := a.opts.HostRequests.Root.Folder(name)
	if err != nil {
		return nil
	}
	record, err := applied.Read(folder)
	if err != nil {
		return nil
	}
	return &record
}

// outdated names the part of a command's assignment that is older than what this host
// has, "" for none. These are the parts a job can change: a move-backup the backup
// repository, which the stored assignment has by the end of the job; a create, an
// upgrade and an apply-branch the applied version, which the folder's record says; and
// any that provisions the values and the Xolotl key, which this host named, and the
// selection that is taken from the binding. What only a manager changes is not compared:
// the controller is the first to know it.
//
// A command can also be newer than the stored assignment, which is on its way then. The
// controller sends it again, and by then it is stored.
func outdated(given agentprotocol.Assignment, stored *agentprotocol.Assignment, named agentstore.Named, record *applied.Record) string {
	key, value := named.Lacks(given)
	switch {
	case stored != nil && repository(given) != repository(*stored):
		return "backup repository"
	case stored != nil && given.SelectionRevision < stored.SelectionRevision:
		return "policy selection"
	case key:
		return "Xolotl key"
	case value:
		return "set of values"
	case record != nil && given.Template != nil && older(given.Applied, applied.Known(*record, given.Template.Source)):
		return "applied version"
	}
	return ""
}

func repository(a agentprotocol.Assignment) string {
	if a.BackupRepository == nil {
		return ""
	}
	return a.BackupRepository.ID
}

// older says that the controller has not read the applied record that the folder has: it
// has another commit, or another version of that commit. A version it does not know
// is no older one.
func older(given *agentprotocol.AppliedVersion, now applied.State) bool {
	var has applied.State
	if given != nil {
		has = applied.State{Version: value(given.Version), Commit: value(given.Commit)}
	}
	return has.Commit != now.Commit || has.Version != "" && now.Version != "" && has.Version != now.Version
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
