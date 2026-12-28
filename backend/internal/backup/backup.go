// ---
// relationships:
//   implements: menagerie
//   references: [workspace, backup-force-push-overwrites-branch]
// ---

// Package backup keeps each workspace's Git repository and backs it up to
// the workspace repository with go-git. The local workspace is the source of
// truth: the backup branch, named exactly after the workspace, is
// force-pushed and never pulled. Its first commit has no parent and later
// backups extend its history. Apply branch alone fetches: one named branch,
// into a private ref, which Apply brings into the workspace.
package backup

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// Refs that keep Git history a template established before the workspace
// branch's independent root was created.
const (
	// PreservedBranch keeps commits a template made on the workspace branch.
	PreservedBranch plumbing.ReferenceName = "refs/menagerie/template-history"
	// PreservedHead keeps the commit a template left HEAD detached at.
	PreservedHead plumbing.ReferenceName = "refs/menagerie/template-head"
)

// signature names Menagerie as author and committer of backup commits.
func signature() *object.Signature {
	return &object.Signature{Name: "Menagerie", Email: "menagerie@menagerie.invalid", When: time.Now()}
}

// ErrInvalidBranch means a workspace name is not a legal Git branch name.
var ErrInvalidBranch = errors.New("workspace name is not a legal Git branch name")

// Branch returns the workspace branch, refs/heads/<workspace>.
func Branch(workspace string) (plumbing.ReferenceName, error) {
	name := plumbing.NewBranchReferenceName(workspace)
	if workspace == "" || strings.ContainsAny(workspace, "/\\") || name.Validate() != nil {
		return "", fmt.Errorf("%w: %q", ErrInvalidBranch, workspace)
	}
	return name, nil
}

// Init initializes an unborn Git repository in folder whose HEAD names the
// workspace branch. folder must exist and be empty, so a template's
// generation records its applied record into this repository.
func Init(folder, workspace string) error {
	branch, err := Branch(workspace)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return fmt.Errorf("initialize repository: %w", err)
	}
	if len(entries) != 0 {
		return fmt.Errorf("initialize repository: folder %s is not empty", folder)
	}
	opened, worktree, err := openFolder(folder)
	if err != nil {
		return fmt.Errorf("initialize repository: %w", err)
	}
	defer opened.close()
	dot, err := worktree.Chroot(git.GitDirName)
	if err != nil {
		return fmt.Errorf("initialize repository: %w", err)
	}
	repo, err := git.InitWithOptions(filesystem.NewStorage(dot, cache.NewObjectLRUDefault()), worktree, git.InitOptions{DefaultBranch: branch})
	if err != nil {
		return fmt.Errorf("initialize repository: %w", err)
	}
	cfg, err := repo.Config()
	if err == nil {
		err = repo.Storer.SetConfig(cfg)
	}
	if err != nil {
		return fmt.Errorf("initialize repository: %w", err)
	}
	return nil
}

// createMarker is a file in the repository's Git folder that exists from a
// create's first step until its first backup lands. It keeps what a failed
// create still owes across jobs and restarts: its root commit, and the copy
// of a deleted workspace's branch. It is empty until the root commit exists,
// and then holds the commit's hash. Git ignores it and no backup carries it.
const createMarker = "menagerie-create"

func markerPath(folder string) string { return filepath.Join(folder, git.GitDirName, createMarker) }

// MarkCreate records that a create is unfinished. A marker that exists keeps
// its commit.
func MarkCreate(folder string) error {
	file, err := os.OpenFile(markerPath(folder), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("record the unfinished create: %w", err)
	}
	return file.Close()
}

// CreateCommit returns the commit a retry of an unfinished create backs up:
// the workspace branch's, which a job can have moved past the root commit. It
// is the zero hash when the create has made no root commit, or its branch has
// no commit, so that the retry commits again.
func CreateCommit(folder, workspace string) (plumbing.Hash, error) {
	data, err := os.ReadFile(markerPath(folder))
	if errors.Is(err, os.ErrNotExist) {
		return plumbing.ZeroHash, nil
	}
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("read the unfinished create: %w", err)
	}
	if plumbing.NewHash(strings.TrimSpace(string(data))).IsZero() {
		return plumbing.ZeroHash, nil
	}
	repo, branch, done, err := open(folder, workspace)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	defer done()
	head, err := repo.Reference(branch, false)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return plumbing.ZeroHash, nil
	}
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return head.Hash(), nil
}

