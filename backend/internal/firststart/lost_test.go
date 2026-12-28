package firststart

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// These tests start Menagerie with one of its databases lost, and with a workspace root that
// is not the host's.

// lostRow is a row of the table of what a start finds and leaves.
type lostRow struct{ controller, agent, unfinished, thenController, thenAgent string }

func lostTable(t *testing.T) (rows []lostRow) {
	t.Helper()
	source, err := os.ReadFile("firststart.go")
	if err != nil {
		t.Fatal(err)
	}
	_, text, ok := strings.Cut(string(source), "//	menagerie.db  agent.db  agent.db.new  Then menagerie.db  And agent.db\n")
	text, _, _ = strings.Cut(text, "\n//\n")
	if !ok {
		t.Fatal("the package documentation has no table of what a start finds")
	}
	columns := regexp.MustCompile(` {2,}`)
	for _, line := range strings.Split(text, "\n") {
		c := columns.Split(strings.TrimPrefix(line, "//\t"), -1)
		if len(c) != 5 {
			t.Fatalf("the row %q has %d columns", line, len(c))
		}
		rows = append(rows, lostRow{c[0], c[1], c[2], c[3], c[4]})
	}
	return rows
}

// removes removes a database.
func (h *host) removes(path string) {
	h.t.Helper()
	for _, of := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(path + of); err != nil && !errors.Is(err, os.ErrNotExist) {
			h.t.Fatal(err)
		}
	}
}

// marks has a database of the agent hold a container name that no other has.
func (h *host) marks(path, name string) {
	h.t.Helper()
	db := open(h.t, path)
	defer db.Close()
	for _, change := range []string{`INSERT INTO workspaces (name) VALUES ('marked') ON CONFLICT DO NOTHING`, `INSERT INTO container_names (name, workspace) VALUES ('` + name + `', 'marked')`} {
		if _, err := db.Exec(change); err != nil {
			h.t.Fatal(err)
		}
	}
}

