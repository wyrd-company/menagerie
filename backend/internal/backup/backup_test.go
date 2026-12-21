package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/wyrd-company/menagerie/backend/internal/backup/backuptest"
)

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newWorkspace returns an initialized workspace folder named name.
func newWorkspace(t *testing.T, name string) string {
	t.Helper()
	folder := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Init(folder, name); err != nil {
		t.Fatal(err)
	}
	return folder
}

// generate writes what a template generation leaves: generated files, the
// applied record, a hook's output, an ignored file and a nested repository.
func generate(t *testing.T, folder string) Output {
	t.Helper()
	write(t, folder, ".gitignore", "/cache/\n*.local\n")
	write(t, folder, "result.txt", "label: first\n")
	write(t, folder, "sub/kept.txt", "kept\n")
	write(t, folder, "settings.local", "generated but ignored\n")
	write(t, folder, ".toha.json", `{"applications":[]}`+"\n")
	write(t, folder, "hook-marker.txt", "ran\n")
	write(t, folder, "cache/blob", "ignored hook output\n")
	write(t, folder, "clone/README", "nested repository file\n")
	if _, err := git.PlainInit(filepath.Join(folder, "clone"), false); err != nil {
		t.Fatal(err)
	}
	return Output{Reported: []string{".gitignore", "result.txt", "sub/kept.txt", "settings.local"}, Record: ".toha.json"}
}

// bare creates an empty bare repository under the fixture.
func bare(t *testing.T, dir, name string) *git.Repository {
	t.Helper()
	repo, err := git.PlainInit(filepath.Join(dir, name), true)
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func tree(t *testing.T, repo *git.Repository, hash plumbing.Hash) []string {
	t.Helper()
	c, err := repo.CommitObject(hash)
	if err != nil {
		t.Fatal(err)
	}
	files, err := c.Files()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	_ = files.ForEach(func(f *object.File) error { names = append(names, f.Name); return nil })
	sort.Strings(names)
	return names
}

// history returns the first-parent chain from the tip of branch in repo.
func history(t *testing.T, repo *git.Repository, branch string) []*object.Commit {
	t.Helper()
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), false)
	if err != nil {
		t.Fatalf("branch %s: %v", branch, err)
	}
	var out []*object.Commit
	for hash := ref.Hash(); ; {
		c, err := repo.CommitObject(hash)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
		if c.NumParents() == 0 {
			return out
		}
		if c.NumParents() > 1 {
			t.Fatalf("commit %s has %d parents", c.Hash, c.NumParents())
		}
		hash = c.ParentHashes[0]
	}
}