// RecordCreateCommit keeps the create's root commit, so that a retry backs it
// up and does not commit again.
func RecordCreateCommit(folder string, commit plumbing.Hash) error {
	if err := os.WriteFile(markerPath(folder), []byte(commit.String()+"\n"), 0o644); err != nil {
		return fmt.Errorf("record the create's commit: %w", err)
	}
	return nil
}

// createUnfinished reports whether folder's create has not had its first
// backup. A marker that cannot be read says nothing: taken for none, the next push would
// replace a deleted workspace's branch without keeping it.
func createUnfinished(folder string) (bool, error) {
	_, err := os.Lstat(markerPath(folder))
	switch {
	case err == nil:
		return true, nil
	// A .git that is a file, and names a folder elsewhere, has no marker.
	case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return false, nil
	}
	return false, fmt.Errorf("read the unfinished create: %w", err)
}

// Commit is the result of a backup commit.
type Commit struct {
	// Hash is the workspace branch's commit after the call.
	Hash plumbing.Hash
	// Changed is false when there was nothing to commit.
	Changed bool
	// Staged lists the paths staged for the commit, sorted.
	Staged []string
	// Preserved lists refs created to keep a template's own Git history.
	Preserved []plumbing.ReferenceName
}

// Output names the files a template generation or upgrade apply wrote.
type Output struct {
	// Reported are the paths the template service reported, relative to the
	// workspace folder.
	Reported []string
	// Record is the applied record's path, relative to the workspace folder.
	Record string
}

// CommitRoot commits a new workspace's generated files as the independent
// root of its workspace branch: a commit with no parent. When the
// template's hooks already made Git history, that history is kept under
// PreservedBranch or PreservedHead, never deleted.
func CommitRoot(folder, workspace string, out Output, message string, log io.Writer) (Commit, error) {
	repo, branch, done, err := open(folder, workspace)
	if err != nil {
		return Commit{}, err
	}
	defer done()
	preserved, err := independentRoot(repo, branch)
	if err != nil {
		return Commit{}, err
	}
	for _, ref := range preserved {
		fmt.Fprintf(log, "kept the template's Git history at %s\n", ref)
	}
	c, err := commitOutput(repo, folder, out, message, log)
	if err != nil {
		return Commit{}, err
	}
	c.Preserved = preserved
	if !c.Changed {
		return Commit{}, errors.New("commit generated files: nothing to commit")
	}
	commit, err := repo.CommitObject(c.Hash)
	if err != nil {
		return Commit{}, err
	}
	if commit.NumParents() != 0 {
		return Commit{}, fmt.Errorf("commit generated files: %s has a parent", c.Hash)
	}
	return c, nil
}

// CommitUpgrade commits an upgrade's written files on the workspace
// branch, extending its history.
func CommitUpgrade(folder, workspace string, out Output, message string, log io.Writer) (Commit, error) {
	repo, branch, done, err := open(folder, workspace)
	if err != nil {
		return Commit{}, err
	}
	defer done()
	if err := onBranch(repo, branch); err != nil {
		return Commit{}, err
	}
	return commitOutput(repo, folder, out, message, log)
}

// CommitTracked commits changes to tracked files, including deletions, on
// the workspace branch. Untracked files are left alone.
func CommitTracked(folder, workspace, message string) (Commit, error) {
	repo, branch, done, err := open(folder, workspace)
	if err != nil {
		return Commit{}, err
	}
	defer done()
	if err := onBranch(repo, branch); err != nil {
		return Commit{}, err
	}
	w, err := repo.Worktree()
	if err != nil {
		return Commit{}, err
	}
	return commit(repo, w, folder, message, true, nil)
}

