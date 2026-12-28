package firststart

import (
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

	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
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
			was := h.files()
			held, err := h.agentAlone()
			if row[2] == "stops" {
				stops(t, h, was, err, "backup repositories", "both roles as before")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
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

// TestBothRolesStopOnceTheHostHasItsOwnAgent approves an agent for the host that was the
// process's own. A start with both roles would find each of its workspaces taken.
func TestBothRolesStopOnceTheHostHasItsOwnAgent(t *testing.T) {
	away := errors.New("Docker Engine does not answer")
	for name, c := range map[string]struct {
		// change is what happened to the host since.
		change func(h *host)
		says   []string
	}{
		"its data are there":                      {func(*host) {}, []string{"the host crane has an agent of its own", "the controller alone"}},
		"its data are there, and it is renamed":   {func(h *host) { h.docker.name = "heron" }, []string{"the host crane has an agent of its own"}},
		"its data are there, and Docker is away":  {func(h *host) { h.docker.err = away }, []string{"the host crane has an agent of its own"}},
		"its data went to its agent":              {func(h *host) { h.removeAgent() }, []string{"the host crane has an agent of its own", "the controller alone"}},
		"its data went to it, and Docker is away": {func(h *host) { h.removeAgent(); h.docker.err = away }, []string{"does not say whether this host is one of the approved ones", away.Error()}},
		"its data are damaged":                    {func(h *host) { h.removeAgent(); h.write(h.agent(), strings.Repeat("damaged", 1000)) }, []string{"the agent's data"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := both(t)
			h.split(h.approves("crane"))
			c.change(h)
			was := h.files()
			if _, err := h.start(""); err == nil || !all(err.Error(), c.says) {
				t.Errorf("the start came to %v, without %q", err, c.says)
			}
			compare(t, h.files(), was)
			// As the controller alone it goes on, and the host has its workspaces.
			h.split(func(hosts *controller.Controller, _ string) {
				all, _, err := hosts.Enrolled(t.Context())
				if err != nil || len(all) != 1 || all[0].Own || all[0].Key == "" || len(all[0].Workspaces) == 0 {
					t.Errorf("the hosts are %+v, %v", all, err)
				}
			})
		})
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
