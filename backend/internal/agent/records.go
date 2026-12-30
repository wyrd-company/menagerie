// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
// ---

package agent

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
)

// Records asks the controller to record what a job did last. The agent it is given to
// connects it.
type Records struct {
	a *Agent

	mu sync.Mutex
	// session is the last one that opened. arrived is closed, and replaced, when one has.
	session *agentsession.Session
	arrived chan struct{}
}

// NewRecords returns Records that no session carries yet.
func NewRecords() *Records { return &Records{arrived: make(chan struct{})} }

func (r *Records) of(a *Agent) { r.a = a }

func (r *Records) started(s *agentsession.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.session = s
	close(r.arrived)
	r.arrived = make(chan struct{})
}

// OpenCopy opens this host's side of a copy in the session that is open.
func (r *Records) OpenCopy(ctx context.Context, id string) (agentsession.Stream, error) {
	r.mu.Lock()
	s := r.session
	r.mu.Unlock()
	if s == nil {
		return nil, agentsession.ErrNotStarted
	}
	return s.OpenCopy(ctx, id)
}

// BackupRepository has the controller record that a job moved the backups of the workspace that
// its assignment is of to the repository that it verified. It is asked in each session until it answers, so it
// returns when this host has the assignment that says so, with its refusal, or when ctx
// ends.
//
// That it asks is stored before. When this process ends without the answer, the next one
// does not know which repository the workspace has, and leaves its commits and backups
// until the controller's next assignments say it.
func (r *Records) BackupRepository(ctx context.Context, job string, of agentprotocol.Assignment, to agentprotocol.BackupRepository) error {
	data, workspace := r.a.opts.Data, of.Workspace
	if err := retry.Until(ctx, r.a.logged("storing that the backups of workspace "+workspace+" moved"), func(ctx context.Context) error {
		return data.Recording(ctx, workspace, job, r.a.process)
	}); err != nil {
		return err
	}
	answer, err := r.ask(ctx, agentprotocol.RecordBackupRepository{JobID: job, Workspace: workspace, WorkspaceID: of.WorkspaceID, RepositoryID: to.ID, URL: to.URL})
	if err != nil {
		return err
	}
	if err := retry.Until(ctx, r.a.logged("storing which backup repository workspace "+workspace+" has"), func(ctx context.Context) error {
		return data.Recorded(ctx, workspace, job)
	}); err != nil {
		return err
	}
	if answer != nil {
		return answer
	}
	return nil
}

// ask makes a request in each session until the controller answers, nil or a refusal. An
// answer that decides nothing, as when the controller failed at it, is asked for again.
func (r *Records) ask(ctx context.Context, p agentprotocol.RecordBackupRepository) (*agentprotocol.Error, error) {
	for {
		r.mu.Lock()
		s, arrived := r.session, r.arrived
		r.mu.Unlock()
		if s != nil {
			_, err := agentsession.Call(ctx, s, p)
			var refused *agentprotocol.Error
			switch {
			case err == nil:
				return nil, nil
			case ctx.Err() != nil:
				return nil, ctx.Err()
			case errors.As(err, &refused) && refused.Kind != kindInternal:
				return refused, nil
			case refused != nil:
				select {
				case <-time.After(time.Second):
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}
		select {
		case <-arrived:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

const kindInternal = "internal-error"
