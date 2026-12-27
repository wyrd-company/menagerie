package agentstore

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// of is an assignment of the name alpha to a workspace.
func of(id string) []agentprotocol.Assignment {
	a := assigned("alpha", "of-"+id)
	a.WorkspaceID = id
	return []agentprotocol.Assignment{a}
}

// A folder is a workspace from the moment something says which, and until it is gone. Then
// that workspace has ended, whatever names it later, and only a create makes a folder be it.
func TestAFolderIsOneWorkspace(t *testing.T) {
	type step struct {
		does string
		// assigned is the assignment that a step stores, and is what the folder is after it.
		assigned, is string
		gives        bool
	}
	for name, steps := range map[string][]step{
		"found, then assigned":                    {{does: "found"}, {does: "assigned", assigned: "one", is: "one", gives: true}},
		"assigned, then found":                    {{does: "assigned", assigned: "one"}, {does: "found", is: "one", gives: true}},
		"gone, and there again":                   {{does: "found"}, {does: "assigned", assigned: "one", is: "one", gives: true}, {does: "gone"}, {does: "found"}, {does: "assigned", assigned: "one"}, {does: "assigned", assigned: "two", is: "two", gives: true}},
		"gone before it was assigned":             {{does: "found"}, {does: "gone"}, {does: "assigned", assigned: "one"}, {does: "found", is: "one", gives: true}},
		"looked for in vain, and there later":     {{does: "assigned", assigned: "one"}, {does: "gone"}, {does: "found"}, {does: "assigned", assigned: "one"}},
		"made by its create, looked for before":   {{does: "assigned", assigned: "one"}, {does: "gone"}, {does: "found"}, {does: "made", assigned: "one", is: "one", gives: true}},
		"made by its create":                      {{does: "made", assigned: "one", is: "one"}, {does: "assigned", assigned: "one", is: "one", gives: true}},
		"another workspace by another controller": {{does: "found"}, {does: "assigned", assigned: "one", is: "one", gives: true}, {does: "assigned", assigned: "two", is: "two", gives: true}, {does: "assigned", assigned: "one", is: "two"}},
		"no longer assigned":                      {{does: "found"}, {does: "assigned", assigned: "one", is: "one", gives: true}, {does: "assigned", is: "one"}},
		"deleted":                                 {{does: "found"}, {does: "assigned", assigned: "one", is: "one", gives: true}, {does: "deleted"}, {does: "found"}, {does: "assigned", assigned: "one"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, ctx := open(t), t.Context()
			for i, step := range steps {
				h, err := s.Holding(ctx, "alpha")
				must(t, err)
				switch step.does {
				case "found":
					must(t, s.Found(ctx, "alpha"))
				case "gone":
					if recorded, err := s.Gone(ctx, "alpha", h.Folder); err != nil || !recorded {
						t.Fatalf("%d: %v, %v", i, recorded, err)
					}
				case "made":
					must(t, s.Made(ctx, "alpha", step.assigned))
				case "deleted":
					must(t, s.RemoveWorkspace(ctx, "alpha"))
				case "assigned":
					var document []agentprotocol.Assignment
					if step.assigned != "" {
						document = of(step.assigned)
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
	s, ctx := open(t), t.Context()
	revision := int64(4)
	must(t, s.Update(ctx, func(tx *Tx) error {
		return errors.Join(tx.HasFolder("alpha"), tx.Add(Workspace{Name: "alpha", Held: Held{Names: []Name{{Name: "alpha", Agent: "host-a", Current: true, BindingID: "b-1"}}, Keys: []Key{{"workspaces", "alpha"}}},
			Named: Named{Key: "workspaces/alpha", Values: map[string]string{"team": "crew"}}, AppliedRevision: &revision, Failure: &ApplyFailure{"binding-pending", "try again"}, SelectionRevision: 5, Declared: &Declared{Policies: []string{"ssh"}}}))
	}), s.Recording(ctx, "alpha", "job", "process"))
	before, err := s.Holding(ctx, "alpha")
	must(t, err)
	if recorded, err := s.Gone(ctx, "alpha", before.Folder); err != nil || !recorded {
		t.Fatal(recorded, err)
	}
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
	if recorded, err := s.Gone(ctx, "alpha", Folder{}); err != nil || !recorded || rows(t, s, `SELECT name FROM workspaces`) != 0 {
		t.Errorf("the workspace stays: %v, %v", recorded, err)
	}
}

// A look that began before a create made the folder does not say that it is gone.
func TestAFolderThatWasMadeSinceIsNotGone(t *testing.T) {
	s, ctx := open(t), t.Context()
	before, err := s.Holding(ctx, "alpha")
	must(t, err, s.Made(ctx, "alpha", "one"))
	if recorded, err := s.Gone(ctx, "alpha", before.Folder); err != nil || recorded {
		t.Errorf("recorded %v, %v", recorded, err)
	}
	if h, err := s.Holding(ctx, "alpha"); err != nil || h.Folder != (Folder{There: true, ID: "one"}) {
		t.Errorf("the folder is %+v, %v", h.Folder, err)
	}
}

// The root is the host's while it is the same folder, or has one of the host's workspaces.
// Another that is accepted is the root from then on.
func TestTheRootIsTheOneWithTheHostsWorkspaces(t *testing.T) {
	s, ctx := open(t), t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "root")
	folder := func(name string, workspaces ...string) {
		t.Helper()
		for _, w := range append(workspaces, "") {
			must(t, os.MkdirAll(filepath.Join(dir, name, w), 0o755))
		}
		_ = os.Remove(path)
		must(t, os.Symlink(name, path))
	}
	folder("first")
	root, err := workspace.NewRoot(path)
	must(t, err)
	refused := func(what string, want bool) {
		t.Helper()
		seen, err := s.See(ctx, root)
		if errors.As(err, new(*workspace.Unusable)) != want || !want && err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		known, err := s.Known(ctx)
		if err != nil || (known.Identity == seen.Identity) == want {
			t.Errorf("%s: known is %+v, %v", what, known, err)
		}
	}
	refused("the first root there is", false)
	folder("second")
	refused("another, while the host has no workspaces", false)
	must(t, s.Found(ctx, "alpha"), s.Found(ctx, "beta"))
	refused("the same, although its workspaces are gone", false)
	folder("mountpoint")
	refused("an empty one", true)
	folder("elsewhere", "gamma")
	refused("one with other workspaces", true)
	folder("rebooted", "beta", "gamma")
	refused("one with a workspace of the host", false)
	must(t, os.RemoveAll(filepath.Join(dir, "rebooted", "beta")))
	refused("the same without it", false)
	must(t, os.Remove(path), os.WriteFile(path, nil, 0o644))
	_, err = s.See(ctx, root)
	if !errors.As(err, new(*workspace.Unusable)) || !strings.HasPrefix(err.Error(), "read workspace root: ") {
		t.Errorf("one that is no folder: %v", err)
	}
	if known, err := s.Known(ctx); err != nil || !slices.Equal(known.Folders, []string{"alpha", "beta"}) {
		t.Errorf("known is %+v, %v", known, err)
	}
}
