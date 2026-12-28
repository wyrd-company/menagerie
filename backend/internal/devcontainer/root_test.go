package devcontainer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// leavingRoot is a workspace root that is replaced by an empty folder at one of the waits of
// an operation, as when its disk goes away. It is the operation's progress, and its others:
// Docker and who gives the runner's image.
type leavingRoot struct {
	bufferProgress
	t      *testing.T
	opened *workspace.Opened
	path   string
	// goAt is the wait at which it goes, 0 for none, and waits those that were.
	goAt  int
	waits []string
	// inDocker says that it is there for Docker.
	inDocker bool
	imageErr error
}

func newLeavingRoot(t *testing.T, path string, goAt int) *leavingRoot {
	t.Helper()
	root, err := workspace.NewRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := root.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return &leavingRoot{t: t, opened: opened, path: path, goAt: goAt, inDocker: true}
}

func (l *leavingRoot) Phase(name string) error {
	if err := l.Here(); err != nil {
		return err
	}
	return l.bufferProgress.Phase(name)
}

func (l *leavingRoot) Here() error { return l.opened.AtItsPath() }

func (l *leavingRoot) away() string { return l.path + ".away" }

func (l *leavingRoot) wait(what string) {
	l.waits = append(l.waits, what)
	if len(l.waits) != l.goAt {
		return
	}
	if err := errors.Join(os.Rename(l.path, l.away()), os.Mkdir(l.path, 0o755)); err != nil {
		l.t.Error(err)
	}
}

func (l *leavingRoot) image(context.Context) (string, error) {
	l.wait("the runner's image")
	return "runner:sample", l.imageErr
}

const bindSourceCheck = "the check of a bind source"

func (l *leavingRoot) BindSourceExists(_ context.Context, _, _, source string, _ io.Writer) (bool, error) {
	_, err := os.Lstat(source)
	l.wait(bindSourceCheck)
	return err == nil && l.inDocker, nil
}

func (l *leavingRoot) Run(_ context.Context, c throwaway.Command) (int, error) {
	if c.Kind == throwaway.KindFolderRemoval {
		if err := emptyFolder(c.Folder); err != nil {
			l.t.Error(err)
		}
	} else if err := os.WriteFile(filepath.Join(c.Folder, "initialized"), nil, 0o644); err != nil {
		l.t.Error(err)
	}
	l.wait("the container for " + c.Kind)
	return 0, nil
}

func emptyFolder(folder string) error {
	entries, err := os.ReadDir(folder)
	for _, e := range entries {
		err = errors.Join(err, os.RemoveAll(filepath.Join(folder, e.Name())))
	}
	return err
}

func (l *leavingRoot) runtime() *Runtime {
	// Docker Engine refuses everything.
	return New(networkEngine(l.t, nil, http.StatusInternalServerError), Options{Environ: func() []string { return nil }, BindSources: l, RunnerImage: l.image, Containers: l})
}

