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
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"
)

// That a folder is not in the workspace root says that its workspace is gone, unless the
// root itself is not there: a mount that is missing leaves an empty folder in its place.
// So whoever concludes something from an absence takes it from one look, which says of
// which folder it is, and only when that is the root of the host. Whoever writes does so in
// the root that such a look has opened, and not in what is at its path by then.

// Opened is the workspace root as one folder, which stays open. What is looked for or made
// through it is in that folder, whatever is at its path meanwhile.
type Opened struct {
	path     string
	root     *os.Root
	dir      *os.File
	identity string
}

// Open opens the workspace root.
func (r *Root) Open() (*Opened, error) {
	root, err := os.OpenRoot(r.path)
	if err != nil {
		return nil, fmt.Errorf("read workspace root: %w", err)
	}
	dir, err := root.Open(".")
	if err != nil {
		return nil, fmt.Errorf("read workspace root: %w", errors.Join(err, root.Close()))
	}
	info, err := dir.Stat()
	if err != nil {
		return nil, fmt.Errorf("read workspace root: %w", errors.Join(err, dir.Close(), root.Close()))
	}
	return &Opened{path: r.path, root: root, dir: dir, identity: identity(info)}, nil
}

// Close closes it.
func (o *Opened) Close() error { return errors.Join(o.dir.Close(), o.root.Close()) }

// Identity is the folder's device and inode. A device can have another number after a
// reboot.
func (o *Opened) Identity() string { return o.identity }

// Names are its workspaces, sorted.
func (o *Opened) Names() ([]string, error) {
	dir, err := o.root.Open(".")
	if err != nil {
		return nil, fmt.Errorf("read workspace root: %w", err)
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("read workspace root: %w", err)
	}
	return names(entries), nil
}

// Folder is the identity of a workspace's folder, "" when it is not there.
func (o *Opened) Folder(name string) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	info, err := o.root.Lstat(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("workspace %s: %w", name, err)
	}
	if err != nil || !info.IsDir() {
		return "", nil
	}
	return identity(info), nil
}

// holdsRepository says that a workspace's folder has its repository. Docker makes the source
// of a bind mount that is missing, so an empty folder of a workspace's name can be in any
// root, but Docker makes no files.
func (o *Opened) holdsRepository(name string) bool {
	info, err := o.root.Lstat(filepath.Join(name, ".git", "HEAD"))
	return err == nil && info.Mode().IsRegular()
}

// Make makes the folder of a workspace, which is not there, and returns its identity.
func (o *Opened) Make(name string) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	if err := o.root.Mkdir(name, 0o755); err != nil {
		return "", err
	}
	return o.Folder(name)
}

// Unmake removes the folder of a workspace again that Make made and nothing is in.
func (o *Opened) Unmake(name string) error { return o.root.Remove(name) }

// Own is a path of a workspace's folder in this root that only this process can use. It is
// good until Close.
func (o *Opened) Own(name string) string { return filepath.Join(o.own(), name) }

func (o *Opened) own() string {
	return "/proc/self/fd/" + strconv.FormatUint(uint64(o.dir.Fd()), 10)
}

// OwnRoot is what every path that Own gives begins with, and Path what it stands for.
func (o *Opened) OwnRoot() string { return o.own() + string(filepath.Separator) }

// Path is the path of a workspace's folder at the usual path of the root.
func (o *Opened) Path(name string) string { return filepath.Join(o.path, name) }

// AtItsPath fails, with an *Unusable, when the path of the workspace root leads to another
// folder than this one, or to none.
func (o *Opened) AtItsPath() error {
	info, err := os.Stat(o.path)
	if err != nil {
		return &Unusable{fmt.Sprintf("the workspace root %s cannot be read any more: %v", o.path, err)}
	}
	if identity(info) == o.identity {
		return nil
	}
	return &Unusable{fmt.Sprintf("the workspace root %s was replaced by another folder meanwhile", o.path)}
}

// Sight is what one look at the workspace root found, all of one folder.
type Sight struct {
	// Identity is the folder's; see Opened.Identity.
	Identity string
	// Marked says that the file of AcceptName is in it, or may be; see Opened.Marked.
	Marked bool
	// Names are its workspaces, sorted.
	Names []string
}

// See lists the workspace root.
func (r *Root) See() (Sight, error) {
	opened, err := r.Open()
	if err != nil {
		return Sight{}, err
	}
	defer opened.Close()
	names, err := opened.Names()
	return Sight{Identity: opened.identity, Marked: opened.Marked(), Names: names}, err
}

// SeeFolder says whether a workspace's folder is there, and in which root it was looked for,
// without its names.
func (r *Root) SeeFolder(name string) (there bool, in Sight, err error) {
	if err := ValidName(name); err != nil {
		return false, in, err
	}
	opened, err := r.Open()
	if err != nil {
		return false, in, err
	}
	defer opened.Close()
	folder, err := opened.Folder(name)
	return folder != "", Sight{Identity: opened.identity, Marked: opened.Marked()}, err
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
	// Seen is when it was last there, zero when nobody has stored that.
	Seen time.Time
}

