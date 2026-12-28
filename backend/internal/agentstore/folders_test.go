package agentstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// of is an assignment of the name alpha to a workspace.
func of(id string) []agentprotocol.Assignment {
	a := assigned("alpha", "of-"+id)
	a.WorkspaceID = id
	return []agentprotocol.Assignment{a}
}

// in is the identity of the root of hosted.
const in = "1:2"

// hosted is an agent's data whose host has a workspace root, and which has heard that it had no
// workspace.
func hosted(t *testing.T) *Store {
	t.Helper()
	s := open(t)
	must(t, s.Update(t.Context(), func(tx *Tx) error {
		return tx.HasFolders(nil, in)
	}))
	return s
}

// found records that a workspace's folder is there, in the root that the data have, or in the
// first that they get.
func found(s *Store, name string) error {
	ctx := context.Background()
	if err := s.Update(ctx, func(tx *Tx) error {
		_, err := tx.exec(`UPDATE host SET root_identity = coalesce(root_identity, ?), told = 1`, in)
		return err
	}); err != nil {
		return err
	}
	known, err := s.Known(ctx)
	if err != nil {
		return err
	}
	_, err = s.Found(ctx, name, known.Identity)
	return err
}

// recorded fails unless a change of the folders was recorded.
func recorded(t *testing.T) func(bool, error) {
	return func(is bool, err error) {
		t.Helper()
		if err != nil || !is {
			t.Fatalf("recorded: %v, %v", is, err)
		}
	}
}

// A folder is a workspace from the moment something says which, and until it is gone. Then
// that workspace has ended, whatever names it later, and only a create makes a folder be it.
// While a workspace is being created nothing else says so.
func TestAFolderIsOneWorkspace(t *testing.T) {
	type step struct {
		does string
		// assigned is the assignment that a step stores, and is what the folder is after it.
		assigned, is string
		gives        bool
	}
	for name, steps := range map[string][]step{
		"found, then assigned":                     {{does: "found"}, {does: "assigned", assigned: "one", is: "one", gives: true}},
		"assigned, then found":                     {{does: "assigned", assigned: "one"}, {does: "found", is: "one", gives: true}},
		"gone, and there again":                    {{does: "found"}, {does: "assigned", assigned: "one", is: "one", gives: true}, {does: "gone"}, {does: "found"}, {does: "assigned", assigned: "one"}, {does: "assigned", assigned: "two", is: "two", gives: true}},
		"gone before it was assigned":              {{does: "found"}, {does: "gone"}, {does: "assigned", assigned: "one"}, {does: "found", is: "one", gives: true}},
		"looked for in vain, and there later":      {{does: "assigned", assigned: "one"}, {does: "gone"}, {does: "found"}, {does: "assigned", assigned: "one"}},
		"made by its create, looked for before":    {{does: "assigned", assigned: "one"}, {does: "gone"}, {does: "found"}, {does: "made", assigned: "one", is: "one", gives: true}},
		"made by its create":                       {{does: "made", assigned: "one", is: "one"}, {does: "assigned", assigned: "one", is: "one", gives: true}},
		"another workspace by another controller":  {{does: "found"}, {does: "assigned", assigned: "one", is: "one", gives: true}, {does: "assigned", assigned: "two", is: "two", gives: true}, {does: "assigned", assigned: "one", is: "two"}},
		"someone's, before its create is assigned": {{does: "found"}, {does: "being created", assigned: "one"}, {does: "found"}, {does: "being created", assigned: "one"}, {does: "assigned"}},
		"someone's, after its create is assigned":  {{does: "being created", assigned: "one"}, {does: "found"}, {does: "gone"}, {does: "found"}, {does: "assigned"}},
		"someone's, and gone before it is made":    {{does: "being created", assigned: "one"}, {does: "found"}, {does: "gone"}, {does: "made", assigned: "one", is: "one", gives: true}, {does: "found", is: "one", gives: true}, {does: "assigned", assigned: "one", is: "one", gives: true}},
		"someone's, gone unseen before it is made": {{does: "found"}, {does: "assigned", assigned: "two", is: "two", gives: true}, {does: "made", assigned: "one", is: "one"}, {does: "assigned", assigned: "two", is: "one"}, {does: "being created", assigned: "one", is: "one", gives: true}},
		"made while it is created, and gone":       {{does: "being created", assigned: "one"}, {does: "made", assigned: "one", is: "one", gives: true}, {does: "gone"}, {does: "found"}, {does: "assigned", assigned: "one"}},
		"no longer assigned":                       {{does: "found"}, {does: "assigned", assigned: "one", is: "one", gives: true}, {does: "assigned", is: "one"}},
		"deleted":                                  {{does: "found"}, {does: "assigned", assigned: "one", is: "one", gives: true}, {does: "deleted"}, {does: "found"}, {does: "assigned", assigned: "one"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, ctx := hosted(t), t.Context()
			for i, step := range steps {
				h, err := s.Holding(ctx, "alpha")
				must(t, err)
				switch step.does {
				case "found":
					recorded(t)(s.Found(ctx, "alpha", in))
				case "gone":
					recorded(t)(s.Gone(ctx, "alpha", h.Folder, in))
				case "made":
					recorded(t)(s.made(ctx, "alpha", step.assigned, in))
				case "deleted":
					must(t, s.RemoveWorkspace(ctx, "alpha"))
				case "assigned", "being created":
					var document []agentprotocol.Assignment
					if step.assigned != "" {
						document = of(step.assigned)
					}
					if step.does == "being created" {
						document[0].Role = agentprotocol.RoleCreating
					}
					if _, _, err := s.Assign(ctx, int64(i+1), document, "process"); err != nil {
						t.Fatal(err)
					}
				}
				if h, err = s.Holding(ctx, "alpha"); err != nil || h.Folder.ID != step.is {
					t.Errorf("%d: %s %s: the folder is %+v, %v", i, step.does, step.assigned, h.Folder, err)
				}
				a, err := s.BackedUp(ctx, "alpha")
				if step.gives && (err != nil || a.BackupRepository.ID != "of-"+step.is) || !step.gives && !errors.Is(err, ErrNotAssigned) {
					t.Errorf("%d: %s %s: it backs up to %+v, %v", i, step.does, step.assigned, a.BackupRepository, err)
				}
			}
		})
	}
}