// CommitAll commits every change of the workspace on its branch, as
// git add --all followed by a commit would: untracked, modified and
// deleted files, and whatever is already staged. Untracked paths the
// workspace's ignore rules exclude stay untracked, and anything inside a
// nested Git repository, or whose path is not valid in a Git tree, stays
// unstaged. Nothing to commit is Changed false.
func CommitAll(folder, workspace, message string, log io.Writer) (Commit, error) {
	c, err := changes(folder, workspace, log)
	if err != nil {
		return Commit{}, err
	}
	defer c.done()
	for _, p := range c.paths {
		fmt.Fprintf(log, "staged: %s\n", p)
	}
	return commit(c.repo, c.w, folder, message, false, c.paths)
}

// Pending reports whether CommitAll would commit anything: whether the
// index, with every change CommitAll stages applied in memory, differs
// from the branch's commit. It writes nothing.
func Pending(folder, workspace string) (bool, error) {
	c, err := changes(folder, workspace, io.Discard)
	if err != nil {
		return false, err
	}
	defer c.done()
	idx, err := c.repo.Storer.Index()
	if err != nil {
		return false, err
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return false, fmt.Errorf("open workspace folder: %w", err)
	}
	defer root.Close()
	if err := stage(root, idx, c.paths, nil); err != nil {
		return false, err
	}
	head, err := c.repo.Reference(c.branch, false)
	if err != nil {
		return false, err
	}
	same, err := matchesHead(c.repo, head.Hash(), idx)
	return !same, err
}

// workspaceChanges are the changes CommitAll stages.
type workspaceChanges struct {
	repo   *git.Repository
	w      *git.Worktree
	branch plumbing.ReferenceName
	// done ends the use of the repository.
	done func()
	// paths are the untracked, modified and deleted paths outside a nested
	// repository, sorted. The status leaves out untracked paths the
	// workspace's ignore rules exclude.
	paths []string
}

// changes reads them. Whoever gets them calls done.
func changes(folder, workspace string, log io.Writer) (_ workspaceChanges, err error) {
	var none workspaceChanges
	repo, branch, done, err := open(folder, workspace)
	if err != nil {
		return none, err
	}
	defer func() {
		if err != nil {
			done()
		}
	}()
	if err := onBranch(repo, branch); err != nil {
		return none, err
	}
	w, err := repo.Worktree()
	if err != nil {
		return none, err
	}
	if err := ignoreRules(repo, w, folder, log); err != nil {
		return none, err
	}
	status, err := w.Status()
	if err != nil {
		return none, fmt.Errorf("read workspace status: %w", err)
	}
	nested := nestedRepositories{folder: folder, known: map[string]bool{}}
	c := workspaceChanges{repo: repo, w: w, branch: branch, done: done}
	var invalid []string
	for p, s := range status {
		changed := s.Worktree == git.Untracked || s.Worktree == git.Modified || s.Worktree == git.Deleted
		switch {
		case !changed || nested.contains(p):
		// go-git could not read the repository back with such a path.
		case !validTreePath(p):
			invalid = append(invalid, p)
		default:
			c.paths = append(c.paths, p)
		}
	}
	sort.Strings(c.paths)
	sort.Strings(invalid)
	for _, p := range invalid {
		fmt.Fprintf(log, "not staged, not a valid path in a Git tree: %q\n", p)
	}
	return c, nil
}

// open opens the repository of a workspace. It works in the folder that is there now, which
// stays open until done is called: so long nobody can unmount the disk that it is on.
func open(folder, workspace string) (repo *git.Repository, branch plumbing.ReferenceName, done func(), err error) {
	if branch, err = Branch(workspace); err != nil {
		return nil, "", nil, err
	}
	opened, worktree, err := openFolder(folder)
	if err != nil {
		return nil, "", nil, err
	}
	if repo, err = opened.repository(worktree); err != nil {
		opened.close()
		return nil, "", nil, fmt.Errorf("open workspace repository %s: %w", folder, err)
	}
	return repo, branch, opened.close, nil
}

// onBranch checks that HEAD names the workspace branch and that the branch
// has a commit.
func onBranch(repo *git.Repository, branch plumbing.ReferenceName) error {
	head, err := repo.Storer.Reference(plumbing.HEAD)
	if err != nil {
		return fmt.Errorf("read HEAD: %w", err)
	}
	if head.Type() != plumbing.SymbolicReference || head.Target() != branch {
		return fmt.Errorf("HEAD is not on the workspace branch %s", branch.Short())
	}
	if _, err := repo.Reference(branch, false); err != nil {
		return fmt.Errorf("workspace branch %s has no commit: %w", branch.Short(), err)
	}
	return nil
}