// contents are the paths below a folder.
func contents(t *testing.T, folder string) (paths []string) {
	t.Helper()
	err := filepath.WalkDir(folder, func(path string, _ os.DirEntry, err error) error {
		if rel, _ := filepath.Rel(folder, path); rel != "." {
			paths = append(paths, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

// rootLeaves runs an operation of the runtime once for each of its waits, with the workspace
// root replaced at that wait, and once with none. The operation must fail for the root, must
// not write into the folder that is there instead, and must not take another step.
func rootLeaves(t *testing.T, body string, op func(rt *Runtime, folder string, p Progress) error, also func(t *testing.T, l *leavingRoot, err error)) {
	t.Helper()
	run := func(t *testing.T, goAt int) *leavingRoot {
		folder, _ := definitionFixture(t, body)
		l := newLeavingRoot(t, filepath.Dir(folder), goAt)
		err := op(l.runtime(), folder, l)
		also(t, l, err)
		return l
	}
	whole := run(t, 0)
	if len(whole.waits) == 0 {
		t.Fatal("the operation has no wait")
	}
	for i, what := range whole.waits {
		t.Run(fmt.Sprintf("%d at %s", i+1, what), func(t *testing.T) {
			l := run(t, i+1)
			// Asking Docker for a path changes nothing.
			further := slices.DeleteFunc(slices.Clone(l.waits[i+1:]), func(what string) bool { return what == bindSourceCheck })
			if len(further) != 0 {
				t.Errorf("the operation went on after the root went: %q", l.waits)
			}
			if there := contents(t, l.path); len(there) != 0 {
				t.Errorf("the folder that came instead has %q", there)
			}
		})
	}
}

func wantUnusable(t *testing.T, l *leavingRoot, err error) {
	t.Helper()
	if l.goAt == 0 {
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	if !errors.As(err, new(*workspace.Unusable)) || !strings.Contains(err.Error(), "was replaced by another folder") {
		t.Errorf("the operation ended with %v", err)
	}
}

func TestABuildEndsWhenTheWorkspaceRootGoes(t *testing.T) {
	const body = `{"image": "sample", "initializeCommand": "true", "mounts": ["type=bind,source=${localWorkspaceFolder}/cache,target=/cache"]}`
	rootLeaves(t, body, func(rt *Runtime, folder string, p Progress) error {
		b, err := rt.BeginStart(folder, p)
		if err != nil {
			return err
		}
		return b.Build(context.Background())
	}, wantUnusable)
}

// The folder that is opened for the sources of bind mounts is the one that they are made in.
func TestNoBindSourceIsMadeInAnotherRoot(t *testing.T) {
	folder, dc := definitionFixture(t, `{"image": "sample", "mounts": ["type=bind,source=${localWorkspaceFolder}/cache,target=/cache"]}`)
	l := newLeavingRoot(t, filepath.Dir(folder), 1)
	l.wait("the root goes")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	wantUnusable(t, l, createBindSources(context.Background(), dc, folder, map[string]string{}, l))
	if there := contents(t, l.path); !slices.Equal(there, []string{"sample"}) {
		t.Errorf("the folder that came instead has %q", there)
	}
}

// The path of a workspace can lead Docker elsewhere while it leads Menagerie to the
// workspace, for each has a mount of its own.
func TestAStartEndsWhenDockerDoesNotHaveTheWorkspace(t *testing.T) {
	folder, _ := definitionFixture(t, `{"image": "sample", "initializeCommand": "true"}`)
	for name, at := range map[string]func(b *BringUp, l *leavingRoot) error{
		"build": func(b *BringUp, l *leavingRoot) error {
			l.inDocker = false
			return b.Build(context.Background())
		},
		"create": func(b *BringUp, l *leavingRoot) error {
			if err := b.Build(context.Background()); err != nil {
				t.Fatal(err)
			}
			l.inDocker = false
			_, err := b.Create(context.Background())
			return err
		},
		"up": func(b *BringUp, l *leavingRoot) error {
			if err := b.Build(context.Background()); err != nil {
				t.Fatal(err)
			}
			l.inDocker = false
			return b.Up(context.Background())
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeavingRoot(t, filepath.Dir(folder), 0)
			b, err := l.runtime().BeginStart(folder, l)
			if err != nil {
				t.Fatal(err)
			}
			err = at(b, l)
			if !errors.As(err, new(*workspace.Unusable)) || !strings.Contains(err.Error(), "Docker does not have "+filepath.Join(folder, ".devcontainer", "devcontainer.json")) {
				t.Errorf("the start ended with %v", err)
			}
			if i := slices.Index(l.waits, "the container for "+throwaway.KindInitializeCommand); name == "build" && i >= 0 {
				t.Error("initializeCommand ran")
			}
		})
	}
}

// Without the image of the check nobody can ask Docker. A start that needs no such image
// otherwise goes on, and says so.
func TestAStartWithoutTheRunnersImageSaysThatDockerWasNotAsked(t *testing.T) {
	folder, _ := definitionFixture(t, `{"image": "sample"}`)
	l := newLeavingRoot(t, filepath.Dir(folder), 0)
	l.imageErr = &throwaway.ImageError{Err: errors.New("no such image")}
	b, err := l.runtime().BeginStart(folder, l)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Build(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(l.String(), "whether Docker has the workspace folder was not checked") {
		t.Errorf("console %q", l.String())
	}
}

func TestARemovalEndsWhenTheWorkspaceRootGoes(t *testing.T) {
	emptied := 0
	rootLeaves(t, `{"image": "sample"}`, func(rt *Runtime, folder string, p Progress) error {
		emptied = 0
		return rt.RemoveFolder(context.Background(), folder, p, func() error {
			emptied++
			p.(*leavingRoot).wait("the end of the removal in the data")
			return nil
		})
	}, func(t *testing.T, l *leavingRoot, err error) {
		wantUnusable(t, l, err)
		if last := l.waits[len(l.waits)-1]; (emptied > 0) != strings.HasPrefix(last, "the end of") {
			t.Errorf("emptied ran %d times, and the last wait was %s", emptied, last)
		}
	})
}
