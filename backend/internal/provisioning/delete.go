// ---
// relationships:
//   implements: menagerie
//   references: [workspace-api, provisioning-declaration, workspace-delete-loses-ignored-files]
// ---

package provisioning

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Delete removes a workspace from the host. It reads what the workspace holds
// from Menagerie's data, stops the devcontainer and runs save, which
// commits and backs the workspace up. A failure there removes nothing. It then
// unbinds, removes the containers, revokes the keys, and removes the socket
// folder and the workspace folder, and last the workspace's data. Each step
// treats what is already gone as done, so a retried delete finds what is left.
// A workspace whose folder is gone, listed as no-folder, is deleted by the same
// steps without the stop, the backup and the folder's removal. A folder is gone only when it
// is not in the host's workspace root: while that is away, a delete fails, and what it had
// not removed by then stays.
func (s *Steps) Delete(ctx context.Context, folder string, p devcontainer.Progress, save func(context.Context) error) error {
	if err := p.Phase("read-definition"); err != nil {
		return fmt.Errorf("%w; nothing was removed", err)
	}
	workspace := filepath.Base(folder)
	held, err := s.opts.Data.Held(ctx, workspace)
	if err != nil {
		return err
	}
	if err := s.reaches(held); err != nil {
		return err
	}
	there, err := s.there(ctx, folder)
	if err != nil {
		return fmt.Errorf("reading the workspace folder failed: %w; nothing was removed", err)
	}
	if !there {
		fmt.Fprintln(p.Log(""), "the workspace's folder is gone, so only what Menagerie's data holds for it is removed")
	} else if err := s.saveBeforeRemoval(ctx, folder, p, save); err != nil {
		return err
	} else if still, err := s.there(ctx, folder); err != nil || !still {
		// What was saved can be that of another folder, or nothing.
		return fmt.Errorf("the workspace folder went away while it was backed up; nothing was removed: %w", cmp.Or(err, os.ErrNotExist))
	}

	if len(held.Names) > 0 {
		if err := p.Phase("unbind"); err != nil {
			return fmt.Errorf("%w; nothing was removed", err)
		}
	}
	for _, name := range held.Names {
		if err := p.Here(); err != nil {
			return err
		}
		if err := s.removeBinding(ctx, workspace, name, p); err != nil {
			return err
		}
		fmt.Fprintf(p.Log(""), "binding of %s is gone\n", name.Name)
	}
	if err := s.opts.Runtime.RemoveContainers(ctx, folder, p); err != nil {
		return err
	}
	if len(held.Keys) > 0 {
		if err := p.Phase("revoke-key"); err != nil {
			return err
		}
	}
	for _, key := range held.Keys {
		if err := p.Here(); err != nil {
			return err
		}
		if err := s.revokeKey(ctx, workspace, key, p); err != nil {
			return err
		}
	}
	// Every name and key is gone. Once the removal takes the repository, a retry
	// does not back up what is left of the folder, and no job starts its
	// devcontainer. The state ends while the empty folder still stands, so it
	// never outlives the folder it is about. A folder that is gone has none.
	if err := p.Here(); err != nil {
		return err
	}
	is, err := folderID(folder)
	if err != nil {
		return err
	}
	if err := s.opts.Data.SetRemoving(ctx, workspace, is); err != nil {
		return err
	}
	err = s.opts.Runtime.RemoveFolder(ctx, folder, p, func() error { return s.opts.Data.SetRemoving(ctx, workspace, "") })
	if err != nil {
		return err
	}
	if left, err := s.there(ctx, folder); err != nil || left {
		return fmt.Errorf("the workspace folder may still be there; delete the workspace again: %w", cmp.Or(err, os.ErrExist))
	}
	return s.opts.Data.RemoveWorkspace(ctx, workspace)
}

// there says whether a workspace's folder is in the host's workspace root, and fails, with a
// *workspace.Unusable, while that cannot be used.
func (s *Steps) there(ctx context.Context, folder string) (bool, error) {
	root, err := workspace.NewRoot(filepath.Dir(folder))
	if err != nil {
		return false, &workspace.Unusable{Message: err.Error()}
	}
	return s.opts.Data.SeeFolder(ctx, root, filepath.Base(folder))
}