// independentRoot makes HEAD name the workspace branch with no commit, so
// the next commit has no parent. Commits a template made on that branch or
// left HEAD detached at are kept under preservation refs; other branches
// stay as they are.
func independentRoot(repo *git.Repository, branch plumbing.ReferenceName) ([]plumbing.ReferenceName, error) {
	head, err := repo.Storer.Reference(plumbing.HEAD)
	if err != nil {
		return nil, fmt.Errorf("read HEAD: %w", err)
	}
	// Every ref to keep is named and checked before any ref changes, so a
	// collision leaves the repository as it was.
	keep := map[plumbing.ReferenceName]plumbing.Hash{}
	if head.Type() == plumbing.HashReference {
		keep[PreservedHead] = head.Hash()
	}
	existing, err := repo.Reference(branch, false)
	onBranch := err == nil
	if onBranch {
		keep[PreservedBranch] = existing.Hash()
	}
	var preserved []plumbing.ReferenceName
	for _, name := range []plumbing.ReferenceName{PreservedHead, PreservedBranch} {
		if _, ok := keep[name]; !ok {
			continue
		}
		if _, err := repo.Reference(name, false); err == nil {
			return nil, fmt.Errorf("cannot keep the template's Git history: %s already exists", name)
		}
		preserved = append(preserved, name)
	}
	for _, name := range preserved {
		if err := repo.Storer.SetReference(plumbing.NewHashReference(name, keep[name])); err != nil {
			return nil, err
		}
	}
	if onBranch {
		if err := repo.Storer.RemoveReference(branch); err != nil {
			return nil, err
		}
	}
	if head.Type() != plumbing.SymbolicReference || head.Target() != branch {
		if err := repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, branch)); err != nil {
			return nil, err
		}
	}
	return preserved, nil
}

// commitOutput stages a generation's or apply's output and commits it.
//
// It stages the paths the template service reported, the applied record,
// and every path that the workspace status, read once after the template
// service answered, shows as untracked, modified or deleted: files the
// template's hooks wrote are among them. Unmerged paths are staged from
// the working tree, including any conflict markers. Paths the workspace's
// ignore rules exclude, and anything inside a nested Git repository, stay
// unstaged; the applied record is staged even when the ignore rules exclude it.
//
// The status does not tell who wrote a path. What bounds it is the template
// service's refusal: it generates only into a folder that holds nothing but
// the new repository, and it applies an upgrade only into a workspace with
// no change and no untracked file outside the ignore rules, so an operator
// file that exists when generation or the apply starts fails the job
// instead. A file written after the template service's check and before
// this status read is staged with the output.
func commitOutput(repo *git.Repository, folder string, out Output, message string, log io.Writer) (Commit, error) {
	w, err := repo.Worktree()
	if err != nil {
		return Commit{}, err
	}
	if err := ignoreRules(repo, w, folder, log); err != nil {
		return Commit{}, err
	}
	status, err := w.Status()
	if err != nil {
		return Commit{}, fmt.Errorf("read workspace status: %w", err)
	}
	ignored := gitignore.NewMatcher(w.Excludes)
	nested := nestedRepositories{folder: folder, known: map[string]bool{}}

	record, err := relative(out.Record)
	if err != nil {
		return Commit{}, fmt.Errorf("applied record: %w", err)
	}
	stage := map[string]bool{record: true}
	for _, p := range out.Reported {
		rel, err := relative(p)
		if err != nil {
			return Commit{}, fmt.Errorf("reported path: %w", err)
		}
		switch {
		case nested.contains(rel):
			fmt.Fprintf(log, "not staged, inside a nested repository: %s\n", rel)
		case ignored.Match(strings.Split(rel, "/"), false):
			fmt.Fprintf(log, "not staged, ignored: %s\n", rel)
		default:
			stage[rel] = true
		}
	}
	for p, s := range status {
		changed := s.Worktree == git.Untracked || s.Worktree == git.Modified || s.Worktree == git.Deleted
		if !changed || stage[p] || nested.contains(p) {
			continue
		}
		stage[p] = true
		fmt.Fprintf(log, "staged hook output: %s\n", p)
	}
	idx, err := repo.Storer.Index()
	if err != nil {
		return Commit{}, fmt.Errorf("read index: %w", err)
	}
	for _, e := range idx.Entries {
		if e.Stage != 0 {
			if nested.contains(e.Name) {
				return Commit{}, fmt.Errorf("stage %s: unmerged path inside a nested repository", e.Name)
			}
			stage[e.Name] = true
		}
	}
	staged := make([]string, 0, len(stage))
	for p := range stage {
		staged = append(staged, p)
	}
	sort.Strings(staged)
	return commit(repo, w, folder, message, false, staged)
}

