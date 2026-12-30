// ---
// relationships:
//   implements: [workspace-api, controller-and-agents]
//   references: workspace-moves
// ---

package provisioning

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// Copy identifies the folder that a remove-copy is to remove, as it is when the command is taken.
// Its error matches agentstore.ErrNoCopy for a folder that is none, which nobody may remove so.
func (s *Steps) Copy(ctx context.Context, folder string) (is string, err error) {
	if err := s.opts.Data.IsCopy(ctx, filepath.Base(folder), s.assignment.WorkspaceID); err != nil {
		return "", err
	}
	return folderID(folder)
}

// RemoveCopy removes a folder whose name the workspace of another host has, which is the one that
// the assignment is of. is says which folder that was when the command was taken: another one
// that somebody has made under the name since stays. It commits nothing and backs nothing up,
// because the branch of the name is the other workspace's, and it leaves the key, which has the
// name too, and the named volumes. The console says what it left.
//
// That the folder goes is decided in one transaction with the look at whose the name is, before
// anything is removed. Each step treats what is already gone as done, so a removal that stopped is
// repeated by the same command. When another folder has come in the place of that one since, the
// command fails once and says so, and removes it when it is given again.
func (s *Steps) RemoveCopy(ctx context.Context, folder, is string, p devcontainer.Progress) error {
	if err := p.Phase("unbind"); err != nil {
		return fmt.Errorf("%w; nothing was removed", err)
	}
	name := filepath.Base(folder)
	if now, err := folderID(folder); err != nil {
		return fmt.Errorf("%w; nothing was removed", err)
	} else if now == "" || now != is {
		return fmt.Errorf("the folder %s is another one than when this was asked for; nothing was removed", name)
	}
	held, err := s.opts.Data.Held(ctx, name)
	if err != nil {
		return err
	}
	for _, bound := range held.Names {
		if err := s.reachesBinding(bound); err != nil {
			var failure *jobs.Failure
			if errors.As(err, &failure) {
				failure.Err = fmt.Errorf("%w; nothing was removed", failure.Err)
			}
			return err
		}
	}
	volumes, err := s.opts.Runtime.NamedVolumes(ctx, folder, p)
	if err != nil {
		return fmt.Errorf("listing the volumes of the containers failed: %w; nothing was removed", err)
	}
	made, err := s.opts.Data.Copy(ctx, name)
	if err != nil {
		return err
	}
	if err := p.Here(); err != nil {
		return err
	}
	if err := s.opts.Data.RemovesCopy(ctx, name, s.assignment.WorkspaceID, is); err != nil {
		return fmt.Errorf("nothing was removed: %w", err)
	}
	if made != nil {
		fmt.Fprintf(p.Log(""), "removing the copy of workspace %s that a move left; it is not backed up\n", name)
	} else {
		fmt.Fprintf(p.Log(""), "removing the folder %s, whose name a workspace on another host has; it is not backed up\n", name)
	}
	for _, bound := range held.Names {
		if err := p.Here(); err != nil {
			return err
		}
		if err := s.removeBinding(ctx, name, bound, p); err != nil {
			return err
		}
		fmt.Fprintf(p.Log(""), "binding of %s is gone\n", bound.Name)
	}
	if err := s.opts.Runtime.RemoveContainers(ctx, folder, p); err != nil {
		return err
	}
	if err := p.Here(); err != nil {
		return err
	}
	if made != nil {
		for _, volume := range made.Volumes {
			why, err := s.opts.Runtime.RemoveVolume(ctx, volume, made.Made[volume])
			if err != nil {
				return err
			}
			if why != "" {
				fmt.Fprintf(p.Log(""), "left the volume %s, %s\n", volume, why)
			} else {
				fmt.Fprintf(p.Log(""), "removed the volume %s\n", volume)
			}
			volumes = slices.DeleteFunc(volumes, func(v string) bool { return v == volume })
		}
	}
	if len(volumes) > 0 {
		fmt.Fprintf(p.Log(""), "left the named volumes %s\n", strings.Join(volumes, ", "))
	}
	for _, key := range held.Keys {
		if err := s.opts.Data.ForgetKey(ctx, name, key); err != nil {
			return err
		}
		fmt.Fprintf(p.Log(""), "left the Xolotl key %s, which the workspace on the other host has\n", key)
	}
	if err := s.opts.Runtime.RemoveFolder(ctx, folder, p, func() error { return s.opts.Data.SetRemoving(ctx, name, "") }); err != nil {
		return err
	}
	if left, err := s.there(ctx, folder); err != nil || left {
		return fmt.Errorf("the folder may still be there; remove it again: %w", cmp.Or(err, os.ErrExist))
	}
	fmt.Fprintf(p.Log(""), "left the backup branch %s, which has the backups of the workspace on the other host\n", name)
	return s.opts.Data.RemoveWorkspace(ctx, name)
}
