package backup

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
)

// openIn are the files and folders in a folder that this process has open, the folder itself
// included.
func openIn(t *testing.T, folder string) (paths []string) {
	t.Helper()
	descriptors, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range descriptors {
		if path, err := os.Readlink(filepath.Join("/proc/self/fd", d.Name())); err == nil && (path == folder || strings.HasPrefix(path, folder+"/")) {
			paths = append(paths, path)
		}
	}
	return paths
}

// A disk cannot be unmounted while something on it is open. So whatever was done with a
// workspace's folder, and however it ended, nothing of it stays open until the garbage
// collector comes by.
func TestNothingOfAFolderStaysOpen(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	remote := bareRemote(t)
	folder, commit := pushable(t, remote, "sample", "content")
	elsewhere := &Remote{URL: filepath.Join(t.TempDir(), "absent.git")}
	empty, without := t.TempDir(), t.TempDir()
	fails := func(err error) error {
		if err == nil {
			return errors.New("it succeeded")
		}
		return nil
	}
	ctx, log := t.Context(), io.Discard
	var plan *Plan
	for _, step := range []struct {
		name string
		does func() error
	}{
		{"init", func() error { return Init(empty, "sample") }},
		{"init of a folder that is not empty", func() error { return fails(Init(empty, "sample")) }},
		{"a repository that is not there", func() error { _, err := CommitAll(without, "sample", "m", log); return fails(err) }},
		{"a branch without a commit", func() error { _, err := CommitAll(empty, "sample", "m", log); return fails(err) }},
		{"pending without a commit", func() error { _, err := Pending(empty, "sample"); return fails(err) }},
		{"create pending", func() error { _, err := CreatePending(folder, "sample"); return err }},
		{"create commit", func() error { _, err := CreateCommit(folder, "sample"); return err }},
		{"push elsewhere", func() error { _, err := elsewhere.Push(ctx, folder, "sample", log); return fails(err) }},
		{"push", func() error { _, err := remote.Push(ctx, folder, "sample", log); return err }},
		{"push again", func() error { _, err := remote.Push(ctx, folder, "sample", log); return err }},
		{"extend", func() error { _, err := remote.Extend(ctx, folder, "sample", log); return err }},
		{"in history", func() error { _, err := InHistory(folder, "sample", commit); return err }},
		{"not in history", func() error { _, err := InHistory(folder, "sample", plumbing.NewHash("1")); return err }},
		{"fetch", func() error { _, err := remote.Fetch(ctx, folder, "sample", "sample", log); return err }},
		{"fetch of nothing", func() error { _, err := remote.Fetch(ctx, folder, "sample", "absent", log); return fails(err) }},
		{"plan", func() (err error) { plan, err = PlanApply(folder, "sample", "sample", log); return err }},
		{"change", func() error { _, err := plan.Change(folder, "file", 1<<20); return err }},
		{"write", func() error { _, err := plan.Write(folder, log); return err }},
		{"remove what was fetched", func() error { return RemoveFetched(folder, "sample") }},
		{"archive", func() error { _, err := remote.Archive(ctx, folder, "sample", time.Now(), log); return err }},
		{"pending", func() error { _, err := Pending(folder, "sample"); return err }},
		{"commit all", func() error {
			return errors.Join(os.WriteFile(filepath.Join(folder, "file"), []byte("more"), 0o644), second(CommitAll(folder, "sample", "m", log)))
		}},
		{"commit tracked", func() error { return second(CommitTracked(folder, "sample", "m")) }},
		{"commit an upgrade", func() error {
			return second(CommitUpgrade(folder, "sample", Output{Record: RecordName}, "m", log))
		}},
	} {
		if err := step.does(); err != nil {
			t.Errorf("%s: %v", step.name, err)
		}
		for _, in := range []string{folder, empty, without} {
			if open := openIn(t, in); len(open) != 0 {
				t.Fatalf("after %s these stay open: %q", step.name, open)
			}
		}
	}
}

func second[T any](_ T, err error) error { return err }