func TestBranchAcceptsOnlyLegalSingleComponentNames(t *testing.T) {
	for _, ok := range []string{"alpha", "team-one", "a.b", "x_1", "Upper"} {
		if _, err := Branch(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".hidden", "a..b", "x.lock", "with space", "a/b", "back\\slash", "tilde~", "colon:", "q?", "star*", "br[", "at@{", "-dash"} {
		if _, err := Branch(bad); !errors.Is(err, ErrInvalidBranch) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestInitCreatesAnUnbornWorkspaceBranchInAnEmptyFolder(t *testing.T) {
	folder := newWorkspace(t, "alpha")
	entries, _ := os.ReadDir(folder)
	if len(entries) != 1 || entries[0].Name() != ".git" {
		t.Fatalf("folder holds %v", entries)
	}
	repo, err := git.PlainOpen(folder)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := repo.Storer.Reference(plumbing.HEAD)
	if head.Target() != "refs/heads/alpha" {
		t.Fatalf("HEAD %s", head)
	}
	if _, err := repo.Head(); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("branch is born: %v", err)
	}
	if err := Init(folder, "alpha"); err == nil {
		t.Fatal("Init accepted a folder holding a repository")
	}
	occupied := filepath.Join(t.TempDir(), "occupied")
	write(t, occupied, "file.txt", "x")
	if err := Init(occupied, "occupied"); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("Init accepted a non-empty folder: %v", err)
	}
	other := filepath.Join(t.TempDir(), "x")
	_ = os.Mkdir(other, 0o755)
	if err := Init(other, "bad..name"); !errors.Is(err, ErrInvalidBranch) {
		t.Fatalf("illegal branch accepted: %v", err)
	}
}

func TestBackupsOverSSHKeepAnIndependentRootAndHistory(t *testing.T) {
	f := backuptest.New(t)
	remoteRepo := bare(t, f.Dir, "backups.git")
	remote := &Remote{URL: f.URL("backups.git"), Auth: AgentAuth(f.AgentPath, f.KnownHosts)}
	ctx := context.Background()

	folder := newWorkspace(t, "alpha")
	out := generate(t, folder)
	var log bytes.Buffer
	root, err := CommitRoot(folder, "alpha", out, "Create workspace alpha", &log)
	if err != nil {
		t.Fatal(err)
	}
	wantStaged := []string{".gitignore", ".toha.json", "hook-marker.txt", "result.txt", "sub/kept.txt"}
	if !reflect.DeepEqual(root.Staged, wantStaged) || !root.Changed || len(root.Preserved) != 0 {
		t.Fatalf("root %+v", root)
	}
	for _, line := range []string{"staged hook output: hook-marker.txt", "not staged, ignored: settings.local"} {
		if !strings.Contains(log.String(), line) {
			t.Errorf("log lacks %q:\n%s", line, log.String())
		}
	}
	if strings.Contains(log.String(), "clone/") {
		t.Errorf("log mentions the nested repository:\n%s", log.String())
	}
	var progress bytes.Buffer
	pushed, err := remote.Push(ctx, folder, "alpha", &progress)
	if err != nil || !pushed {
		t.Fatalf("push: %v %v", pushed, err)
	}
	if got := f.Commands(); len(got) != 1 || got[0] != "git-receive-pack '"+filepath.Join(f.Dir, "backups.git")+"'" {
		t.Fatalf("remote commands %q", got)
	}
	commits := history(t, remoteRepo, "alpha")
	if len(commits) != 1 || commits[0].Hash != root.Hash {
		t.Fatalf("remote history %v", commits)
	}
	if got := tree(t, remoteRepo, root.Hash); !reflect.DeepEqual(got, wantStaged) {
		t.Fatalf("remote tree %v", got)
	}
	if commits[0].Author.Name != "Menagerie" {
		t.Fatalf("author %v", commits[0].Author)
	}

	// Pre-upgrade backup: a tracked edit and deletion; an untracked file stays out.
	write(t, folder, "result.txt", "label: operator\n")
	if err := os.Remove(filepath.Join(folder, "sub/kept.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, folder, "notes.txt", "operator notes\n")
	tracked, err := CommitTracked(folder, "alpha", "Back up local changes before upgrade")
	if err != nil || !tracked.Changed {
		t.Fatalf("tracked %+v %v", tracked, err)
	}
	if pushed, err := remote.Push(ctx, folder, "alpha", nil); err != nil || !pushed {
		t.Fatalf("push: %v %v", pushed, err)
	}
	if got := tree(t, remoteRepo, tracked.Hash); !reflect.DeepEqual(got, []string{".gitignore", ".toha.json", "hook-marker.txt", "result.txt"}) {
		t.Fatalf("tracked tree %v", got)
	}

	// Upgrade output: an added file, a deletion and the record. The operator's
	// earlier untracked file is not part of it and is removed first, as
	// Toha's clean-workspace check requires.
	_ = os.Remove(filepath.Join(folder, "notes.txt"))
	write(t, folder, "added.txt", "new in v2\n")
	write(t, folder, ".toha.json", `{"applications":[{"v":2}]}`+"\n")
	if err := os.Remove(filepath.Join(folder, "hook-marker.txt")); err != nil {
		t.Fatal(err)
	}
	upgraded, err := CommitUpgrade(folder, "alpha", Output{Reported: []string{"added.txt", "hook-marker.txt", "never-tracked.txt"}, Record: ".toha.json"}, "Upgrade workspace alpha", &log)
	if err != nil || !upgraded.Changed {
		t.Fatalf("upgrade %+v %v", upgraded, err)
	}
	if pushed, err := remote.Push(ctx, folder, "alpha", nil); err != nil || !pushed {
		t.Fatalf("push: %v %v", pushed, err)
	}
	commits = history(t, remoteRepo, "alpha")
	if len(commits) != 3 || commits[0].Hash != upgraded.Hash || commits[1].Hash != tracked.Hash || commits[2].Hash != root.Hash {
		t.Fatalf("remote history %v", commits)
	}
	if got := tree(t, remoteRepo, upgraded.Hash); !reflect.DeepEqual(got, []string{".gitignore", ".toha.json", "added.txt", "result.txt"}) {
		t.Fatalf("upgraded tree %v", got)
	}

	// Nothing changed: no commit, and the push reports the branch current.
	again, err := CommitTracked(folder, "alpha", "Back up local changes before upgrade")
	if err != nil || again.Changed || again.Hash != upgraded.Hash {
		t.Fatalf("empty commit %+v %v", again, err)
	}
	if pushed, err := remote.Push(ctx, folder, "alpha", nil); err != nil || pushed {
		t.Fatalf("up-to-date push: %v %v", pushed, err)
	}
}

func TestCommitUpgradeBacksUpConflictMarkersFromAnUnmergedIndex(t *testing.T) {
	folder := newWorkspace(t, "alpha")
	const conflict = ".devcontainer/devcontainer.json"
	const markers = "<<<<<<< ours\nlocal\n=======\nupdated\n>>>>>>> theirs\n"
	write(t, folder, conflict, "local\n")
	write(t, folder, ".toha.json", "{}\n")
	out := Output{Record: ".toha.json"}
	if _, err := CommitRoot(folder, "alpha", out, "Create workspace alpha", io.Discard); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir, input string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(input)
		data, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, data)
		}
		return string(data)
	}
	entries := fmt.Sprintf("0 %s\t%s\n", plumbing.ZeroHash, conflict)
	for i, contents := range []string{"base\n", "local\n", "updated\n"} {
		hash := strings.TrimSpace(runGit(folder, contents, "hash-object", "-w", "--stdin"))
		entries += fmt.Sprintf("100644 %s %d\t%s\n", hash, i+1, conflict)
	}
	runGit(folder, entries, "update-index", "--index-info")
	if got := strings.Split(strings.TrimSpace(runGit(folder, "", "ls-files", "--unmerged")), "\n"); len(got) != 3 {
		t.Fatalf("expected three unmerged entries, got %q", got)
	}
	write(t, folder, conflict, markers)
	write(t, folder, ".toha.json", "{\"applications\":[]}\n")

	upgraded, err := CommitUpgrade(folder, "alpha", out, "Upgrade workspace alpha", io.Discard)
	if err != nil || !upgraded.Changed {
		t.Fatalf("upgrade %+v: %v", upgraded, err)
	}
	if got := runGit(folder, "", "ls-files", "--unmerged"); got != "" {
		t.Errorf("unmerged index entries remain:\n%s", got)
	}
	if got := runGit(folder, "", "ls-tree", "-r", "--name-only", upgraded.Hash.String()); got != conflict+"\n.toha.json\n" {
		t.Errorf("unexpected commit paths:\n%s", got)
	}
	if got := runGit(folder, "", "show", upgraded.Hash.String()+":"+conflict); got != markers {
		t.Errorf("committed file lacks conflict markers:\n%s", got)
	}
	runGit(folder, "", "fsck", "--strict")

	dir := t.TempDir()
	remoteRepo := bare(t, dir, "backups.git")
	remote := &Remote{URL: filepath.Join(dir, "backups.git")}
	runGit(remote.URL, "", "config", "receive.fsckObjects", "true")
	if pushed, err := remote.Push(context.Background(), folder, "alpha", io.Discard); err != nil || !pushed {
		t.Fatalf("push: %v %v", pushed, err)
	}
	if got := history(t, remoteRepo, "alpha")[0].Hash; got != upgraded.Hash {
		t.Errorf("remote tip %s, want %s", got, upgraded.Hash)
	}
}