// Is says whether an opened root is that one: the same folder, or another one that has at
// least one of its workspaces with its repository. Of a root that had none, any folder can
// be the next.
func (k Known) Is(o *Opened) bool {
	return len(k.Folders) == 0 || k.Identity != "" && k.Identity == o.identity || slices.ContainsFunc(k.Folders, o.holdsRepository)
}

// AcceptName is the file with which an operator says that another folder is the workspace
// root from now on.
const AcceptName = ".menagerie-workspace-root"

// Mark is what a root has with the name AcceptName.
type Mark struct {
	// There says that it has something with that name. Only a regular file says anything.
	There bool
	// File is which file that is, by its inode and the time of its last change, "" for no
	// regular file. One that is made at once in the place of another can have both of that
	// one, where the times are coarse.
	File string
	// at is when it came there.
	at time.Time
}

// Marked says that the file of AcceptName is in it, also when that cannot be read.
func (o *Opened) Marked() bool {
	mark, err := o.Mark()
	return err != nil || mark.File != ""
}

// Mark reads what is there with the name AcceptName. Its error, an *Unusable, says that this
// cannot be read, which is not that nothing is there.
func (o *Opened) Mark() (mark Mark, err error) {
	info, err := o.root.Lstat(AcceptName)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return mark, nil
	case err != nil:
		return mark, &Unusable{fmt.Sprintf("read whether the workspace root %s has the file %s: %v", o.path, AcceptName, err)}
	}
	mark.There = true
	if !info.Mode().IsRegular() {
		return mark, nil
	}
	inode := uint64(0)
	mark.at = info.ModTime()
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		// Its content and its other times can come from elsewhere, as those of a copy.
		inode, mark.at = stat.Ino, time.Unix(stat.Ctim.Unix())
	}
	mark.File = fmt.Sprintf("%d %d", inode, mark.at.UnixNano())
	return mark, nil
}

// coarse is by how much the clock of a file system can be behind.
const coarse = 20 * time.Millisecond

// Accepts says that an operator has said with this file that the root which has it is the host's
// from now on, as far as its time can say so. The clock can have been set back since, or
// that of the file system be another, so whoever looks again and again also counts a file that
// came after one that was refused; see agentstore.
//
// Someone can also have made the file because a disk was missing, in the empty folder that was
// there instead, and have mounted the disk then. The file is below it from then on, where
// nobody removes it, and there again when the disk is missing the next time. So a file says
// nothing that is older than the last look at the host's root.
func (k Known) Accepts(mark Mark) bool {
	return mark.File != "" && !mark.at.Add(coarse).Before(k.Seen)
}

// Accept removes the file of AcceptName, so that it counts once.
func (o *Opened) Accept() error {
	if err := o.root.Remove(AcceptName); err != nil {
		return &Unusable{fmt.Sprintf("the workspace root %s has the file %s, and Menagerie cannot remove it: %v", o.path, AcceptName, err)}
	}
	return nil
}

// Unusable says why a workspace root cannot be used now: it cannot be listed, it is not
// the host's, or it is no longer the one that a job began in. Nothing is concluded from what
// it lacks, and nothing is written there.
type Unusable struct{ Message string }

func (e *Unusable) Error() string { return e.Message }

// KindUnusable is the kind of the refusal of a request, and of the failure of a job, that
// needs the workspace root while it cannot be used.
const KindUnusable = "workspace-root-unreadable"

// NotTheHosts is the Unusable of a root that is not the known one, and has this mark.
func (k Known) NotTheHosts(o *Opened, mark Mark) *Unusable {
	what := fmt.Sprintf("is another folder than before, and none of the %d workspaces that were in it has its repository there", len(k.Folders))
	switch one := len(k.Folders) == 1; {
	case k.Identity == "" && one:
		what = "is not known to be this host's: this host's workspace does not have its repository there"
	case k.Identity == "":
		what = fmt.Sprintf("is not known to be this host's: none of this host's %d workspaces has its repository there", len(k.Folders))
	case one:
		what = "is another folder than before, and the workspace that was in it does not have its repository there"
	}
	again := "make an empty file"
	if mark.File != "" {
		again = fmt.Sprintf("remove the file %s, which is older than the last look at the right folder and says nothing, wait a few seconds, and make a new empty file", AcceptName)
	}
	return &Unusable{fmt.Sprintf("the workspace root %s %s, so Menagerie concludes nothing from it and runs nothing there; mount the right folder again, or, when it was replaced on purpose, %s %s in it, and Menagerie accepts it and forgets the workspaces that are not in it", o.path, what, again, AcceptName)}
}
