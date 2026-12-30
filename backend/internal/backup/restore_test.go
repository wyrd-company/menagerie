// ---
// relationships:
//   validates: workspace-moves
// ---

package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestRestoreHasWhatTheBackupHas fills a folder from the backup branch, without what Git ignores.
func TestRestoreHasWhatTheBackupHas(t *testing.T) {
	folder := committedWorkspace(t)
	dir := t.TempDir()
	bare(t, dir, "backups.git")
	remote := &Remote{URL: filepath.Join(dir, "backups.git")}
	if _, err := remote.Push(context.Background(), folder, "alpha", nil); err != nil {
		t.Fatal(err)
	}
	restored := t.TempDir()
	commit, err := remote.Restore(context.Background(), restored, "alpha", nil)
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(restored, "sub/kept.txt")); err != nil || string(raw) != "kept\n" {
		t.Errorf("the restored file has %q, %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(restored, "settings.local")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an ignored file came back: %v", err)
	}
	if dirty, err := Pending(restored, "alpha"); err != nil || dirty || commit.IsZero() {
		t.Errorf("what was restored differs from its commit %s: %t, %v", commit, dirty, err)
	}
	if _, err := remote.Restore(context.Background(), t.TempDir(), "beta", nil); !errors.Is(err, ErrBranchNotFound) {
		t.Errorf("a branch that is not there: %v", err)
	}
}
