// ---
// relationships:
//   implements: controller-and-agents
//   references: [workspace-root, menagerie-data-loss]
// ---

package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"syscall"
)

// That a folder is not in the workspace root says that its workspace is gone, unless the
// root itself is not there: a mount that is missing leaves an empty folder in its place.
// So whoever concludes something from an absence takes it from one look, which says of
// which folder it is, and only when that is the root of the host.

// Sight is what one look at the workspace root found, all of one folder.
type Sight struct {
	// Identity is the folder's device and inode. A device can have another number after a
	// reboot.
	Identity string
	// Names are its workspaces, sorted.
	Names []string
}

// See lists the workspace root.
func (r *Root) See() (Sight, error) {
	folder, err := os.Open(r.path)
	if err != nil {
		return Sight{}, fmt.Errorf("read workspace root: %w", err)
	}
	defer folder.Close()
	info, err := folder.Stat()
	if err != nil {
		return Sight{}, fmt.Errorf("read workspace root: %w", err)
	}
	entries, err := folder.ReadDir(-1)
	if err != nil {
		return Sight{}, fmt.Errorf("read workspace root: %w", err)
	}
	return Sight{Identity: identity(info), Names: names(entries)}, nil
}

// SeeFolder says whether a workspace's folder is there, and the identity of the folder in
// which it was looked for.
func (r *Root) SeeFolder(name string) (there bool, in string, err error) {
	if err := ValidName(name); err != nil {
		return false, "", err
	}
	folder, err := os.OpenRoot(r.path)
	if err != nil {
		return false, "", fmt.Errorf("read workspace root: %w", err)
	}
	defer folder.Close()
	info, err := folder.Stat(".")
	if err != nil {
		return false, "", fmt.Errorf("read workspace root: %w", err)
	}
	found, err := folder.Lstat(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, "", fmt.Errorf("workspace %s: %w", name, err)
	}
	return err == nil && found.IsDir(), identity(info), nil
}

func identity(info fs.FileInfo) string {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
	}
	return ""
}

// Known is the workspace root of a host as it was last seen.
type Known struct {
	// Identity is the folder's, "" for one that nobody has seen yet.
	Identity string
	// Folders are the workspaces whose folders were there.
	Folders []string
}

// Is says whether what is seen is that root: the same folder, or another one that has at
// least one of its workspaces. Of a root that had none, any folder can be the next.
func (k Known) Is(s Sight) bool {
	return len(k.Folders) == 0 || k.Identity != "" && k.Identity == s.Identity ||
		slices.ContainsFunc(k.Folders, func(name string) bool { return slices.Contains(s.Names, name) })
}

// Unusable says why a workspace root cannot be used now: it cannot be listed, or it is not
// the host's. Nothing is concluded from what it lacks, and nothing is written there.
type Unusable struct{ Message string }

func (e *Unusable) Error() string { return e.Message }

// KindUnusable is the kind of the refusal of a request that needs the workspace root while
// it cannot be used.
const KindUnusable = "workspace-root-unreadable"

// NotTheHosts is the Unusable of a root at path that is not the known one.
func (k Known) NotTheHosts(path string) *Unusable {
	what := fmt.Sprintf("has none of the %d workspaces that were in it", len(k.Folders))
	if len(k.Folders) == 1 {
		what = "does not have the workspace that was in it"
	}
	return &Unusable{fmt.Sprintf("the workspace root %s is another folder than before and %s, so Menagerie concludes nothing from it and runs nothing there; mount the right folder again, or, when it was replaced on purpose, make an empty folder named %s in it", path, what, slices.Min(k.Folders))}
}
