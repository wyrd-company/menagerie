package firststart

import (
	"cmp"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/backuprepos"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// These tests start a process that has one of the roles, where it finds what a process with
// both left, and then one with both again. The cases are the rows of the package documentation.

// roleTable are the rows below this heading in the package documentation.
func roleTable(t *testing.T, heading string, columns int) (rows [][]string) {
	t.Helper()
	source, err := os.ReadFile("firststart.go")
	if err != nil {
		t.Fatal(err)
	}
	_, text, ok := strings.Cut(string(source), "//\t"+heading+"\n")
	text, _, _ = strings.Cut(text, "\n//\n")
	if !ok {
		t.Fatalf("the package documentation has no table %q", heading)
	}
	for _, line := range strings.Split(text, "\n") {
		row := regexp.MustCompile(` {2,}`).Split(strings.TrimPrefix(line, "//\t"), -1)
		if len(row) != columns {
			t.Fatalf("the row %q has %d columns", line, len(row))
		}
		rows = append(rows, row)
	}
	return rows
}

// files are those of the data folder with what they contain, without what SQLite keeps beside
// an open database.
func (h *host) files() facts {
	h.t.Helper()
	entries, err := os.ReadDir(h.state)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		h.t.Fatal(err)
	}
	out := facts{}
	for _, entry := range entries {
		if name := entry.Name(); !strings.HasSuffix(name, "-wal") && !strings.HasSuffix(name, "-shm") {
			out[name] = h.read(filepath.Join(h.state, name))
		}
	}
	return out
}

func (h *host) controllerAlone() (*store.Store, error) {
	return RunController(h.t.Context(), h.options(""))
}

func (h *host) agentAlone() (*agentstore.Store, error) {
	held, _, err := h.becomesAgent()
	return held, err
}

// becomesAgent starts an agent alone, with what it hands over.
func (h *host) becomesAgent() (*agentstore.Store, *agent.HandOver, error) {
	return RunAgent(h.t.Context(), h.options(""))
}

