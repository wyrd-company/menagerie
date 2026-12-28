// ---
// relationships:
//   implements: menagerie
//   references: [workspace, workspace-root]
// ---

package backup

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/helper/chroot"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"golang.org/x/sys/unix"
)

// openedFolder is a workspace folder for go-git, held open. go-git keeps a path and opens it
// again and again, also after it has waited for a remote, and by then the path can lead to
// another folder, as when a mount goes away. This one does all in the folder that was opened.
type openedFolder struct {
	root *os.Root
	// base is the path that go-git knows the folder by.
	base string
}

// openFolder is the worktree of a workspace folder, as go-git's own would be but for where it
// works. The folder stays open until close.
func openFolder(folder string) (*openedFolder, billy.Filesystem, error) {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace folder: %w", err)
	}
	base, err := filepath.EvalSymlinks(folder)
	if err != nil {
		base = folder
	}
	o := &openedFolder{root: root, base: base}
	return o, chroot.New(o, base), nil
}

// close ends the use of the folder and of all that was opened with it.
func (o *openedFolder) close() { _ = o.root.Close() }

// repository opens the repository of the folder.
func (o *openedFolder) repository(worktree billy.Filesystem) (*git.Repository, error) {
	info, err := worktree.Stat(git.GitDirName)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, git.ErrRepositoryNotExists
	case err != nil:
		return nil, err
	case !info.IsDir():
		// A file that names the repository's folder, which can be anywhere.
		return git.PlainOpen(o.base)
	}
	dot, err := worktree.Chroot(git.GitDirName)
	if err != nil {
		return nil, err
	}
	return git.Open(filesystem.NewStorage(dot, cache.NewObjectLRUDefault()), worktree)
}

// same fails when the path of the folder leads to another one by now.
func (o *openedFolder) same() error {
	at, err := os.Stat(o.base)
	if err != nil {
		return err
	}
	is, err := o.root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(at, is) {
		return errors.New("the workspace folder was replaced by another one meanwhile")
	}
	return nil
}

// in is a path below base as one in the folder.
func (o *openedFolder) in(path string) (string, error) {
	rel, err := filepath.Rel(o.base, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", billy.ErrCrossedBoundary
	}
	return rel, nil
}

const (
	newFolder = 0o755
	newFile   = 0o666
)

// above makes the folders above a path, as go-git expects of each call that makes something.
func (o *openedFolder) above(rel string) error {
	dir := filepath.Dir(rel)
	if dir == "." {
		return nil
	}
	return o.root.MkdirAll(dir, newFolder)
}

func (o *openedFolder) Create(path string) (billy.File, error) {
	return o.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, newFile)
}

func (o *openedFolder) Open(path string) (billy.File, error) {
	return o.OpenFile(path, os.O_RDONLY, 0)
}

func (o *openedFolder) OpenFile(path string, flag int, perm os.FileMode) (billy.File, error) {
	rel, err := o.in(path)
	if err != nil {
		return nil, err
	}
	if flag&os.O_CREATE != 0 {
		if err := o.above(rel); err != nil {
			return nil, err
		}
	}
	file, err := o.root.OpenFile(rel, flag, perm)
	if err != nil {
		return nil, err
	}
	return &openedFile{File: file, path: path}, nil
}

func (o *openedFolder) Stat(path string) (os.FileInfo, error) {
	rel, err := o.in(path)
	if err != nil {
		return nil, err
	}
	return o.root.Stat(rel)
}

func (o *openedFolder) Lstat(path string) (os.FileInfo, error) {
	rel, err := o.in(path)
	if err != nil {
		return nil, err
	}
	return o.root.Lstat(rel)
}

func (o *openedFolder) Rename(from, to string) error {
	source, err := o.in(from)
	if err != nil {
		return err
	}
	target, err := o.in(to)
	if err != nil {
		return err
	}
	if err := o.above(target); err != nil {
		return err
	}
	return o.root.Rename(source, target)
}

func (o *openedFolder) Remove(path string) error {
	rel, err := o.in(path)
	if err != nil {
		return err
	}
	return o.root.Remove(rel)
}

func (o *openedFolder) RemoveAll(path string) error {
	rel, err := o.in(path)
	if err != nil {
		return err
	}
	return o.root.RemoveAll(rel)
}

func (o *openedFolder) Chmod(path string, mode os.FileMode) error {
	rel, err := o.in(path)
	if err != nil {
		return err
	}
	return o.root.Chmod(rel, mode)
}

func (o *openedFolder) Join(elem ...string) string { return filepath.Join(elem...) }

func (o *openedFolder) MkdirAll(path string, _ os.FileMode) error {
	rel, err := o.in(path)
	if err != nil {
		return err
	}
	return o.root.MkdirAll(rel, newFolder)
}

func (o *openedFolder) ReadDir(path string) ([]os.FileInfo, error) {
	rel, err := o.in(path)
	if err != nil {
		return nil, err
	}
	dir, err := o.root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	infos := make([]os.FileInfo, 0, len(entries))
	for _, entry := range entries {
		// Not entry.Info, which looks at the path that the folder had when it was opened.
		info, err := o.root.Lstat(filepath.Join(rel, entry.Name()))
		if err != nil {
			return nil, err
		}
		infos = append(infos, info)
	}
	return infos, nil
}

func (o *openedFolder) TempFile(dir, prefix string) (billy.File, error) {
	for {
		path := filepath.Join(dir, prefix+strconv.FormatUint(uint64(rand.Uint32()), 10))
		file, err := o.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if !errors.Is(err, os.ErrExist) {
			return file, err
		}
	}
}

func (o *openedFolder) Symlink(target, link string) error {
	rel, err := o.in(link)
	if err != nil {
		return err
	}
	if err := o.above(rel); err != nil {
		return err
	}
	return o.root.Symlink(target, rel)
}

func (o *openedFolder) Readlink(link string) (string, error) {
	rel, err := o.in(link)
	if err != nil {
		return "", err
	}
	return o.root.Readlink(rel)
}

func (o *openedFolder) Capabilities() billy.Capability { return billy.DefaultCapabilities }

// openedFile is a file with the locks that go-git asks for.
type openedFile struct {
	*os.File
	path string
	mu   sync.Mutex
}

// Name is the path that go-git knows the file by.
func (f *openedFile) Name() string { return f.path }

func (f *openedFile) Lock() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return unix.Flock(int(f.Fd()), unix.LOCK_EX)
}

func (f *openedFile) Unlock() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return unix.Flock(int(f.Fd()), unix.LOCK_UN)
}