func hookCommit(t *testing.T, folder, file string) plumbing.Hash {
	t.Helper()
	repo, _ := git.PlainOpen(folder)
	w, _ := repo.Worktree()
	write(t, folder, file, "from a hook\n")
	if _, err := w.Add(file); err != nil {
		t.Fatal(err)
	}
	sig := &object.Signature{Name: "hook", Email: "hook@example.invalid", When: time.Now()}
	h, err := w.Commit("hook commit", &git.CommitOptions{Author: sig, Committer: sig})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestATemplatesOwnGitHistoryIsKeptBesideTheIndependentRoot(t *testing.T) {
	t.Run("commit on the workspace branch", func(t *testing.T) {
		folder := newWorkspace(t, "alpha")
		hook := hookCommit(t, folder, "hooked.txt")
		var log bytes.Buffer
		root, err := CommitRoot(folder, "alpha", generate(t, folder), "Create", &log)
		if err != nil {
			t.Fatal(err)
		}
		repo, _ := git.PlainOpen(folder)
		c, _ := repo.CommitObject(root.Hash)
		if c.NumParents() != 0 {
			t.Fatal("root has a parent")
		}
		kept, err := repo.Reference(PreservedBranch, false)
		if err != nil || kept.Hash() != hook || !reflect.DeepEqual(root.Preserved, []plumbing.ReferenceName{PreservedBranch}) {
			t.Fatalf("kept %v %v %v", kept, err, root.Preserved)
		}
		if got := tree(t, repo, root.Hash); !strings.Contains(strings.Join(got, ","), "hooked.txt") {
			t.Fatalf("root tree lost the hook's tracked file: %v", got)
		}
		if !strings.Contains(log.String(), "kept the template's Git history at refs/menagerie/template-history") {
			t.Fatalf("log %s", log.String())
		}
	})
	t.Run("detached HEAD", func(t *testing.T) {
		folder := newWorkspace(t, "alpha")
		hook := hookCommit(t, folder, "hooked.txt")
		repo, _ := git.PlainOpen(folder)
		_ = repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, hook))
		_ = repo.Storer.RemoveReference("refs/heads/alpha")
		root, err := CommitRoot(folder, "alpha", generate(t, folder), "Create", &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if kept, err := repo.Reference(PreservedHead, false); err != nil || kept.Hash() != hook {
			t.Fatalf("kept %v %v", kept, err)
		}
		head, _ := repo.Storer.Reference(plumbing.HEAD)
		if head.Target() != "refs/heads/alpha" {
			t.Fatalf("HEAD %v", head)
		}
		if c, _ := repo.CommitObject(root.Hash); c.NumParents() != 0 {
			t.Fatal("root has a parent")
		}
	})
	t.Run("another branch", func(t *testing.T) {
		folder := newWorkspace(t, "alpha")
		repo, _ := git.PlainOpen(folder)
		_ = repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main"))
		hook := hookCommit(t, folder, "hooked.txt")
		root, err := CommitRoot(folder, "alpha", generate(t, folder), "Create", &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if main, err := repo.Reference("refs/heads/main", false); err != nil || main.Hash() != hook {
			t.Fatalf("main %v %v", main, err)
		}
		if len(root.Preserved) != 0 {
			t.Fatalf("preserved %v", root.Preserved)
		}
		if c, _ := repo.CommitObject(root.Hash); c.NumParents() != 0 {
			t.Fatal("root has a parent")
		}
	})
}

func TestLaterBackupsNeedTheWorkspaceBranch(t *testing.T) {
	folder := newWorkspace(t, "alpha")
	if _, err := CommitTracked(folder, "alpha", "x"); err == nil || !strings.Contains(err.Error(), "has no commit") {
		t.Fatalf("unborn branch: %v", err)
	}
	if _, err := CommitRoot(folder, "alpha", generate(t, folder), "Create", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	repo, _ := git.PlainOpen(folder)
	_ = repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main"))
	if _, err := CommitTracked(folder, "alpha", "x"); err == nil || !strings.Contains(err.Error(), "not on the workspace branch") {
		t.Fatalf("other branch: %v", err)
	}
	if _, err := CommitUpgrade(folder, "alpha", Output{Record: ".toha.json"}, "x", &bytes.Buffer{}); err == nil {
		t.Fatal("upgrade commit off the workspace branch")
	}
	if _, err := CommitTracked(t.TempDir(), "alpha", "x"); err == nil {
		t.Fatal("folder without a repository accepted")
	}
}

func TestOutputPathsMustStayInTheWorkspace(t *testing.T) {
	folder := newWorkspace(t, "alpha")
	write(t, folder, ".toha.json", "{}")
	for _, out := range []Output{
		{Record: "../escape"},
		{Record: ".toha.json", Reported: []string{"/abs"}},
		{Record: ".git/config"},
		{Record: ""},
	} {
		if _, err := CommitRoot(folder, "alpha", out, "x", &bytes.Buffer{}); err == nil {
			t.Errorf("%+v accepted", out)
		}
	}
}

func TestTheAppliedRecordIsCommittedEvenWhenIgnored(t *testing.T) {
	folder := newWorkspace(t, "alpha")
	write(t, folder, ".gitignore", ".toha.json\n")
	write(t, folder, ".toha.json", "{}\n")
	root, err := CommitRoot(folder, "alpha", Output{Reported: []string{".gitignore"}, Record: ".toha.json"}, "Create", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	repo, _ := git.PlainOpen(folder)
	if got := tree(t, repo, root.Hash); !reflect.DeepEqual(got, []string{".gitignore", ".toha.json"}) {
		t.Fatalf("tree %v", got)
	}
}

// TestAnExistingPreservationRefIsNeverOverwritten adopts the independent
// review's probe: when the ref that would keep a template's history already
// exists, the root commit is refused and HEAD, the branch, the index, the
// existing ref and the template's commits are left as they were.
func TestAnExistingPreservationRefIsNeverOverwritten(t *testing.T) {
	for _, detached := range []bool{false, true} {
		t.Run(map[bool]string{false: "branch", true: "detached"}[detached], func(t *testing.T) {
			folder := newWorkspace(t, "alpha")
			first := hookCommit(t, folder, "first.txt")
			second := hookCommit(t, folder, "second.txt")
			repo, _ := git.PlainOpen(folder)
			name := PreservedBranch
			if detached {
				name = PreservedHead
				if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, second)); err != nil {
					t.Fatal(err)
				}
			}
			if err := repo.Storer.SetReference(plumbing.NewHashReference(name, first)); err != nil {
				t.Fatal(err)
			}
			out := generate(t, folder)
			headBefore, _ := repo.Storer.Reference(plumbing.HEAD)
			branchBefore, _ := repo.Reference("refs/heads/alpha", false)
			indexBefore, err := os.ReadFile(filepath.Join(folder, ".git", "index"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := CommitRoot(folder, "alpha", out, "Create", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "already exists") {
				t.Fatalf("collision: %v", err)
			}
			headAfter, _ := repo.Storer.Reference(plumbing.HEAD)
			branchAfter, _ := repo.Reference("refs/heads/alpha", false)
			indexAfter, _ := os.ReadFile(filepath.Join(folder, ".git", "index"))
			kept, _ := repo.Reference(name, false)
			if headBefore.String() != headAfter.String() || branchBefore.String() != branchAfter.String() || !bytes.Equal(indexBefore, indexAfter) || kept.Hash() != first {
				t.Fatal("the refused root changed HEAD, the branch, the index or the existing ref")
			}
			if _, err := repo.CommitObject(second); err != nil {
				t.Fatalf("the template's commit is gone: %v", err)
			}
		})
	}
}

// TestACollisionOnEitherRefKeepsTheOther covers a detached HEAD whose
// workspace branch also has commits: a collision on the branch's ref
// leaves no new ref for HEAD's commit either.
func TestACollisionOnEitherRefKeepsTheOther(t *testing.T) {
	folder := newWorkspace(t, "alpha")
	first := hookCommit(t, folder, "first.txt")
	second := hookCommit(t, folder, "second.txt")
	repo, _ := git.PlainOpen(folder)
	if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, first)); err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(PreservedBranch, first)); err != nil {
		t.Fatal(err)
	}
	if _, err := CommitRoot(folder, "alpha", generate(t, folder), "Create", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), string(PreservedBranch)) {
		t.Fatalf("collision: %v", err)
	}
	if _, err := repo.Reference(PreservedHead, false); err == nil {
		t.Fatal("a refused root left a new ref for HEAD's commit")
	}
	if branch, err := repo.Reference("refs/heads/alpha", false); err != nil || branch.Hash() != second {
		t.Fatalf("workspace branch %v %v", branch, err)
	}
}
