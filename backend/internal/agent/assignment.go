// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
// ---

package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
)

// errOutdated is what a refusal for an assignment that is out of date wraps.
var errOutdated = errors.New("the assignment is out of date")

// current refuses an assignment that lacks what a job of the workspace changed. A
// look that fails says neither, so it is made again until the session ends.
func (a *Agent) current(ctx context.Context, given agentprotocol.Assignment) error {
	var newest agentprotocol.Assignment
	if err := retry.Until(ctx, func(err error) {
		a.opts.Logf("menagerie: reading the assignment of workspace %s, which is tried again: %v", given.Workspace, err)
	}, func(ctx context.Context) (err error) {
		newest, err = a.opts.Assigned(ctx, given.Workspace)
		return err
	}); err != nil {
		return err
	}
	if part := outdated(given, newest); part != "" {
		return fmt.Errorf("%w: %w", errOutdated, &agentprotocol.Error{Kind: agentprotocol.KindAssignmentOutdated,
			Message: fmt.Sprintf("a job has changed the %s of workspace %s since this command was made", part, given.Workspace)})
	}
	return nil
}

// outdated names the part of an assignment that a job has changed since it was
// made, "" for none. These are the parts a job can change: a move-backup the backup
// repository, a create, an upgrade and an apply-branch the applied version, and any
// that provisions the selection it imports, the values and the Xolotl key. What
// only a manager changes is not compared: the controller is the first to know it.
func outdated(given, newest agentprotocol.Assignment) string {
	switch {
	case repository(given) != repository(newest):
		return "backup repository"
	case applied(given) != applied(newest):
		return "applied version"
	case given.SelectionRevision < newest.SelectionRevision, !maps.Equal(given.Values, newest.Values):
		return "policy selection"
	case value(given.XolotlKey) != value(newest.XolotlKey):
		return "Xolotl key"
	}
	return ""
}

func repository(a agentprotocol.Assignment) string {
	if a.BackupRepository == nil {
		return ""
	}
	return a.BackupRepository.ID
}

func applied(a agentprotocol.Assignment) [2]string {
	if a.Applied == nil {
		return [2]string{}
	}
	return [2]string{value(a.Applied.Version), value(a.Applied.Commit)}
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