// TestAStartKeepsWhatIsNotLost has a start find each combination of the table, made from a
// database that 0.6.2 wrote, and one of a start that was killed before it had a schema.
func TestAStartKeepsWhatIsNotLost(t *testing.T) {
	covered := map[string]bool{}
	for _, row := range lostTable(t) {
		covered[strings.Join([]string{row.controller, row.agent, row.unfinished}, "/")] = true
		for _, missing := range []string{"is not there", "has no schema"} {
			if missing == "has no schema" && row.controller != "missing" && row.agent != "missing" {
				continue
			}
			t.Run(strings.Join([]string{row.controller, row.agent, row.unfinished, missing}, "/"), func(t *testing.T) {
				h := released(t, "0.6.2-states")
				original := before(t, h.controller())
				for key := range original {
					if name, ok := strings.CutPrefix(key, "workspace "); ok {
						h.folders(name)
					}
				}
				// Both databases of a start, from which the host is put together.
				made := released(t, "0.6.2-states")
				if err := made.started("").close(); err != nil {
					t.Fatal(err)
				}
				none := func(path string) {
					h.removes(path)
					if missing == "has no schema" {
						h.write(path, "")
					}
				}
				switch row.controller {
				case "missing":
					none(h.controller())
				case "divided":
					h.removes(h.controller())
					h.copy(made.controller(), h.controller())
				}
				if row.agent == "there" {
					h.copy(made.agent(), h.agent())
					h.marks(h.agent(), "in-agent.db")
				} else {
					none(h.agent())
				}
				unfinished := h.agent() + ".new"
				switch row.unfinished {
				case "whole":
					h.copy(made.agent(), unfinished)
					h.marks(unfinished, "in-agent.db.new")
				case "a part":
					part, err := agentstore.Open(unfinished)
					if err != nil {
						t.Fatal(err)
					}
					if err := part.Close(); err != nil {
						t.Fatal(err)
					}
				}

				d := h.started("")
				held, err := d.held.Held(t.Context(), "marked")
				if err != nil {
					t.Fatal(err)
				}
				var marked []string
				for _, n := range held.Names {
					marked = append(marked, n.Name)
				}
				if want := map[string][]string{"stays": {"in-agent.db"}, "is agent.db.new": {"in-agent.db.new"}}[row.thenAgent]; !slices.Equal(marked, want) {
					t.Errorf("agent.db is that of %q, and it %s", marked, row.thenAgent)
				}
				// The name waits for its removal, which neither a definition nor a container says.
				holds := slices.ContainsFunc(d.holds(t, "retiring").Names, func(n agentstore.Name) bool { return n.Name == "retiring-old" })
				if want := row.thenAgent != "is new"; holds != want {
					t.Errorf("the agent holds what only its database says: %v", holds)
				}
				var templates []store.Template
				if err := d.decided.Update(t.Context(), func(tx *store.Tx) error { templates, err = tx.Templates(); return err }); err != nil {
					t.Fatal(err)
				}
				if anew := len(templates) == 0; anew != (row.thenController == "is new") {
					t.Errorf("menagerie.db has %d templates, and it %s", len(templates), row.thenController)
				}
				if err := d.close(); err != nil {
					t.Fatal(err)
				}
				if row.thenController != "is new" {
					compare(t, only(after(t, h), "template", "repository", "settings", "policy", "workspace"), only(original, "template", "repository", "settings", "policy", "workspace"))
				}
				if row.thenAgent == "is its part" {
					compare(t, after(t, h), original)
				}
				_, err = os.Stat(h.agent() + ".replaced")
				if kept := err == nil; kept != (row.agent == "there" && row.thenAgent != "stays") {
					t.Errorf("the agent.db that was there is kept as another: %v", kept)
				}
				if _, err := os.Stat(unfinished); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("agent.db.new is left: %v", err)
				}
			})
		}
	}
	for _, controller := range []string{"missing", "undivided", "divided"} {
		for _, agent := range []string{"missing", "there"} {
			for _, unfinished := range []string{"missing", "a part", "whole"} {
				if key := strings.Join([]string{controller, agent, unfinished}, "/"); !covered[key] {
					t.Errorf("no row has %s", key)
				}
			}
		}
	}
}

// TestADamagedPartOfTheAgentStopsTheStart has a file that is no database be all there is of the
// agent's part. Beside a database that has not lost that part it is one that was not finished.
func TestADamagedPartOfTheAgentStopsTheStart(t *testing.T) {
	h := released(t, "0.6.2-states")
	want := before(t, h.controller())
	unfinished := h.agent() + ".new"
	h.write(unfinished, strings.Repeat("damaged", 1000))
	if err := h.started("").close(); err != nil {
		t.Fatal(err)
	}
	h.divided(want)

	h.removes(h.agent())
	h.write(unfinished, strings.Repeat("damaged", 1000))
	controller, damaged := h.read(h.controller()), h.read(unfinished)
	if _, err := h.start(""); !errors.Is(err, agentstore.ErrDamaged) {
		t.Errorf("the start came to %v", err)
	}
	if h.read(h.controller()) != controller || h.read(unfinished) != damaged {
		t.Error("the start changed a database")
	}
	if there, err := agentstore.Exists(h.agent()); err != nil || there {
		t.Errorf("the start made an agent.db, %v", err)
	}
}

// only are the facts of these kinds.
func only(f facts, kinds ...string) facts {
	out := facts{}
	for key, value := range f {
		if slices.ContainsFunc(kinds, func(kind string) bool { return strings.HasPrefix(key, kind+" ") }) {
			out[key] = value
		}
	}
	return out
}

