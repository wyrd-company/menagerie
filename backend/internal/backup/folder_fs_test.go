package backup

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// replaced has an empty folder be at the path of another, and returns where that is then.
func replaced(t *testing.T, folder string) (away string) {
	t.Helper()
	away = folder + ".away"
	if err := errors.Join(os.Rename(folder, away), os.Mkdir(folder, 0o755)); err != nil {
		t.Fatal(err)
	}
	return away
}

// go-git waits for remotes while it holds a repository. What it does then is in the folder that
// was opened, and not in one that is at its path by now.
func TestARepositoryStaysTheOneThatWasOpened(t *testing.T) {
	folder := committed(t, "sample")
	repo, branch, done, err := open(folder, "sample")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	before, err := repo.Reference(branch, true)
	if err != nil {
		t.Fatal(err)
	}
	write(t, folder, "late.txt", "content\n")
	away := replaced(t, folder)

	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Add("late.txt"); err != nil {
		t.Fatal(err)
	}
	hash, err := w.Commit("late", &git.CommitOptions{Author: &object.Signature{Name: "Sample", Email: "sample@example.test"}})
	if err != nil {
		t.Fatal(err)
	}
	if there, err := os.ReadDir(folder); err != nil || len(there) != 0 {
		t.Errorf("the folder that came instead has %v, %v", there, err)
	}
	again, err := git.PlainOpen(away)
	if err != nil {
		t.Fatal(err)
	}
	after, err := again.Reference(branch, true)
	if err != nil || after.Hash() != hash || after.Hash() == before.Hash() {
		t.Errorf("the branch of the workspace is at %v, %v; want %s", after, err, hash)
	}
	if paths := tree(t, again, hash); !slices.Contains(paths, "late.txt") {
		t.Errorf("the commit has %q", paths)
	}
}

// The ignore files that are found by their path say nothing when it leads elsewhere: a commit
// without them would take what the workspace leaves out.
func TestIgnoreRulesOfAnotherFolderAreNotRead(t *testing.T) {
	folder := committed(t, "sample")
	write(t, folder, ".git/info/exclude", "secret.txt\n")
	write(t, folder, "secret.txt", "content\n")
	repo, _, done, err := open(folder, "sample")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	beforeExcludeOpen = func(path string) {
		if strings.HasSuffix(path, filepath.Join("info", "exclude")) {
			replaced(t, folder)
		}
	}
	t.Cleanup(func() { beforeExcludeOpen = func(string) {} })
	if err := ignoreRules(repo, w, folder, io.Discard); err == nil || !strings.Contains(err.Error(), "was replaced by another one meanwhile") {
		t.Errorf("the rules are read: %v", err)
	}
}