// commit stages paths (or, with all, every tracked change) and commits.
// Paths are staged as stage does, so an entry a staged path conflicts
// with leaves the index. Nothing to commit is reported as Changed false,
// not an error.
func commit(repo *git.Repository, w *git.Worktree, folder, message string, all bool, paths []string) (Commit, error) {
	if len(paths) > 0 {
		idx, err := repo.Storer.Index()
		if err != nil {
			return Commit{}, err
		}
		root, err := os.OpenRoot(folder)
		if err != nil {
			return Commit{}, fmt.Errorf("open workspace folder: %w", err)
		}
		err = stage(root, idx, paths, repo.Storer)
		root.Close()
		if err != nil {
			return Commit{}, err
		}
		if err := repo.Storer.SetIndex(idx); err != nil {
			return Commit{}, fmt.Errorf("write index: %w", err)
		}
	}
	sig := signature()
	hash, err := w.Commit(message, &git.CommitOptions{All: all, Author: sig, Committer: sig})
	if errors.Is(err, git.ErrEmptyCommit) {
		head, herr := repo.Head()
		if herr != nil {
			return Commit{Staged: paths}, nil
		}
		return Commit{Hash: head.Hash(), Staged: paths}, nil
	}
	if err != nil {
		return Commit{}, fmt.Errorf("commit: %w", err)
	}
	return Commit{Hash: hash, Changed: true, Staged: paths}, nil
}

// relative cleans a workspace-relative slash path and refuses one that
// leaves the workspace.
func relative(p string) (string, error) {
	clean := path.Clean(filepath.ToSlash(p))
	if p == "" || clean == "." || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%q is not a path inside the workspace", p)
	}
	if clean == ".git" || strings.HasPrefix(clean, ".git/") {
		return "", fmt.Errorf("%q is inside the repository's Git folder", p)
	}
	return clean, nil
}

// nestedRepositories reports whether a path lies inside a Git repository
// nested in the workspace: a folder below the workspace root that holds a
// .git entry.
type nestedRepositories struct {
	folder string
	known  map[string]bool
}

func (n nestedRepositories) contains(rel string) bool {
	dir := path.Dir(rel)
	for dir != "." && dir != "/" {
		nested, ok := n.known[dir]
		if !ok {
			_, err := os.Lstat(filepath.Join(n.folder, filepath.FromSlash(dir), ".git"))
			nested = err == nil
			n.known[dir] = nested
		}
		if nested {
			return true
		}
		dir = path.Dir(dir)
	}
	return false
}

// RecordName is the applied record's name in a workspace folder.
const RecordName = ".toha.json"

// CreatePending reports whether folder holds a generated workspace whose
// create a start can finish: an applied record, and a create that is marked
// unfinished or a workspace branch with no commit. With no mark, HEAD must name
// that branch or be detached, as a template's hook can leave it. A repository
// on another branch is someone else's, and stays as it is.
func CreatePending(folder, workspace string) (bool, error) {
	if _, err := os.Lstat(filepath.Join(folder, RecordName)); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if unfinished, err := createUnfinished(folder); err != nil || unfinished {
		return unfinished, err
	}
	repo, branch, done, err := open(folder, workspace)
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer done()
	head, err := repo.Storer.Reference(plumbing.HEAD)
	if err != nil {
		return false, fmt.Errorf("read HEAD: %w", err)
	}
	if head.Type() == plumbing.SymbolicReference && head.Target() != branch {
		return false, nil
	}
	if _, err := repo.Reference(branch, false); err == nil {
		return false, nil
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return false, err
	}
	return true, nil
}