// TestALostControllerDatabaseTakesTheConfiguredRepository has the configuration still name the
// repository of an earlier release: the workspaces back up to it again, and the selection of
// one that holds a name waits for its binding.
func TestALostControllerDatabaseTakesTheConfiguredRepository(t *testing.T) {
	h := newHost(t)
	h.repository = "https://git.example.test/backups.git"
	h.provisioned("alpha")
	h.folders("plain")
	if err := h.started(sampleAgent).close(); err != nil {
		t.Fatal(err)
	}
	h.removes(h.controller())
	for range 2 {
		d := h.started(sampleAgent)
		if err := d.decided.Update(t.Context(), func(tx *store.Tx) error {
			for name, imported := range map[string]bool{"alpha": false, "plain": true} {
				repository, ok, err := tx.WorkspaceBackupRepository(name)
				if err != nil || !ok || repository.URL != h.repository {
					t.Errorf("%s backs up to %+v, %v", name, repository, err)
				}
				if selection, err := tx.Selection(name); err != nil || selection.Imported != imported {
					t.Errorf("the selection of %s is %+v, %v", name, selection, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if held := d.holds(t, "alpha"); held.Current() != "container-alpha" {
			t.Errorf("alpha holds %+v", held)
		}
		if err := d.close(); err != nil {
			t.Fatal(err)
		}
	}
	h.logged("menagerie.db is missing")
}

// TestTheRootThatAStartReadsIsTheAgents has workspaces of which none has a repository. The start
// that takes them from the workspace root hands on which folder that is, because the agent
// could not know it by them. One that took nothing cannot, and an operator says it then.
func TestTheRootThatAStartReadsIsTheAgents(t *testing.T) {
	plain := func(h *host, names ...string) {
		for _, name := range names {
			if err := os.MkdirAll(h.folder(name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	taken := func(t *testing.T, h *host, is bool) {
		t.Helper()
		d := h.started(sampleAgent)
		if _, err := d.held.See(t.Context(), h.root); errors.As(err, new(*workspace.Unusable)) == is || is && err != nil {
			t.Errorf("the agent takes the root for its own: %v", err)
		}
		if err := d.close(); err != nil {
			t.Fatal(err)
		}
	}
	accept := func(h *host) {
		if err := os.WriteFile(filepath.Join(h.root.Path(), workspace.AcceptName), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("a new install", func(t *testing.T) {
		h := newHost(t)
		plain(h, "alpha", "beta")
		taken(t, h, true)
		taken(t, h, true)
		back := away(h)
		taken(t, h, false)
		back()
		taken(t, h, true)
	})
	t.Run("the agent's database is lost", func(t *testing.T) {
		h := newHost(t)
		plain(h, "alpha")
		taken(t, h, true)
		h.removeAgent()
		if _, err := h.start(sampleAgent); !errors.As(err, new(*workspace.Unusable)) || !strings.Contains(err.Error(), workspace.AcceptName) {
			t.Errorf("the start came to %v", err)
		}
		accept(h)
		taken(t, h, true)
	})
	t.Run("an upgrade with every import done", func(t *testing.T) {
		h := released(t, "0.6.2-states")
		for key := range before(t, h.controller()) {
			if name, ok := strings.CutPrefix(key, "workspace "); ok {
				plain(h, name)
			}
		}
		taken(t, h, false)
		accept(h)
		taken(t, h, true)
	})
}

// away puts an empty folder in the place of the workspace root, and returns what brings it back.
func away(h *host) (back func()) { h.t.Helper(); return replaced(h, false) }

// replaced is away, and with docker the folder has in it what Docker makes when it starts the
// containers of the workspaces again: a folder for each source of a bind mount, which is a
// workspace's or a .git in it.
func replaced(h *host, docker bool) (back func()) {
	h.t.Helper()
	root := h.root.Path()
	if err := errors.Join(os.Rename(root, root+".away"), os.Mkdir(root, 0o755)); err != nil {
		h.t.Fatal(err)
	}
	if docker {
		made, err := os.ReadDir(root + ".away")
		if err != nil || len(made) == 0 {
			h.t.Fatalf("no workspace has a container that Docker starts: %v", err)
		}
		for i, e := range made {
			if err := os.MkdirAll(filepath.Join(root, e.Name(), []string{".git", ""}[i%2]), 0o755); err != nil {
				h.t.Fatal(err)
			}
		}
	}
	return func() {
		h.t.Helper()
		if err := errors.Join(os.RemoveAll(root), os.Rename(root+".away", root)); err != nil {
			h.t.Fatal(err)
		}
	}
}

// TestTheRootCanGoAtEachStepOfAnImport has the workspace root go away each time that a first
// start asks something of its host, for good and until the next time. The start stops, unless
// it had read nothing meanwhile, and the next one imports all that it would have.
func TestTheRootCanGoAtEachStepOfAnImport(t *testing.T) {
	begin := func(t *testing.T) *host {
		h := newHost(t)
		h.repository = "https://git.example.test/backups.git"
		h.provisioned("alpha", "beta")
		h.folders("plain", "broken")
		h.unreadable = map[string]bool{h.folder("broken"): true}
		h.containers = map[string][]string{h.folder("broken"): {"container-broken"}}
		return h
	}
	whole := begin(t)
	if err := whole.started(sampleAgent).close(); err != nil {
		t.Fatal(err)
	}
	want := after(t, whole)
	if whole.asked < 8 {
		t.Fatalf("a start asks %d times", whole.asked)
	}
	for i := range whole.asked {
		for name, stays := range map[string]bool{"for good": true, "until the next": false} {
			t.Run(fmt.Sprintf("%d, %s", i, name), func(t *testing.T) {
				h := begin(t)
				var back func()
				h.at = func(at int) {
					if at == i {
						back = away(h)
					} else if at == i+1 && !stays {
						back()
						back = nil
					}
				}
				d, err := h.start(sampleAgent)
				h.at = nil
				if err == nil && !stays {
					// Nothing was read from the folders while they were away.
					if err := d.close(); err != nil {
						t.Fatal(err)
					}
					compare(t, after(t, h), want)
				} else if !errors.As(err, new(*workspace.Unusable)) {
					t.Errorf("the start came to %v", err)
				}
				if back != nil {
					back()
				}
				if err := h.started(sampleAgent).close(); err != nil {
					t.Fatal(err)
				}
				compare(t, after(t, h), want)
			})
		}
	}
}

// TestAStartWithoutTheHostsRootConcludesNothing starts with an empty folder in the place of the
// workspace root, and with one in which Docker has made the sources of bind mounts. A start that has to read the workspaces stops, and changes nothing. One that
// has not goes on, and the agent knows the folders by then. With the root back each is as it
// would have been.
func TestAStartWithoutTheHostsRootConcludesNothing(t *testing.T) {
	for name, docker := range map[string]bool{"an empty folder": false, "folders of Docker's": true} {
		t.Run(name, func(t *testing.T) { startsWithoutTheRoot(t, docker) })
	}
}

func startsWithoutTheRoot(t *testing.T, docker bool) {
	t.Run("0.6.2, with every import done", func(t *testing.T) {
		h := released(t, "0.6.2-states")
		want := before(t, h.controller())
		var names []string
		for key := range want {
			if name, ok := strings.CutPrefix(key, "workspace "); ok {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		h.folders(names...)
		back := replaced(h, docker)
		d := h.started("")
		if known, err := d.held.Known(t.Context()); err != nil || !slices.Equal(known.Folders, names) {
			t.Errorf("the agent knows the folders %v, %v", known.Folders, err)
		}
		if _, err := d.held.See(t.Context(), h.root); !errors.As(err, new(*workspace.Unusable)) {
			t.Errorf("the other folder is taken for the root: %v", err)
		}
		if err := d.close(); err != nil {
			t.Fatal(err)
		}
		h.divided(want)
		back()
		d = h.started("")
		if _, err := d.held.See(t.Context(), h.root); err != nil {
			t.Errorf("the root is not taken: %v", err)
		}
		if err := d.close(); err != nil {
			t.Fatal(err)
		}
		h.divided(want)
	})
	for name, change := range map[string]string{
		"an import of the earlier release that has not run": `DELETE FROM imports WHERE id = 5`,
		"the first of them": `DELETE FROM imports`,
	} {
		t.Run(name, func(t *testing.T) {
			h := released(t, "0.6.2-running")
			db := open(t, h.controller())
			if _, err := db.Exec(change); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			want := before(t, h.controller())
			for key := range want {
				if name, ok := strings.CutPrefix(key, "workspace "); ok {
					h.folders(name)
				}
			}
			back := replaced(h, docker)
			if _, err := h.start(""); !errors.As(err, new(*workspace.Unusable)) || !strings.Contains(err.Error(), "nothing was changed") {
				t.Errorf("the start came to %v", err)
			}
			compare(t, before(t, h.controller()), want)
			back()
			h.started("")
		})
	}
	t.Run("the agent's database is lost", func(t *testing.T) {
		h := newHost(t)
		h.provisioned("alpha")
		if err := h.started(sampleAgent).close(); err != nil {
			t.Fatal(err)
		}
		h.removeAgent()
		back := replaced(h, docker)
		if _, err := h.start(sampleAgent); !errors.As(err, new(*workspace.Unusable)) {
			t.Errorf("the start came to %v", err)
		}
		back()
		if held := h.started(sampleAgent).holds(t, "alpha"); held.Current() != "container-alpha" {
			t.Errorf("alpha holds %+v", held)
		}
	})
	t.Run("the controller's database is lost", func(t *testing.T) {
		h := newHost(t)
		h.repository = "https://git.example.test/backups.git"
		h.provisioned("alpha")
		if err := h.started(sampleAgent).close(); err != nil {
			t.Fatal(err)
		}
		h.removes(h.controller())
		back := replaced(h, docker)
		if _, err := h.start(sampleAgent); !errors.As(err, new(*workspace.Unusable)) {
			t.Errorf("the start came to %v", err)
		}
		back()
		d := h.started(sampleAgent)
		if _, ok, err := d.decided.WorkspaceBackupRepository(t.Context(), "alpha"); err != nil || !ok {
			t.Errorf("alpha has no backup repository: %v", err)
		}
	})
}

// TestAnAgentThatNobodyToldTakesNoRootForItsOwn starts an agent beside the controller's
// database, which says which workspaces the host has, also when there are none, and one
// alone, which has nobody to ask before its first assignments.
func TestAnAgentThatNobodyToldTakesNoRootForItsOwn(t *testing.T) {
	assigned := []agentprotocol.Assignment{{Workspace: "alpha", WorkspaceID: "first-alpha", Role: agentprotocol.RoleActive}}
	for name, c := range map[string]struct {
		alone, told bool
		again, lost bool
	}{
		"beside the controller":                    {told: true},
		"beside the controller, again":             {told: true, again: true},
		"beside the controller, its own data lost": {told: true, again: true, lost: true},
		"alone":        {alone: true},
		"alone, again": {alone: true, again: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, ctx := newHost(t), context.Background()
			open := func() *agentstore.Store {
				t.Helper()
				if !c.alone {
					d := h.started("")
					if err := d.decided.Close(); err != nil {
						t.Fatal(err)
					}
					return d.held
				}
				held, err := OpenAgent(ctx, h.options(""), nil)
				if err != nil {
					t.Fatal(err)
				}
				return held
			}
			held := open()
			if c.again {
				if err := held.Close(); err != nil {
					t.Fatal(err)
				}
				if c.lost {
					h.removes(h.agent())
				}
				held = open()
			}
			defer held.Close()
			if told, err := held.Told(ctx); err != nil || told != c.told {
				t.Fatalf("told: %t, %v", told, err)
			}
			if _, err := held.See(ctx, h.root); err != nil {
				t.Fatal(err)
			}
			if _, _, err := held.Assign(ctx, 1, assigned, "process"); err != nil {
				t.Fatal(err)
			}
			// The root is empty.
			_, err := held.See(ctx, h.root)
			if unusable := errors.As(err, new(*workspace.Unusable)); unusable == c.told {
				t.Errorf("after the first assignments the root is %v", err)
			}
			if told, err := held.Told(ctx); err != nil || !told {
				t.Errorf("the first assignments told: %t, %v", told, err)
			}
		})
	}
}
