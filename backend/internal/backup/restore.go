// ---
// relationships:
//   implements: workspace-moves
//   references: menagerie
// ---

package backup

import (
	"context"
	"fmt"
	"io"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

// Restore fills an empty folder with what the workspace repository has of a workspace, on its
// branch, and returns the branch's commit. A branch that is not there is ErrBranchNotFound.
func (r *Remote) Restore(ctx context.Context, folder, workspace string, progress io.Writer) (plumbing.Hash, error) {
	branch, err := Branch(workspace)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if err := Init(folder, workspace); err != nil {
		return plumbing.ZeroHash, err
	}
	commit, err := r.fetchInto(ctx, folder, workspace, workspace, branch, progress)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	repo, _, done, err := open(folder, workspace)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	defer done()
	files, err := repo.Worktree()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if err := files.Reset(&git.ResetOptions{Commit: commit, Mode: git.HardReset}); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("write the files of %s: %w", branch.Short(), err)
	}
	return commit, nil
}