// What is only a workspace's goes with its folder. What the host holds for it stays.
func TestAWorkspaceThatIsGoneLeavesWhatTheHostHolds(t *testing.T) {
	s, ctx := hosted(t), t.Context()
	revision := int64(4)
	must(t, s.Update(ctx, func(tx *Tx) error {
		return errors.Join(tx.HasFolder("alpha"), tx.Add(Workspace{Name: "alpha", Held: Held{Names: []Name{{Name: "alpha", Agent: "host-a", Current: true, BindingID: "b-1"}}, Keys: []Key{{"workspaces", "alpha"}}},
			Named: Named{Key: "workspaces/alpha", Values: map[string]string{"team": "crew"}}, AppliedRevision: &revision, Failure: &ApplyFailure{"binding-pending", "try again"}, SelectionRevision: 5, Declared: &Declared{Policies: []string{"ssh"}}}))
	}), s.Recording(ctx, "alpha", "job", "process"))
	before, err := s.Holding(ctx, "alpha")
	must(t, err)
	recorded(t)(s.Gone(ctx, "alpha", before.Folder, in))
	h, err := s.Holding(ctx, "alpha")
	must(t, err)
	if want := (Holding{Held: before.Held, Named: Named{Values: map[string]string{}}}); !reflect.DeepEqual(h, want) {
		t.Errorf("the host has %+v, not %+v", h, want)
	}
	if err := s.Update(ctx, func(tx *Tx) error {
		if undecided, err := tx.Undecided("alpha"); err != nil || undecided {
			t.Errorf("its backup repository is undecided: %v, %v", undecided, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Without a name or a key nothing of it is left.
	must(t, s.ForgetName(ctx, "alpha", "alpha"), s.ForgetKey(ctx, "alpha", Key{"workspaces", "alpha"}))
	recorded(t)(s.Gone(ctx, "alpha", Folder{}, in))
	if rows(t, s, `SELECT name FROM workspaces`) != 0 {
		t.Error("the workspace stays")
	}
}

// A look that began before a create made the folder does not say that it is gone.
func TestAFolderThatWasMadeSinceIsNotGone(t *testing.T) {
	s, ctx := hosted(t), t.Context()
	before, err := s.Holding(ctx, "alpha")
	must(t, err)
	recorded(t)(s.made(ctx, "alpha", "one", in))
	if recorded, err := s.Gone(ctx, "alpha", before.Folder, in); err != nil || recorded {
		t.Errorf("recorded %v, %v", recorded, err)
	}
	if h, err := s.Holding(ctx, "alpha"); err != nil || h.Folder != (Folder{There: true, ID: "one"}) {
		t.Errorf("the folder is %+v, %v", h.Folder, err)
	}
}

// roots are folders of which one at a time is at the path of the workspace root.
type roots struct {
	t         *testing.T
	s         *Store
	dir, path string
	root      *workspace.Root
}

func newRoots(t *testing.T) *roots {
	t.Helper()
	r := &roots{t: t, s: open(t), dir: t.TempDir()}
	r.path = filepath.Join(r.dir, "root")
	r.is("first")
	var err error
	if r.root, err = workspace.NewRoot(r.path); err != nil {
		t.Fatal(err)
	}
	return r
}

// is has a folder be the workspace root, made with these entries, of which those that end in a
// slash are folders.
func (r *roots) is(name string, entries ...string) {
	r.t.Helper()
	must(r.t, os.MkdirAll(filepath.Join(r.dir, name), 0o755))
	for _, entry := range entries {
		at := filepath.Join(r.dir, name, entry)
		must(r.t, os.MkdirAll(filepath.Dir(at), 0o755))
		if strings.HasSuffix(entry, "/") {
			must(r.t, os.MkdirAll(at, 0o755))
		} else {
			must(r.t, os.WriteFile(at, nil, 0o644))
		}
	}
	_ = os.Remove(r.path)
	must(r.t, os.Symlink(name, r.path))
}

// looks fails unless the root is refused as said.
func (r *roots) looks(what string, refused bool) {
	r.t.Helper()
	ctx := r.t.Context()
	if _, err := r.s.See(ctx, r.root); errors.As(err, new(*workspace.Unusable)) != refused || !refused && err != nil {
		r.t.Fatalf("%s: %v", what, err)
	}
	there, err := r.root.See()
	must(r.t, err)
	known, err := r.s.Known(ctx)
	if err != nil || (known.Identity == there.Identity) == refused {
		r.t.Errorf("%s: known is %+v, %v", what, known, err)
	}
}

// has records these workspaces as found in the root that is known.
func (r *roots) has(names ...string) {
	r.t.Helper()
	known, err := r.s.Known(r.t.Context())
	must(r.t, err)
	for _, name := range names {
		recorded(r.t)(r.s.Found(r.t.Context(), name, known.Identity))
	}
}

// accepts says whether the file with which an operator accepts a root is in it.
func (r *roots) accepts(name string) bool {
	_, err := os.Lstat(filepath.Join(r.dir, name, workspace.AcceptName))
	return err == nil
}

// The root is the host's while it is the same folder, or has one of the host's workspaces with
// its repository. Another that is accepted is the root from then on.
func TestTheRootIsTheOneWithTheHostsWorkspaces(t *testing.T) {
	r := newRoots(t)
	r.looks("the first root there is", false)
	r.is("second")
	r.looks("another, while the host has no workspaces", false)
	r.has("alpha", "beta")
	r.looks("the same, although its workspaces are gone", false)
	r.is("mountpoint")
	r.looks("an empty one", true)
	r.is("elsewhere", "gamma/.git/HEAD")
	r.looks("one with other workspaces", true)
	r.is("docker", "alpha/", "beta/.git/")
	r.looks("one in which Docker has made the sources of bind mounts", true)
	r.is("docker-deep", "alpha/.git/HEAD/", "beta/.cache/pip/log")
	r.looks("one in which it has made more, and a container has written", true)
	r.is("rebooted", "beta/.git/HEAD", "gamma/")
	r.looks("one with a workspace of the host", false)
	must(t, os.RemoveAll(filepath.Join(r.dir, "rebooted", "beta")))
	r.looks("the same without it", false)
	must(t, os.Remove(r.path), os.WriteFile(r.path, nil, 0o644))
	_, err := r.s.See(t.Context(), r.root)
	if !errors.As(err, new(*workspace.Unusable)) || !strings.HasPrefix(err.Error(), "read workspace root: ") {
		t.Errorf("one that is no folder: %v", err)
	}
	if known, err := r.s.Known(t.Context()); err != nil || !slices.Equal(known.Folders, []string{"alpha", "beta"}) {
		t.Errorf("known is %+v, %v", known, err)
	}
}

// coarseClock is more than the clock of a file system can be behind.
const coarseClock = 30 * time.Millisecond

// An operator accepts another root with a file in it, which is taken once and for that root
// alone.
func TestAnOperatorAcceptsAnotherRoot(t *testing.T) {
	const file = workspace.AcceptName
	begin := func(t *testing.T) *roots {
		r := newRoots(t)
		r.looks("the first", false)
		r.has("alpha")
		return r
	}
	t.Run("with a file", func(t *testing.T) {
		r := begin(t)
		r.is("fresh", file)
		r.looks("one with the file", false)
		if r.accepts("fresh") {
			t.Error("the file stays")
		}
		r.looks("the same again", false)
		r.is("other")
		r.looks("another without it", true)
		r.is("fresh")
		r.looks("the accepted one", false)
	})
	for name, make := range map[string]func(string) error{
		"a folder": func(at string) error { return os.Mkdir(at, 0o755) },
		"a link":   func(at string) error { return os.Symlink("/dev/null", at) },
	} {
		t.Run("not with "+name, func(t *testing.T) {
			r := begin(t)
			r.is("fresh")
			must(t, make(filepath.Join(r.path, file)))
			r.looks("one with "+name, true)
		})
	}
	t.Run("in the root that is already the host's", func(t *testing.T) {
		r := begin(t)
		r.is("first", file)
		r.looks("the same with the file", false)
		if r.accepts("first") {
			t.Error("the file stays, and would count when this root is seen again")
		}
		r.is("rebooted", "alpha/.git/HEAD", file)
		r.looks("one that is the host's without it", false)
		if r.accepts("rebooted") {
			t.Error("the file stays")
		}
	})
	t.Run("not when it cannot be removed", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root removes a file from any folder")
		}
		r := begin(t)
		r.is("fresh", file)
		fresh := filepath.Join(r.dir, "fresh")
		must(t, os.Chmod(fresh, 0o555))
		t.Cleanup(func() { _ = os.Chmod(fresh, 0o755) })
		r.looks("one from which it cannot be removed", true)
		if _, err := r.s.See(t.Context(), r.root); !strings.Contains(err.Error(), "cannot remove it") {
			t.Errorf("the error is %v", err)
		}
		// Taken away by hand, it says nothing.
		must(t, os.Chmod(fresh, 0o755), os.Remove(filepath.Join(fresh, file)))
		r.looks("the same without it", true)
	})
	t.Run("not with one from when the disk was missing", func(t *testing.T) {
		r := begin(t)
		r.is("mountpoint")
		r.looks("the folder below the disk", true)
		// Its own times say nothing: they can be those of a file that it was copied from.
		later := time.Now().Add(time.Hour)
		must(t, os.WriteFile(filepath.Join(r.path, file), nil, 0o644), os.Chtimes(filepath.Join(r.path, file), later, later))
		// The disk is mounted before anybody looks again, and the file is below it from then on.
		time.Sleep(3 * coarseClock)
		r.is("first")
		r.looks("the disk", false)
		r.is("mountpoint")
		r.looks("the folder below the disk, once more", true)
		if _, err := r.s.See(t.Context(), r.root); err == nil || !strings.Contains(err.Error(), "older than the last look at the right folder") {
			t.Errorf("the error is %v", err)
		}
		must(t, os.Remove(filepath.Join(r.path, file)), os.WriteFile(filepath.Join(r.path, file), nil, 0o644))
		r.looks("with a file of now", false)
	})
	t.Run("nor with one that nobody could remove", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root removes a file from any folder")
		}
		r := begin(t)
		r.is("first", file)
		must(t, os.Chmod(filepath.Join(r.dir, "first"), 0o555))
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(r.dir, "first"), 0o755) })
		time.Sleep(3 * coarseClock)
		r.looks("the host's root", false)
		r.is("fresh", file)
		r.looks("the next root", false)
		r.has("beta")
		time.Sleep(3 * coarseClock)
		r.is("first")
		r.looks("the one before, with its file", true)
	})
	// The clock was an hour ahead when the root was last there, so each file is older than that.
	for name, looks := range map[string]bool{"after a look without one": true, "in the place of the one before": false} {
		t.Run("with a new one, whatever the clocks say, "+name, func(t *testing.T) {
			r := begin(t)
			must(t, r.s.Update(t.Context(), func(tx *Tx) error {
				_, err := tx.exec(`UPDATE host SET root_seen_at = ?`, time.Now().Add(time.Hour).UnixMilli())
				return err
			}))
			r.is("fresh", file)
			r.looks("with a file", true)
			r.looks("with the same file", true)
			must(t, os.Remove(filepath.Join(r.path, file)))
			if looks {
				r.looks("without it", true)
			}
			time.Sleep(coarseClock)
			must(t, os.WriteFile(filepath.Join(r.path, file), nil, 0o644))
			r.looks("with a new one", false)
			r.looks("the root from then on", false)
		})
	}
	t.Run("but not after the host's root was there again", func(t *testing.T) {
		r := begin(t)
		r.is("mountpoint")
		r.looks("the folder below the disk", true)
		must(t, os.WriteFile(filepath.Join(r.path, file), nil, 0o644))
		r.is("first")
		time.Sleep(3 * coarseClock)
		r.looks("the disk", false)
		r.is("mountpoint")
		r.looks("the folder below it, with an old file", true)
		must(t, os.Remove(filepath.Join(r.path, file)))
		r.looks("without it", true)
		must(t, os.WriteFile(filepath.Join(r.path, file), nil, 0o644))
		r.is("first")
		time.Sleep(3 * coarseClock)
		r.looks("the disk, before anybody has seen the new file", false)
		r.is("mountpoint")
		r.looks("the folder below it, with the file from before", true)
	})
	// unread has the root decided on while nothing in it can be read, although it was opened.
	unread := func(t *testing.T, r *roots) error {
		t.Helper()
		opened, err := r.root.Open()
		must(t, err)
		defer opened.Close()
		must(t, os.Chmod(r.path, 0o444))
		defer func() { must(t, os.Chmod(r.path, 0o755)) }()
		return r.s.decide(t.Context(), opened)
	}
	// refused has an old file refused in the folder below a missing disk.
	refused := func(t *testing.T) *roots {
		t.Helper()
		if os.Getuid() == 0 {
			t.Skip("root reads every folder")
		}
		r := begin(t)
		r.is("mountpoint")
		r.looks("the folder below the disk", true)
		must(t, os.WriteFile(filepath.Join(r.path, file), nil, 0o644))
		r.is("first")
		time.Sleep(3 * coarseClock)
		r.looks("the disk", false)
		r.is("mountpoint")
		r.looks("the folder below it, with an old file", true)
		return r
	}
	t.Run("nor with a refused one that could not be read for a moment", func(t *testing.T) {
		r := refused(t)
		if err := unread(t, r); !errors.As(err, new(*workspace.Unusable)) || !strings.Contains(err.Error(), "read whether the workspace root "+r.path+" has the file "+file) {
			t.Errorf("while it cannot be read: %v", err)
		}
		r.looks("the same file", true)
		must(t, os.Remove(filepath.Join(r.path, file)))
		r.looks("without it", true)
		if err := unread(t, r); !errors.As(err, new(*workspace.Unusable)) {
			t.Errorf("while that cannot be read: %v", err)
		}
		must(t, os.WriteFile(filepath.Join(r.path, file), nil, 0o644))
		r.looks("with a new one", false)
	})
	t.Run("nor with a refused one that something else was in the place of", func(t *testing.T) {
		r := refused(t)
		was := r.s.refused
		must(t, os.Rename(filepath.Join(r.path, file), filepath.Join(r.dir, "aside")), os.Mkdir(filepath.Join(r.path, file), 0o755))
		r.looks("a folder of the name", true)
		if r.s.refused != was {
			t.Errorf("the file that was refused is %+v, and was %+v", r.s.refused, was)
		}
	})
	t.Run("the host's root goes on while it cannot be read whether it has one", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root reads every folder")
		}
		r := begin(t)
		r.is("first", file)
		if err := unread(t, r); err != nil {
			t.Errorf("the root is refused: %v", err)
		}
		if !r.accepts("first") {
			t.Fatal("the file is gone, so it was read")
		}
		r.looks("the root", false)
		if r.accepts("first") {
			t.Error("the next look leaves it there")
		}
	})
	t.Run("nor with one that could not be removed then", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root removes a file from any folder")
		}
		r := begin(t)
		time.Sleep(3 * coarseClock)
		mountpoint := filepath.Join(r.dir, "mountpoint")
		r.is("mountpoint", file)
		must(t, os.Chmod(mountpoint, 0o555))
		t.Cleanup(func() { _ = os.Chmod(mountpoint, 0o755) })
		r.looks("the folder below the disk, with a file that stays", true)
		time.Sleep(3 * coarseClock)
		r.is("first")
		r.looks("the disk", false)
		must(t, os.Chmod(mountpoint, 0o755))
		r.is("mountpoint")
		r.looks("the folder below it, with the file from before", true)
	})
	t.Run("one at a time", func(t *testing.T) {
		for range 20 {
			r := begin(t)
			r.is("fresh", file)
			start, errs := make(chan struct{}), make(chan error)
			for range 8 {
				go func() {
					<-start
					_, err := r.s.See(t.Context(), r.root)
					errs <- err
				}()
			}
			close(start)
			for range 8 {
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	t.Run("one at a time, when the next comes as the file is being taken", func(t *testing.T) {
		r := begin(t)
		r.is("fresh", file)
		next := make(chan error, 1)
		r.once("taken", func() {
			go func() { _, err := r.s.See(context.Background(), r.root); next <- err }()
			select {
			case err := <-next:
				t.Errorf("the next does not wait: %v", err)
				next <- err
			case <-time.After(200 * time.Millisecond):
			}
		})
		r.looks("the first", false)
		must(t, <-next)
		r.looks("after both", false)
	})
	// A process that stops after each step of taking the file.
	accepting := func(r *roots, name string) {
		r.t.Helper()
		opened, err := r.root.Open()
		must(r.t, err)
		defer opened.Close()
		must(r.t, r.s.Update(r.t.Context(), func(tx *Tx) error {
			_, err := tx.exec(`UPDATE host SET accepting_root = ?`, opened.Identity())
			return err
		}))
	}
	t.Run("a stop before it is removed", func(t *testing.T) {
		r := begin(t)
		r.is("fresh", file)
		accepting(r, "fresh")
		r.looks("the next look", false)
		if r.accepts("fresh") {
			t.Error("the file stays")
		}
	})
	t.Run("a stop after it was removed", func(t *testing.T) {
		r := begin(t)
		r.is("fresh")
		accepting(r, "fresh")
		r.is("other")
		r.looks("another root", true)
		r.is("fresh")
		r.looks("the one that was being accepted", false)
	})
	t.Run("a stop, and the earlier root is back first", func(t *testing.T) {
		r := begin(t)
		r.is("fresh")
		accepting(r, "fresh")
		r.is("first")
		r.looks("the earlier root", false)
		r.is("fresh")
		r.looks("the one that was being accepted", true)
	})
}

// What was found in a folder that is not the host's root is not recorded, and neither is what
// was made there.
func TestNothingIsRecordedFromAnotherRoot(t *testing.T) {
	r := newRoots(t)
	r.looks("the root", false)
	r.has("alpha")
	r.is("mountpoint")
	in, err := r.root.See()
	must(t, err)
	ctx := t.Context()
	for what, record := range map[string]func() (bool, error){
		"found": func() (bool, error) { return r.s.Found(ctx, "beta", in.Identity) },
		"gone":  func() (bool, error) { return r.s.Gone(ctx, "alpha", Folder{There: true}, in.Identity) },
		"made":  func() (bool, error) { return r.s.made(ctx, "beta", "one", in.Identity) },
	} {
		if recorded, err := record(); err != nil || recorded {
			t.Errorf("%s: recorded %v, %v", what, recorded, err)
		}
	}
	if known, err := r.s.Known(ctx); err != nil || !slices.Equal(known.Folders, []string{"alpha"}) {
		t.Errorf("known is %+v, %v", known, err)
	}
}

// once has something happen at a point of the next decision about the root.
func (r *roots) once(point string, happens func()) {
	r.s.reached = func(at string) {
		if at == point {
			r.s.reached = nil
			happens()
		}
	}
	r.t.Cleanup(func() {
		if r.s.reached != nil {
			r.t.Errorf("no decision came to the point %q", point)
		}
	})
}

// The first assignments can be stored at any point of a decision about the root. What was
// decided before them counts no more, as when they come after it: a root that was taken for
// want of any workspace, and a file that an operator made before they named the workspaces.
// So no workspace that they name ends in a root in which nobody has seen it.
func TestTheFirstAssignmentsComeWhileTheRootIsDecidedOn(t *testing.T) {
	const file = workspace.AcceptName
	first := func(r *roots) {
		if _, _, err := r.s.Assign(context.Background(), 1, of("one"), "process"); err != nil {
			r.t.Error(err)
		}
	}
	// others has the host know of another workspace, which it found itself.
	others := func(r *roots) {
		r.is("first", "gamma/.git/HEAD")
		r.looks("the root before", false)
		r.has("gamma")
	}
	for name, c := range map[string]struct {
		point string
		// before is what the host has seen, and root what is at the path then.
		before, root func(r *roots)
		is           bool
	}{
		"the first look at an empty root": {"read", nil, nil, false},
		"another look at it":              {"read", func(r *roots) { r.looks("the root before", false); r.s.good.Store(false) }, nil, false},
		"a root with other workspaces":    {"read", func(r *roots) { others(r); r.s.good.Store(false) }, nil, false},
		"such a root, numbered anew":      {"read", others, func(r *roots) { r.is("rebooted", "gamma/.git/HEAD") }, false},
		"its own root":                    {"read", nil, func(r *roots) { r.is("first", "alpha/.git/HEAD") }, true},
		"a file that nobody has read yet": {"read", others, func(r *roots) { r.is("fresh", file) }, true},
		"a file that is being taken":      {"taken", others, func(r *roots) { r.is("fresh", file) }, false},
		"a file that is removed":          {"removed", others, func(r *roots) { r.is("fresh", file) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRoots(t)
			for _, does := range []func(*roots){c.before, c.root} {
				if does != nil {
					does(r)
				}
			}
			r.once(c.point, func() { first(r) })
			r.looks("as the assignments come", !c.is)
			r.looks("after them", !c.is)
			for _, name := range []string{"first", "fresh"} {
				if r.accepts(name) {
					t.Errorf("the file stays in %s", name)
				}
			}
			if c.is {
				return
			}
			h, err := r.s.Holding(t.Context(), "alpha")
			must(t, err, r.s.Update(t.Context(), func(tx *Tx) error {
				if ended, err := tx.Ended("one"); err != nil || ended || h.Folder != (Folder{There: true, ID: "one"}) {
					t.Errorf("the workspace is %+v, and has ended: %t, %v", h.Folder, ended, err)
				}
				return nil
			}))
			must(t, os.WriteFile(filepath.Join(r.path, file), nil, 0o644))
			r.looks("with a file from then on", false)
		})
	}
	t.Run("a file that was taken when the process stopped", func(t *testing.T) {
		r := newRoots(t)
		others(r)
		r.is("fresh")
		opened, err := r.root.Open()
		must(t, err)
		defer opened.Close()
		must(t, r.s.Update(t.Context(), func(tx *Tx) error {
			_, err := tx.exec(`UPDATE host SET accepting_root = ?`, opened.Identity())
			return err
		}))
		first(r)
		r.looks("after the assignments", true)
	})
	t.Run("a file from when the disk was missing", func(t *testing.T) {
		r := newRoots(t)
		r.is("mountpoint", file)
		time.Sleep(3 * coarseClock)
		others(r)
		r.is("mountpoint")
		r.looks("the folder below the disk", true)
		first(r)
		r.looks("the same after the assignments", true)
	})
}

// A host that has no workspace takes any root. One that it finds in its root while it decides
// about another is not lost for that.
func TestAWorkspaceIsFoundWhileAnotherRootIsDecidedOn(t *testing.T) {
	r := newRoots(t)
	must(t, r.s.Update(t.Context(), func(tx *Tx) error { return tx.HasFolders(nil, "") }))
	r.looks("the first root", false)
	known, err := r.s.Known(t.Context())
	must(t, err)
	r.is("second")
	r.once("read", func() { recorded(t)(r.s.Found(context.Background(), "alpha", known.Identity)) })
	r.looks("another, as a workspace is found in the first", true)
	r.is("first")
	r.looks("the first", false)
}
