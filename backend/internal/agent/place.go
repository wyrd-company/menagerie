// ---
// relationships:
//   implements: [controller-and-agents]
//   references: [workspace-root]
// ---

package agent

import (
	"context"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Places gives each job of this host the folder of its workspace to work in, in the workspace
// root that is this host's by its data. A job that finds another root fails before its first
// step.
func Places(data *agentstore.Store, root *workspace.Root) func(ctx context.Context, name, operation string) (jobs.Place, error) {
	return func(ctx context.Context, name, operation string) (jobs.Place, error) {
		place, err := data.Place(ctx, root, name, operation == agentprotocol.OperationDelete || operation == agentprotocol.OperationRemoveCopy)
		if err != nil {
			return nil, err
		}
		return place, nil
	}
}
