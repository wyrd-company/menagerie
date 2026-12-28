// ---
// relationships:
//   implements: [workspace-api, controller-and-agents]
//   references: workspace-moves
// ---

package workflows

import (
	"context"
	"errors"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// KindUnknownCopy refuses to remove a folder that is not one whose name another host's workspace
// has.
const KindUnknownCopy = "unknown-copy"

// removeCopy removes a folder of this host whose name a workspace of another host has. The command
// is of that workspace, so that this host knows which one has the name.
func (w *Workflows) removeCopy(ctx context.Context, command agentprotocol.StartJob) (jobsRunner, error) {
	folder, err := agent.ExistingFolder(w.opts.Root, command.Assignment.Workspace)
	var missing *agentprotocol.Error
	if errors.As(err, &missing) && missing.Kind == agent.KindWorkspaceNotFound {
		return nil, &agentprotocol.Error{Kind: KindUnknownCopy, Message: missing.Message}
	}
	if err != nil {
		return nil, err
	}
	runtime := w.opts.Runtime(command.Assignment)
	is, err := runtime.Copy(ctx, folder)
	if errors.Is(err, agentstore.ErrNoCopy) {
		return nil, &agentprotocol.Error{Kind: KindUnknownCopy, Message: err.Error()}
	}
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, run *jobs.Run) error {
		return agent.ContainerFailure(runtime.RemoveCopy(ctx, folder, is, run))
	}, nil
}