// reaches fails a delete, as KindUnavailable and with nothing changed, when the
// workspace holds a name or a key and configuration lacks the section that
// reaches it.
func (s *Steps) reaches(held agentstore.Held) error {
	for _, name := range held.Names {
		if err := s.reachesBinding(name); err != nil {
			var failure *jobs.Failure
			if errors.As(err, &failure) {
				failure.Err = fmt.Errorf("%w; nothing was removed", failure.Err)
			}
			return err
		}
	}
	if len(held.Keys) > 0 && s.opts.Keys == nil {
		return &jobs.Failure{Kind: KindUnavailable, Err: fmt.Errorf("the workspace holds Xolotl key %s, and the configuration has no provisioning.xolotl; nothing was removed", held.Keys[0])}
	}
	return nil
}

// saveBeforeRemoval stops the devcontainer and runs save, unless an earlier
// delete already backed the folder up and began to remove it.
func (s *Steps) saveBeforeRemoval(ctx context.Context, folder string, p devcontainer.Progress, save func(context.Context) error) error {
	if err := s.opts.Runtime.Stop(ctx, folder, p); err != nil {
		return err
	}
	began, err := s.opts.Data.Removing(ctx, filepath.Base(folder))
	if err != nil {
		return err
	}
	if err := p.Here(); err != nil {
		return err
	}
	if began, err := removalBegan(began, folder); err != nil {
		return fmt.Errorf("%w; nothing was removed", err)
	} else if began {
		fmt.Fprintln(p.Log(""), "an earlier delete backed this workspace up and began to remove its folder, so there is no backup to make")
		return nil
	}
	if err := save(ctx); err != nil {
		fmt.Fprintln(p.Log(""), stoppedNotice)
		return err
	}
	return nil
}

// folderID names a folder as the host's file system knows it, or is "" when it
// is not there, which no state matches.
func folderID(folder string) (string, error) {
	info, err := os.Lstat(folder)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the workspace folder: %w", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", nil
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}

// removalBegan says that a delete backed this folder up and has taken its
// repository. The recorded folder alone does not say so: a removal that stopped
// before it took the repository leaves a folder that jobs can still change, and
// another folder can stand under this name. Each job that writes to a folder
// needs its repository, so with the repository gone nothing was written after
// the backup. What cannot be read says neither.
func removalBegan(removing, folder string) (bool, error) {
	if is, err := folderID(folder); err != nil || removing == "" || removing != is {
		return false, err
	}
	switch _, err := os.Lstat(filepath.Join(folder, ".git")); {
	case err == nil:
		return false, nil
	case !errors.Is(err, os.ErrNotExist):
		return false, fmt.Errorf("read the workspace's repository: %w", err)
	}
	// The path led to that folder before and after it had no repository.
	is, err := folderID(folder)
	return removing == is, err
}

// refuseRemoving keeps a job from starting a devcontainer on what is left of a
// folder. Any other folder of this name was not touched, so the state ends.
func (s *Steps) refuseRemoving(ctx context.Context, folder string, p devcontainer.Progress) error {
	workspace := filepath.Base(folder)
	removing, err := s.opts.Data.Removing(ctx, workspace)
	if err != nil || removing == "" {
		return err
	}
	if err := p.Here(); err != nil {
		return err
	}
	if began, err := removalBegan(removing, folder); err != nil {
		return err
	} else if began {
		return &jobs.Failure{Kind: KindDeleteUnfinished, Err: errors.New("a delete began to remove this workspace's folder; delete the workspace again to finish it")}
	}
	return s.opts.Data.SetRemoving(ctx, workspace, "")
}

// stoppedNotice is the console line of a delete that stopped the devcontainer
// and removed nothing.
const stoppedNotice = "nothing was removed, and the devcontainer is stopped; start it to go on working, or delete it again"