// both is a host whose data a process with both roles left.
func both(t *testing.T) *host {
	t.Helper()
	h := released(t, "0.6.2-states")
	for key := range before(t, h.controller()) {
		if name, ok := strings.CutPrefix(key, "workspace "); ok {
			h.folders(name)
		}
	}
	h.docker.name = "crane"
	d := h.started("")
	// The service names the host, at the controller and at the agent.
	if _, err := d.decided.NameOwnHost(t.Context(), "crane"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(d.held.SetName(t.Context(), "crane"), d.close()); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestARoleAloneStartsByWhatTheOtherLeft(t *testing.T) {
	rows := roleTable(t, "menagerie.db  The controller alone  An agent alone", 3)
	var finds []string
	for _, row := range rows {
		finds = append(finds, row[0])
		begin := func(t *testing.T) *host {
			switch row[0] {
			case "missing":
				h := both(t)
				h.removes(h.controller())
				return h
			case "undivided":
				return released(t, "0.6.2-states")
			}
			return both(t)
		}
		stops := func(t *testing.T, h *host, was facts, err error, says ...string) {
			t.Helper()
			if err == nil || !all(err.Error(), append(says, h.controller(), "nothing was changed")) {
				t.Errorf("the start came to %v", err)
			}
			compare(t, h.files(), was)
		}
		t.Run(row[0]+"/the controller alone", func(t *testing.T) {
			h := begin(t)
			was := h.files()
			decided, err := h.controllerAlone()
			if row[1] == "stops" {
				stops(t, h, was, err, "workspace-root", "earlier release")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer decided.Close()
			hosts, err := hostsIn(t.Context(), decided)
			if err != nil {
				t.Fatal(err)
			}
			if anew := len(hosts) == 0; anew != (row[1] == "makes a new one") {
				t.Errorf("the hosts are %+v, and it %s", hosts, row[1])
			}
			if row[1] == "goes on" {
				if len(hosts) != 1 || !hosts[0].Own || hosts[0].Name != "crane" {
					t.Errorf("the hosts are %+v", hosts)
				}
				h.logged("crane", "is away")
			}
			// What the agent held is as it was.
			left := h.files()
			delete(left, "menagerie.db")
			delete(was, "menagerie.db")
			compare(t, left, was)
		})
		t.Run(row[0]+"/an agent alone", func(t *testing.T) {
			h := begin(t)
			held, offer, err := h.becomesAgent()
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			if hands := offer != nil; hands != (row[2] == "hands it over") {
				t.Errorf("it hands something over: %t, and %s", hands, row[2])
			}
			if offer != nil {
				// What becomes of it is TestATakeoverCompletes.
				return
			}
			if name, err := held.Name(t.Context()); err != nil || name != "crane" {
				t.Errorf("the agent's data are of %q, %v", name, err)
			}
			if there, err := store.StageOf(h.controller()); err != nil || there != store.Missing {
				t.Errorf("the agent made a database of the controller: %v, %v", there, err)
			}
		})
	}
	if want := []string{"missing", "undivided", "divided"}; !slices.Equal(finds, want) {
		t.Errorf("the rows are of %q, not %q", finds, want)
	}
}

// A file of the controller that cannot be read is no file that is missing.
func TestADamagedControllerDatabaseStopsEachRole(t *testing.T) {
	h := newHost(t)
	h.write(h.controller(), strings.Repeat("damaged", 1000))
	was := h.files()
	if decided, err := h.controllerAlone(); err == nil {
		t.Errorf("the controller alone starts: %v", decided.Close())
	}
	if held, err := h.agentAlone(); err == nil {
		t.Errorf("an agent alone starts: %v", held.Close())
	}
	compare(t, h.files(), was)
}

func TestAnAgentAloneTakesTheDatabaseThatADivisionLeft(t *testing.T) {
	covered := map[string]bool{}
	for _, row := range roleTable(t, "agent.db  agent.db.new  Then agent.db", 3) {
		covered[row[0]+"/"+row[1]] = true
		t.Run(row[0]+"/"+row[1], func(t *testing.T) {
			h, made := newHost(t), both(t)
			if row[0] == "there" {
				h.copy(made.agent(), h.agent())
				h.marks(h.agent(), "in-agent.db")
			}
			unfinished := h.agent() + ".new"
			switch row[1] {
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
			case "damaged":
				h.write(unfinished, strings.Repeat("damaged", 1000))
			}
			was := h.files()
			held, err := h.agentAlone()
			if row[2] == "stops" {
				if !errors.Is(err, agentstore.ErrDamaged) {
					t.Errorf("the start came to %v", err)
				}
				compare(t, h.files(), was)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			marked, err := held.Held(t.Context(), "marked")
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, n := range marked.Names {
				names = append(names, n.Name)
			}
			if want := map[string][]string{"stays": {"in-agent.db"}, "is agent.db.new": {"in-agent.db.new"}}[row[2]]; !slices.Equal(names, want) {
				t.Errorf("agent.db is that of %q, and it %s", names, row[2])
			}
			left := h.files()
			if _, is := left["agent.db.new"]; is {
				t.Error("agent.db.new is left")
			}
			if _, kept := left["agent.db.replaced"]; kept != (row[0] == "there" && row[1] == "whole") {
				t.Errorf("the agent.db that was there is kept as another: %t", kept)
			}
			// The first assignments say which workspaces the host has, unless its data do.
			if told, err := held.Told(t.Context()); err != nil || told != (row[2] != "is new") {
				t.Errorf("the agent is told of its workspaces: %t, %v", told, err)
			}
		})
	}
	for _, agent := range []string{"missing", "there"} {
		for _, unfinished := range []string{"missing", "a part", "whole", "damaged"} {
			if !covered[agent+"/"+unfinished] {
				t.Errorf("no row has %s and %s", agent, unfinished)
			}
		}
	}
}

// split has the process be the controller alone, and does runs with it. address is where its
// agents dial.
func (h *host) split(does func(hosts *controller.Controller, address string)) {
	h.t.Helper()
	decided, err := h.controllerAlone()
	if err != nil {
		h.t.Fatal(err)
	}
	key, _, err := agentsession.LoadOrCreateKey(filepath.Join(h.t.(*testing.T).TempDir(), "key"))
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	hosts, err := controller.New(ctx, controller.Options{Version: "1.0.0", Data: decided, Alone: true, HostKey: key})
	if err != nil {
		h.t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		h.t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- hosts.Serve(listener) }()
	does(hosts, listener.Addr().String())
	stop()
	hosts.Wait()
	if err := errors.Join(<-served, decided.Close()); err != nil {
		h.t.Fatal(err)
	}
}

// approves has the host with the name get an agent of its own, whose key a manager approves.
func (h *host) approves(name string) func(*controller.Controller, string) {
	return func(hosts *controller.Controller, address string) {
		h.t.Helper()
		dial, err := agentsession.Enroll(agentsession.SSH{Address: address, HostKey: hosts.HostKey(), Name: name}, filepath.Join(h.t.(*testing.T).TempDir(), "key"), func(string, ...any) {})
		if err != nil {
			h.t.Fatal(err)
		}
		if _, err := dial.Dial(h.t.Context()); !errors.Is(err, agentsession.ErrNotApproved) {
			h.t.Fatalf("the agent gets %v", err)
		}
		if err := hosts.Approve(h.t.Context(), name, ssh.FingerprintSHA256(dial.Key.PublicKey())); err != nil {
			h.t.Fatal(err)
		}
	}
}

// TestBothRolesAgainAreAsBefore has the process be the controller alone for a while, in which
// nobody approves an agent for the host that was its own.
func TestBothRolesAgainAreAsBefore(t *testing.T) {
	for name, meanwhile := range map[string]func(h *host, hosts *controller.Controller, address string){
		"nothing happens":          func(*host, *controller.Controller, string) {},
		"another host is approved": func(h *host, hosts *controller.Controller, address string) { h.approves("heron")(hosts, address) },
		"it is to be removed": func(h *host, hosts *controller.Controller, _ string) {
			if err := hosts.RemoveHost(h.t.Context(), "crane"); !errors.As(err, new(*controller.HostInUseError)) || !strings.Contains(err.Error(), "has the workspaces") {
				h.t.Errorf("a host with workspaces is removed: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := both(t)
			was, ids := afterOn(t, h, "crane"), h.ids()
			h.split(func(hosts *controller.Controller, address string) { meanwhile(h, hosts, address) })
			d := h.started("")
			if has, err := d.decided.NameOwnHost(t.Context(), "crane"); err != nil || has != "crane" {
				t.Errorf("the host is %q, %v", has, err)
			}
			if err := d.close(); err != nil {
				t.Fatal(err)
			}
			compare(t, afterOn(t, h, "crane"), was)
			if got := h.ids(); got != ids {
				t.Errorf("the workspaces are others: %s, not %s", got, ids)
			}
		})
	}
}

// ids are those of the workspaces.
func (h *host) ids() (ids string) {
	h.t.Helper()
	db := open(h.t, h.controller())
	defer db.Close()
	if err := db.QueryRow(`SELECT group_concat(name || ' ' || id || ' ' || host, ', ' ORDER BY name) FROM workspaces`).Scan(&ids); err != nil {
		h.t.Fatal(err)
	}
	return ids
}

// refuses has a start with both roles stop with these texts and nothing changed.
func (h *host) refuses(says ...string) {
	h.t.Helper()
	was := h.files()
	if _, err := h.start(""); err == nil || !all(err.Error(), says) {
		h.t.Errorf("the start came to %v, without %q", err, says)
	}
	compare(h.t, h.files(), was)
}

// TestBothRolesStopOnceTheHostHasItsOwnAgent approves an agent for the host that was the
// process's own. A start with both roles would find each of its workspaces taken. The
// controller's data say which host it was, so nothing that happened to its name or to the
// agent's data since lets the start through.
func TestBothRolesStopOnceTheHostHasItsOwnAgent(t *testing.T) {
	away := errors.New("Docker Engine does not answer")
	for name, c := range map[string]struct {
		// before is what happened before the split, and change what did since.
		before, change func(h *host)
		called         string
	}{
		"its data are there":                      {},
		"its data are there, and it is renamed":   {change: func(h *host) { h.docker.name = "heron" }},
		"its data are there, and Docker is away":  {change: func(h *host) { h.docker.err = away }},
		"its data went to its agent":              {change: func(h *host) { h.removeAgent() }},
		"its data went to it, and it is renamed":  {change: func(h *host) { h.removeAgent(); h.docker.name = "heron" }},
		"its data went to it, and Docker is away": {change: func(h *host) { h.removeAgent(); h.docker.err = away }},
		"its data are damaged":                    {change: func(h *host) { h.removeAgent(); h.write(h.agent(), strings.Repeat("damaged", 1000)) }},
		"its agent got another key":               {change: func(h *host) { h.split(h.approves("crane")); h.removeAgent(); h.docker.name = "heron" }},
		// The service stopped between naming the host at the controller and in the agent's data.
		"it was being renamed": {before: func(h *host) {
			decided, err := store.Open(h.controller())
			if err != nil {
				h.t.Fatal(err)
			}
			if has, err := decided.NameOwnHost(h.t.Context(), "heron"); err != nil || has != "heron" {
				h.t.Fatalf("the host is %q, %v", has, err)
			}
			if err := decided.Close(); err != nil {
				h.t.Fatal(err)
			}
		}, called: "heron"},
	} {
		t.Run(name, func(t *testing.T) {
			h, called := both(t), cmp.Or(c.called, "crane")
			if c.before != nil {
				c.before(h)
			}
			h.split(h.approves(called))
			if c.change != nil {
				c.change(h)
			}
			h.refuses("the host "+called+" has an agent of its own", "the controller alone", "nothing was changed")
			// As the controller alone it goes on, and the host has its workspaces.
			h.split(func(hosts *controller.Controller, _ string) {
				all, _, err := hosts.Enrolled(t.Context())
				if err != nil || len(all) != 1 || all[0].Own || !all[0].WasOwn || all[0].Key == "" || len(all[0].Workspaces) == 0 {
					t.Errorf("the hosts are %+v, %v", all, err)
				}
			})
		})
	}
}

// TestBothRolesStopForAHostThatIsAnApprovedOne gives a process that was the controller alone from
// the first an agent, on a host that has one with an approved key already. Only the name says so.
func TestBothRolesStopForAHostThatIsAnApprovedOne(t *testing.T) {
	for name, c := range map[string]struct {
		change func(h *host)
		says   []string
	}{
		"Docker names it":       {func(*host) {}, []string{"the host crane has an agent of its own", "the controller alone"}},
		"the agent's data do":   {func(h *host) { h.names("crane"); h.docker.name = "heron" }, []string{"the host crane has an agent of its own"}},
		"Docker is away":        {func(h *host) { h.docker.err = errors.New("no answer") }, []string{"does not say whether this host is one of the approved ones", "no answer"}},
		"its data are damaged":  {func(h *host) { h.write(h.agent(), strings.Repeat("damaged", 1000)) }, []string{"the agent's data"}},
		"it is none of them":    {func(h *host) { h.docker.name = "heron" }, nil},
		"nor by its own data":   {func(h *host) { h.names("heron") }, nil},
		"its data have no name": {func(h *host) { h.names("") }, []string{"the host crane has an agent of its own"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.docker.name = "crane"
			h.split(h.approves("crane"))
			c.change(h)
			if c.says == nil {
				h.started("")
				return
			}
			h.refuses(c.says...)
		})
	}
}

// names has the agent's data call the host so.
func (h *host) names(name string) {
	h.t.Helper()
	held, err := agentstore.Open(h.agent())
	if err != nil {
		h.t.Fatal(err)
	}
	if name != "" {
		err = held.SetName(h.t.Context(), name)
	}
	if err := errors.Join(err, held.Close()); err != nil {
		h.t.Fatal(err)
	}
}

// TestAControllerThatGetsAnAgentTakesNothingOver has a process be the controller alone from the
// first, enroll another host, and then get an agent, with the configuration that a single host of
// an earlier release had. What the other host has stays as managers and its agent decided it,
// whatever that host and its workspaces are called.
func TestAControllerThatGetsAnAgentTakesNothingOver(t *testing.T) {
	for _, other := range []string{"heron", store.LocalHost} {
		t.Run("beside "+other, func(t *testing.T) {
			h := newHost(t)
			h.docker.name, h.repository = "crane", "https://git.example.test/backups.git"
			// The same name on both hosts, with a container name bound on this one.
			h.provisioned("alpha")
			h.containers[h.folder("alpha")] = []string{"container-alpha"}
			h.folders("beta")
			h.split(h.approves(other))
			decided, err := h.controllerAlone()
			if err != nil {
				t.Fatal(err)
			}
			if err := decided.Update(t.Context(), func(tx *store.Tx) error {
				return errors.Join(tx.AddWorkspace("alpha", other), tx.AddWorkspace("gamma", other))
			}); err != nil {
				t.Fatal(err)
			}
			if err := decided.Close(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				d := h.started(sampleAgent)
				if has, err := d.decided.NameOwnHost(t.Context(), "crane"); err != nil || has != "crane" {
					t.Errorf("the host is %q, %v", has, err)
				}
				if err := d.decided.Update(t.Context(), func(tx *store.Tx) error {
					if repositories, err := tx.BackupRepositories(); err != nil || len(repositories) != 0 {
						t.Errorf("the repositories are %+v, %v", repositories, err)
					}
					for _, name := range []string{"alpha", "gamma"} {
						if on, err := tx.Host(name); err != nil || on != other {
							t.Errorf("%s is on %q, %v", name, on, err)
						}
						if _, has, err := tx.WorkspaceBackupRepository(name); err != nil || has {
							t.Errorf("%s has got a backup repository: %t, %v", name, has, err)
						}
						if selection, err := tx.Selection(name); err != nil || !selection.Imported {
							t.Errorf("the selection of %s is %+v, %v", name, selection, err)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := d.close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// TestAnImportThatBothRolesLeftOpenStays stops a start with both roles after it had made a new
// database of the controller, and before the import. The controller alone does not take the import
// for done, and the next start with both roles runs it.
func TestAnImportThatBothRolesLeftOpenStays(t *testing.T) {
	h := newHost(t)
	h.docker.name, h.repository = "crane", "https://git.example.test/backups.git"
	h.folders("alpha")
	if err := h.started("").close(); err != nil {
		t.Fatal(err)
	}
	h.removes(h.controller())
	made, err := store.Open(h.controller())
	if err != nil {
		t.Fatal(err)
	}
	if err := made.Close(); err != nil {
		t.Fatal(err)
	}
	decided, err := h.controllerAlone()
	if err != nil {
		t.Fatal(err)
	}
	if lacks, err := decided.Lacks(t.Context(), backuprepos.ImportID); err != nil || !lacks {
		t.Errorf("the import is open: %t, %v", lacks, err)
	}
	if err := decided.Close(); err != nil {
		t.Fatal(err)
	}
	d := h.started("")
	if repository, has, err := d.decided.WorkspaceBackupRepository(t.Context(), "alpha"); err != nil || !has || repository.URL != h.repository {
		t.Errorf("alpha backs up to %+v, %v", repository, err)
	}
}

// Once the host was removed, or when the process never had an agent, nothing is taken from it.
func TestBothRolesGoOnWithoutSuchAHost(t *testing.T) {
	t.Run("it was removed", func(t *testing.T) {
		h := newHost(t)
		h.docker.name = "crane"
		d := h.started("")
		if _, err := d.decided.NameOwnHost(t.Context(), "crane"); err != nil {
			t.Fatal(err)
		}
		if err := d.close(); err != nil {
			t.Fatal(err)
		}
		h.split(func(hosts *controller.Controller, address string) {
			h.approves("crane")(hosts, address)
			if err := hosts.RemoveHost(t.Context(), "crane"); err != nil {
				t.Fatal(err)
			}
		})
		h.started("")
	})
	t.Run("it was removed as the own one", func(t *testing.T) {
		h := newHost(t)
		d := h.started("")
		if _, err := d.decided.NameOwnHost(t.Context(), "crane"); err != nil {
			t.Fatal(err)
		}
		if err := d.close(); err != nil {
			t.Fatal(err)
		}
		h.split(func(hosts *controller.Controller, _ string) {
			all, _, err := hosts.Enrolled(t.Context())
			if err != nil || len(all) != 1 || !all[0].Own {
				t.Fatalf("the hosts are %+v, %v", all, err)
			}
			if err := hosts.RemoveHost(t.Context(), all[0].Name); err != nil {
				t.Fatal(err)
			}
		})
		h.started("")
	})
	t.Run("another host is approved", func(t *testing.T) {
		h := newHost(t)
		h.docker.name = "crane"
		h.split(h.approves("heron"))
		h.started("")
	})
}
