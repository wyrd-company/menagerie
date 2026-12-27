// ---
// relationships:
//   implements: menagerie
//   references: [workspace-api, workspace-delete-loses-ignored-files]
// ---

package workflows

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
)

// delete checks a delete. It changes nothing. A workspace whose folder is gone
// and for which this host still holds a name or a key, listed as no-folder,
// is deleted too.
func (w *Workflows) delete(ctx context.Context, command agentprotocol.StartJob) (jobsRunner, error) {
	name := command.Assignment.Workspace
	folder, err := agent.ExistingFolder(w.opts.Root, name)
	var missing *agentprotocol.Error
	if errors.As(err, &missing) && missing.Kind == agent.KindWorkspaceNotFound {
		holds, holdsErr := w.opts.Holds(ctx, name)
		if holdsErr != nil {
			return nil, holdsErr
		}
		if holds {
			folder, err = w.opts.Root.FolderPath(name)
		}
	}
	if err != nil {
		return nil, err
	}
	runtime := w.opts.Runtime(command.Assignment)
	return func(ctx context.Context, run *jobs.Run) error {
		err := runtime.Delete(ctx, folder, run, func(ctx context.Context) error {
			return w.saveBeforeDelete(ctx, run, folder, name, w.backups(command.Assignment))
		})
		if err != nil && !nothingRemoved(err) {
			fmt.Fprintln(run.Log(""), "the delete did not finish, and what it removed stays removed; delete the workspace again to continue")
		}
		return agent.ContainerFailure(err)
	}, nil
}

// nothingRemoved says that a delete failed in a way that removed nothing, which
// its message says.
func nothingRemoved(err error) bool {
	var failure *jobs.Failure
	if !errors.As(err, &failure) {
		return false
	}
	return failure.Kind == provisioning.KindUnavailable || failure.Kind == KindBackupFailed
}

// saveBeforeDelete commits and backs up what the backup can hold. A folder with
// no applied record has no backup.
func (w *Workflows) saveBeforeDelete(ctx context.Context, run *jobs.Run, folder, name string, to backupOf) error {
	if _, err := os.Lstat(filepath.Join(run.Own(folder), backup.RecordName)); errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(run.Log(""), "the folder has no applied record, so it has no backup")
		return nil
	} else if err != nil {
		return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("reading the applied record failed: %w; nothing was removed", err)}
	}
	if err := run.Phase("commit"); err != nil {
		return fmt.Errorf("%w; nothing was removed", err)
	}
	commit, err := backup.CommitAll(run.Own(folder), name, fmt.Sprintf("Back up workspace %s before its delete", name), run.Log("commit: "))
	if err != nil {
		return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("committing the workspace's changes failed: %w; nothing was removed", err)}
	}
	if commit.Changed {
		fmt.Fprintf(run.Log(""), "committed %s on branch %s\n", commit.Hash, name)
	} else {
		fmt.Fprintf(run.Log(""), "nothing to commit; branch %s is at %s\n", name, commit.Hash)
	}
	if err := run.Phase("backup"); err != nil {
		return fmt.Errorf("%w; nothing was removed", err)
	}
	if err := push(ctx, to, folder, name, run); err != nil {
		return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("backing up the workspace failed; branch %s is at %s; nothing was removed", name, commit.Hash)}
	}
	return nil
}
