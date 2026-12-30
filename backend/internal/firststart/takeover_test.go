package firststart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// These tests make an install of the last release the agent of another controller. The agent is a
// process of its own, which is killed at each step of the package documentation, and dials over
// SSH. The controller runs in the test, on data that outlive it.

// called is the name of the host at its new controller.
const called = "heron"

// joining is what the process of an agent needs to know.
type joining struct {
	Controller, Agent, Root string
	Records                 Records
	Dial                    struct{ Address, HostKey, Key, Name string }
	// KillAt is the step at which it is killed.
	KillAt string
}

const joiningEnv = "MENAGERIE_TEST_JOINING"

// joins runs an agent until it is killed.
func joins(raw string) error {
	var j joining
	if err := json.Unmarshal([]byte(raw), &j); err != nil {
		return err
	}
	root, err := workspace.NewRoot(j.Root)
	if err != nil {
		return err
	}
	ctx, logf := context.Background(), func(format string, args ...any) { fmt.Printf(format+"\n", args...) }
	held, offer, err := RunAgent(ctx, Options{Controller: j.Controller, Agent: j.Agent, Workspaces: root, Runtime: &host{root: root}, Records: j.Records, Logf: logf,
		reached: func(step string) error {
			if step == j.KillAt {
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
				select {}
			}
			return nil
		}})
	if err != nil {
		return err
	}
	dial, err := agentsession.Enroll(agentsession.SSH{Address: j.Dial.Address, HostKey: j.Dial.HostKey, Name: j.Dial.Name}, j.Dial.Key, logf)
	if err != nil {
		return err
	}
	fmt.Println("hands something over:", offer != nil)
	agent.New(ctx, agent.Options{Data: held, HandOver: offer, HostRequests: agent.HostRequests{Root: root, Status: stopped{}, Credentials: apps{}}, Jobs: jobs.NewManager(ctx, jobs.Options{}),
		Host: func() agentprotocol.Host {
			return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "amd64", WorkspaceRoot: root.Path()}
		}, Logf: logf}).Run(ctx, dial.Dial)
	return nil
}

type stopped struct{}

func (stopped) Status(context.Context, string) (devcontainer.Status, error) {
	return devcontainer.Status{State: devcontainer.StateNoContainer}, nil
}

// apps are the credentials of the host.
type apps struct{}

func (apps) AppChoices() []gitcreds.App                   { return []gitcreds.App{{Name: "sample-org"}} }
func (apps) Keys(context.Context) ([]gitcreds.Key, error) { return nil, nil }

// process is an agent that runs.
type process struct {
	command *exec.Cmd
	mu      sync.Mutex
	said    strings.Builder
	ended   chan struct{}
}

func (p *process) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.said.Write(b)
}

func (p *process) says() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.said.String()
}

// kill ends it as a power cut does.
func (p *process) kill() {
	_ = p.command.Process.Kill()
	<-p.ended
}

// joins starts the process of the host's agent, which is killed at a step, or by the test.
func (h *host) joins(to *elsewhere, killAt string) *process {
	h.t.Helper()
	j := joining{Controller: h.controller(), Agent: h.agent(), Root: h.root.Path(), Records: h.records, KillAt: killAt}
	j.Dial.Address, j.Dial.HostKey, j.Dial.Key, j.Dial.Name = to.wire.address(), to.fingerprint, filepath.Join(h.state, "agent-key"), to.name
	raw, err := json.Marshal(j)
	if err != nil {
		h.t.Fatal(err)
	}
	p := &process{command: exec.Command(os.Args[0]), ended: make(chan struct{})}
	p.command.Env = append(os.Environ(), joiningEnv+"="+string(raw))
	p.command.Stdout, p.command.Stderr = p, p
	if err := p.command.Start(); err != nil {
		h.t.Fatal(err)
	}
	go func() { _ = p.command.Wait(); close(p.ended) }()
	h.t.(*testing.T).Cleanup(func() {
		p.kill()
		if h.t.Failed() {
			h.t.Logf("an agent that was to be killed at %q said:\n%s", killAt, p.says())
		}
	})
	return p
}

// killed waits until a process was killed at its step.
func (p *process) killed(t *testing.T) {
	t.Helper()
	select {
	case <-p.ended:
	case <-time.After(30 * time.Second):
		t.Fatalf("the agent does not come to its step:\n%s", p.says())
	}
	if status := p.command.ProcessState.Sys().(syscall.WaitStatus); status.Signal() != syscall.SIGKILL {
		t.Fatalf("the agent ended with %v:\n%s", p.command.ProcessState, p.says())
	}
}

// elsewhere is the controller of the install that becomes an agent.
type elsewhere struct {
	*testing.T
	dir string
	// name is what the install calls itself there.
	name        string
	wire        *wire
	fingerprint string
	decided     *store.Store
	hosts       *controller.Controller
	stops       func()
	// always is checked each time that the test looks whether something has happened, nil for
	// nothing.
	always func()
}

func newElsewhere(t *testing.T) *elsewhere {
	t.Helper()
	return elsewhereIn(t, t.TempDir(), called)
}

// elsewhereIn is a controller on the data in a folder.
func elsewhereIn(t *testing.T, dir, name string) *elsewhere {
	t.Helper()
	e := &elsewhere{T: t, dir: dir, name: name, wire: newWire(t)}
	e.starts()
	t.Cleanup(func() { e.stops() })
	return e
}

func (e *elsewhere) path() string { return filepath.Join(e.dir, "menagerie.db") }

// starts starts the controller on the data that it has.
func (e *elsewhere) starts() {
	e.Helper()
	decided, err := RunController(e.Context(), Options{Controller: e.path(), Agent: filepath.Join(e.dir, "agent.db"), Logf: e.Logf})
	if err != nil {
		e.Fatal(err)
	}
	key, _, err := agentsession.LoadOrCreateKey(filepath.Join(e.dir, "controller-key"))
	if err != nil {
		e.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	hosts, err := controller.New(ctx, controller.Options{Version: "1.0.0", Data: decided, Alone: true, HostKey: key, Logf: func(format string, args ...any) {
		if !strings.Contains(format, "is connected") {
			e.Logf("the controller: "+format, args...)
		}
	}})
	if err != nil {
		e.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		e.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- hosts.Serve(listener) }()
	e.wire.to(listener.Addr().String())
	e.decided, e.hosts, e.fingerprint = decided, hosts, hosts.HostKey()
	e.stops = sync.OnceFunc(func() {
		stop()
		hosts.Wait()
		if err := errors.Join(<-served, decided.Close()); err != nil {
			e.Error(err)
		}
	})
}

func (e *elsewhere) eventually(what string, is func() bool) {
	e.Helper()
	for deadline := time.Now().Add(20 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
		if e.always != nil {
			e.always()
		}
		if time.Now().After(deadline) {
			e.Fatalf("this has not happened: %s", what)
		}
	}
}

// reportsOnceSettled says at each look that a host whose last report is later than its takeover has
// stored the answer: no process of it begins a commit of a taken name from then on, and those of an
// earlier process have ended with it.
func (e *elsewhere) reportsOnceSettled(h *host) {
	e.always = func() {
		for _, is := range e.enrolled() {
			if t := is.Takeover; t != nil && t.Report != nil && is.ReportedAt.After(t.At) && strings.HasSuffix(h.finds(), ", an open offer") {
				e.Errorf("the host has reported at %s, after the takeover at %s, and has not stored the answer", is.ReportedAt, t.At)
			}
		}
	}
}

// approves approves the key with which the install waits.
func (e *elsewhere) approves() {
	e.Helper()
	var key string
	e.eventually("the key of the install is pending", func() bool {
		_, pending, err := e.hosts.Enrolled(e.Context())
		if err != nil {
			e.Fatal(err)
		}
		if len(pending) == 1 {
			key = pending[0].Fingerprint
		}
		return key != ""
	})
	if err := e.hosts.Approve(e.Context(), e.name, key); err != nil {
		e.Fatal(err)
	}
}

// has gives another host of the controller a workspace.
func (e *elsewhere) has(host string, workspaces ...string) {
	e.Helper()
	if err := e.decided.AddHost(e.Context(), host); err != nil {
		e.Fatal(err)
	}
	if err := e.decided.Update(e.Context(), func(tx *store.Tx) error {
		for _, name := range workspaces {
			if err := tx.AddWorkspace(name, host); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		e.Fatal(err)
	}
}

// takeover is what the controller shows of the offer of the install, nil for nothing.
func (e *elsewhere) takeover() *controller.HostTakeover {
	e.Helper()
	hosts, _, err := e.hosts.Enrolled(e.Context())
	if err != nil {
		e.Fatal(err)
	}
	for _, h := range hosts {
		if h.Name == e.name {
			return h.Takeover
		}
	}
	return nil
}

func (e *elsewhere) settled() bool { t := e.takeover(); return t != nil && t.Report != nil }
func (e *elsewhere) waits() bool   { t := e.takeover(); return t != nil && t.Report == nil }

// wire is the network between the agent and the controller.
type wire struct {
	listener net.Listener
	mu       sync.Mutex
	target   string
	deaf     bool
	open     map[net.Conn]bool
}

func newWire(t *testing.T) *wire {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w := &wire{listener: listener, open: map[net.Conn]bool{}}
	t.Cleanup(func() { _ = listener.Close(); w.cut() })
	go func() {
		for {
			from, err := listener.Accept()
			if err != nil {
				return
			}
			go w.carry(from)
		}
	}()
	return w
}

func (w *wire) address() string { return w.listener.Addr().String() }

func (w *wire) to(target string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.target = target
}

func (w *wire) carry(from net.Conn) {
	defer from.Close()
	w.mu.Lock()
	target := w.target
	w.mu.Unlock()
	to, err := net.Dial("tcp", target)
	if err != nil {
		return
	}
	defer to.Close()
	w.mu.Lock()
	w.open[from], w.open[to] = true, true
	w.mu.Unlock()
	go func() { _, _ = io.Copy(to, from); _ = to.Close() }()
	buffer := make([]byte, 32<<10)
	for {
		n, err := to.Read(buffer)
		w.mu.Lock()
		deaf := w.deaf
		w.mu.Unlock()
		if !deaf && n > 0 {
			_, _ = from.Write(buffer[:n])
		}
		if err != nil {
			break
		}
	}
	w.mu.Lock()
	delete(w.open, from)
	delete(w.open, to)
	w.mu.Unlock()
}

// deafens has the agent hear nothing more, while the controller still hears it. hears ends that
// with the connection.
func (w *wire) deafens() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deaf = true
}

func (w *wire) hears() {
	w.cut()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deaf = false
}

func (w *wire) cut() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for c := range w.open {
		_ = c.Close()
	}
}

// install is a host with an install of the last release, the folders of its workspaces included.
// The folder of the create that had not finished is there: somebody made it.
func install(t *testing.T) *host {
	t.Helper()
	h := released(t, "0.6.2-states")
	h.folders("bound", "failed", "retiring", "removing", "unbacked", "legacy", "creating")
	return h
}

// brought are the facts of a database of 0.6.2 that a controller without anything has once the
// install is its agent, but for those of the names in left.
func brought(t testing.TB, was facts, left ...string) facts {
	t.Helper()
	out := facts{}
	for key, value := range was {
		kind, of, _ := strings.Cut(key, " ")
		of, _, _ = strings.Cut(of, " ")
		switch {
		case slices.Contains([]string{"workspace", "policy", "named"}, kind) && slices.Contains(left, of):
		case slices.Contains([]string{"workspace", "policy", "named", "settings"}, kind):
			out[key] = value
		}
	}
	return out
}

// has reads the same facts of the controller's data, and those of its registrations.
func (e *elsewhere) facts() facts {
	e.Helper()
	db, f := open(e, e.path()), facts{}
	defer db.Close()
	for of, query := range map[string]string{"settings": settings, "policy": `SELECT workspace || ' ' || policy, 'selected' FROM workspace_policies WHERE workspace IN (SELECT name FROM workspaces WHERE ` + handedOverRows + `)`,
		"workspace": `SELECT name, creating, coalesce(template, '-'), coalesce(backup_repository, '-'), coalesce(applied_version, '-'), coalesce(applied_commit, '-'), selection_revision, selection_imported FROM workspaces WHERE ` + handedOverRows,
		"named":     `SELECT name, policy_values, coalesce(xolotl_key, '-') FROM workspaces WHERE ` + handedOverRows,
	} {
		f.query(e, db, of, query)
	}
	return f
}

const (
	// handedOverRows are the workspaces of the host but for the folder that it did not hand over.
	handedOverRows   = `host = '` + called + `' AND name != 'creating'`
	broughtTemplates = `SELECT id, name, address, source, coalesce(runner_image, '-'), current_version, current_tag, coalesce(current_commit, '-'), coalesce(credential_app, '-'), coalesce(credential_key, '-') FROM templates`
	broughtBackups   = `SELECT id, name, url, coalesce(credential_app, '-'), coalesce(credential_key, '-') FROM backup_repositories WHERE removed_at IS NULL`
)

// ids are those of the workspaces of the host at its controller, and of the folders at the agent.
func ids(t testing.TB, path, query string) facts {
	t.Helper()
	db, f := open(t, path), facts{}
	defer db.Close()
	f.query(t, db, "id", query)
	return f
}

// joined checks that the install is the controller's, with all that it had and each thing once,
// that the agent holds what the install held, and that nothing is left to do.
func (e *elsewhere) joined(h *host, was facts, report store.TakeoverReport, taken ...string) {
	e.Helper()
	left := append([]string{"creating"}, taken...)
	expected := brought(e, was, left...)
	settings := len(taken) == 0
	if !settings {
		// The other host has a workspace here, so the settings of the install are not taken. The
		// selection of legacy is what its binding has, which no agent here reads.
		expected["settings 1"] = `{"required":[],"groups":[],"revision":0}1`
		delete(expected, "policy legacy workspace")
	}
	compare(e, e.facts(), expected)
	original := install(e.T)
	for of, query := range map[string]string{"template": broughtTemplates, "repository": broughtBackups} {
		got, want := facts{}, facts{}
		for path, into := range map[string]facts{e.path(): got, original.controller(): want} {
			db := open(e, path)
			into.query(e, db, of, query)
			_ = db.Close()
		}
		compare(e, got, want)
	}
	want := []string{"bound", "failed", "legacy", "no-folder", "removing", "retiring", "unbacked"}
	want = slices.DeleteFunc(want, func(name string) bool { return slices.Contains(taken, name) })
	if !slices.Equal(report.Workspaces, want) || !slices.Equal(report.Unfinished, []string{"creating"}) || !slices.Equal(report.Templates, []string{"Imported", "Kit"}) ||
		!slices.Equal(report.BackupRepositories, []string{"Backups", "Other"}) || report.PolicySettings != settings || len(report.Replaced) != 0 || (len(report.Kept) == 0) != settings {
		e.Errorf("the report is %+v, with %+v kept", report, report.Kept)
	}
	// The host knows each folder as the workspace that the controller has.
	folders := ids(e, h.agent(), `SELECT name, coalesce(workspace_id, '-') FROM folders`)
	for key, id := range ids(e, e.path(), `SELECT name, id FROM workspaces WHERE `+handedOverRows) {
		if has, there := folders[key]; there != (key != "id no-folder") || there && has != id {
			e.Errorf("%s is %s at the controller and %s on its host", key, id, has)
		}
	}
	assigned := ids(e, h.agent(), `SELECT workspace, workspace_id FROM assignments`)
	for _, name := range taken {
		if _, is := folders["id "+name]; !is {
			e.Errorf("the folder of %s is gone", name)
		}
		if id, is := assigned["id "+name]; is {
			e.Errorf("the host still works on %s, which it has as %s", name, id)
		}
	}
	if is := e.enrolled(); len(is) != 1 || !slices.Equal(is[0].NamesTaken, taken) {
		e.Errorf("the hosts are %+v, whose names %v are taken", is, taken)
	}

	held := facts{}
	db := open(e, h.agent())
	held.query(e, db, "container name", names)
	held.query(e, db, "key", keys)
	var offer *string
	var settled bool
	if err := db.QueryRow(`SELECT offer, offer_settled FROM host`).Scan(&offer, &settled); err != nil || offer != nil || settled {
		e.Errorf("the agent still has an offer: %v, %t, %v", offer, settled, err)
	}
	_ = db.Close()
	holds := maps.Clone(was)
	maps.DeleteFunc(holds, func(key, _ string) bool {
		return !strings.HasPrefix(key, "container name ") && !strings.HasPrefix(key, "key ")
	})
	compare(e, held, holds)
	for path, there := range map[string]bool{h.controller(): false, h.controller() + ".taken-over": true, h.controller() + ".before-split": true, h.controller() + ".taken-over-2": false} {
		if _, err := os.Stat(path); (err == nil) != there {
			e.Errorf("%s is there: %t", path, err == nil)
		}
	}
	for path, version := range map[string]int{h.controller() + ".taken-over": store.SchemaVersion, h.controller() + ".before-split": 8} {
		if v := versionOf(e, path); v != version {
			e.Errorf("%s has schema version %d", path, v)
		}
	}
}

func versionOf(t testing.TB, path string) int { return version(t, path) }

// isHandedOver says that a start finds nothing left to do. It looks into the database of the
// controller only once that is gone: SQLite fails for whoever opens one as the agent renames it.
func (h *host) isHandedOver() bool {
	h.t.Helper()
	_, err := os.Stat(h.controller())
	return errors.Is(err, os.ErrNotExist) && h.finds() == "missing, no offer"
}

// is what a start of the agent finds, in the words of the package documentation.
func (h *host) finds() string {
	h.t.Helper()
	stage, err := store.StageOf(h.controller())
	if err != nil {
		h.t.Fatal(err)
	}
	database := map[store.Stage]string{store.Missing: "missing", store.NotDivided: "undivided", store.IsDivided: "divided"}[stage]
	if there, err := agentstore.Exists(h.agent()); err != nil {
		h.t.Fatal(err)
	} else if !there {
		return database + ", no offer"
	}
	db := open(h.t, h.agent())
	defer db.Close()
	var offer string
	var settled bool
	if err := db.QueryRow(`SELECT coalesce(offer, ''), offer_settled FROM host`).Scan(&offer, &settled); err != nil {
		h.t.Fatal(err)
	}
	switch {
	case offer == "":
		return database + ", no offer"
	case settled:
		return database + ", a settled offer"
	}
	return database + ", an open offer"
}

// TestATakeoverStoppedAtAnyStepCompletes kills the agent at each step of a takeover, stops the
// controller at each of its, and loses the answer. Each next start goes on, and in the end the
// controller has all of the install once. Meanwhile a report of the host says that it has the answer.
// The cases are the rows of the package documentation.
func TestATakeoverStoppedAtAnyStepCompletes(t *testing.T) {
	was := before(t, install(t).controller())
	kill := func(step string) func(*testing.T, *host, *elsewhere) {
		return func(t *testing.T, h *host, e *elsewhere) {
			p := h.joins(e, step)
			if step == stepSettled || step == stepPutAway || step == stepHandedOver {
				e.approves()
			}
			p.killed(t)
		}
	}
	// waiting has the offer wait at the controller, because another host has the name of one of its
	// workspaces, and then does something.
	waiting := func(then func(t *testing.T, h *host, e *elsewhere, p *process)) func(*testing.T, *host, *elsewhere) {
		return func(t *testing.T, h *host, e *elsewhere) {
			e.has("other", "bound")
			p := h.joins(e, "")
			e.approves()
			e.eventually("the offer waits", e.waits)
			then(t, h, e, p)
		}
	}
	confirms := func(e *elsewhere) {
		e.Helper()
		if err := e.hosts.ConfirmTakeover(e.Context(), called, e.takeover().Offer, []string{"bound"}); err != nil {
			e.Fatal(err)
		}
	}
	// lost has the controller take the offer, and nothing of its answer arrive.
	lost := waiting(func(_ *testing.T, _ *host, e *elsewhere, p *process) {
		e.wire.deafens()
		confirms(e)
		e.eventually("the offer is taken", e.settled)
		p.kill()
		e.wire.hears()
	})
	stops := map[string]map[string]func(t *testing.T, h *host, e *elsewhere){
		"before an ID is stored": {
			stepCopied: kill(stepCopied), stepImported: kill(stepImported), stepWritten: kill(stepWritten), stepDivided: kill(stepDivided), stepInPlace: kill(stepInPlace),
		},
		"with the offer open": {
			"before it is made": kill(stepOffered),
			"before the approval": func(t *testing.T, h *host, e *elsewhere) {
				p := h.joins(e, "")
				e.eventually("it is pending", e.pends)
				p.kill()
			},
			"while it waits":         waiting(func(_ *testing.T, _ *host, _ *elsewhere, p *process) { p.kill() }),
			"while it is confirmed":  waiting(func(_ *testing.T, _ *host, e *elsewhere, p *process) { p.kill(); confirms(e) }),
			"its answer is lost":     lost,
			"and the controller too": func(t *testing.T, h *host, e *elsewhere) { lost(t, h, e); e.stops(); e.starts() },
		},
		"after the answer is stored":     {stepSettled: kill(stepSettled)},
		"after menagerie.db is put away": {stepPutAway: kill(stepPutAway)},
		"after the last step":            {stepHandedOver: kill(stepHandedOver)},
	}
	rows := roleTable(t, "The process stops               The next start finds       and", 3)
	for _, row := range rows {
		cases := stops[row[0]]
		if len(cases) == 0 {
			t.Errorf("no case stops %s", row[0])
		}
		delete(stops, row[0])
		for name, stop := range cases {
			t.Run(row[0]+"/"+name, func(t *testing.T) {
				t.Parallel()
				h, e := install(t), newElsewhere(t)
				e.reportsOnceSettled(h)
				stop(t, h, e)
				found := h.finds()
				if inDivision := slices.Contains([]string{stepCopied, stepImported, stepWritten}, name); inDivision && found == "undivided, no offer" {
					found = "divided, no offer" // The division is done anew first.
				}
				if found != row[1] {
					t.Errorf("a start finds %s, not %s", found, row[1])
				}
				var before *controller.HostTakeover
				if e.settled() {
					before = e.takeover()
				}
				next := h.joins(e, "")
				if before == nil && e.takeover() == nil && len(e.enrolled()) == 0 {
					e.approves()
				}
				var taken []string
				if e.of("bound") == "other" {
					taken = []string{"bound"}
					if !e.settled() && name != "while it is confirmed" {
						e.eventually("the offer waits", e.waits)
						confirms(e)
					}
				}
				e.eventually("the offer is settled", e.settled)
				e.awaitInventory()
				e.eventually("nothing is left to do", h.isHandedOver)
				now := e.takeover()
				if before != nil && (now.Offer != before.Offer || !now.At.Equal(before.At)) {
					t.Errorf("it was taken twice: %+v, and before %+v", now, before)
				}
				e.eventually("the folder of the unfinished create is found", func() bool { return e.of("creating") == called })
				e.unbacked("creating")
				// Once the answer is stored the agent is one as any other.
				if hands := strings.Contains(next.says(), "hands something over: true"); hands != (strings.HasSuffix(row[1], "no offer") && row[0] != "after the last step" || strings.HasSuffix(row[1], "an open offer")) {
					t.Errorf("the next process hands something over: %t", hands)
				}
				e.joined(h, was, *now.Report, taken...)
			})
		}
	}
	for row := range stops {
		t.Errorf("no row says that it stops %s", row)
	}
}

func (e *elsewhere) pends() bool {
	e.Helper()
	_, pending, err := e.hosts.Enrolled(e.Context())
	if err != nil {
		e.Fatal(err)
	}
	return len(pending) > 0
}

// enrolled are the approved hosts but the one that tests add.
func (e *elsewhere) enrolled() (out []controller.EnrolledHost) {
	e.Helper()
	hosts, _, err := e.hosts.Enrolled(e.Context())
	if err != nil {
		e.Fatal(err)
	}
	return slices.DeleteFunc(hosts, func(h controller.EnrolledHost) bool { return h.Name != e.name })
}

// of is the host that has a name.
func (e *elsewhere) of(name string) string {
	e.Helper()
	host, err := e.decided.Host(e.Context(), name)
	if err != nil {
		e.Fatal(err)
	}
	return host
}

func (e *elsewhere) awaitInventory() {
	e.Helper()
	ctx, stop := context.WithTimeout(e.Context(), 30*time.Second)
	defer stop()
	if err := e.hosts.AwaitInventory(ctx, e.name); err != nil {
		e.Fatalf("the host has no inventory: %v", err)
	}
}

// unbacked checks that a workspace has no backup repository, as one that was found.
func (e *elsewhere) unbacked(name string) {
	e.Helper()
	if _, has, err := e.decided.WorkspaceBackupRepository(e.Context(), name); err != nil || has {
		e.Errorf("%s has a backup repository: %t, %v", name, has, err)
	}
}

// offers is the offer that agent.db has, "" for none.
func (h *host) offers() (id string) {
	h.t.Helper()
	db := open(h.t, h.agent())
	defer db.Close()
	if err := db.QueryRow(`SELECT coalesce(offer, '') FROM host`).Scan(&id); err != nil {
		h.t.Fatal(err)
	}
	return id
}

// TestAnAgentAloneStopsWhereSomethingWouldBeLost has the three kinds of data with which a start of
// an agent stops. Each message names a way out, and each way out works.
func TestAnAgentAloneStopsWhereSomethingWouldBeLost(t *testing.T) {
	t.Run("its database has the workspaces of other hosts", func(t *testing.T) {
		h := both(t)
		h.split(h.approves("heron"))
		decided, err := h.controllerAlone()
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(decided.Update(t.Context(), func(tx *store.Tx) error { return tx.AddWorkspace("elsewhere", "heron") }), decided.Close()); err != nil {
			t.Fatal(err)
		}
		was := h.files()
		if held, _, err := h.becomesAgent(); err == nil || !all(err.Error(), []string{h.controller(), "of other hosts, heron", "with oidc and without controller", "a data volume of its own", "nothing was changed"}) {
			t.Errorf("the start comes to %v, %v", held, err)
		}
		compare(t, h.files(), was)
		// The first way out.
		if err := h.started("").close(); err != nil {
			t.Error(err)
		}
		// The second one: the agent is told which workspaces it has by the controller.
		own := newHost(t)
		own.root = h.root
		if _, offer, err := own.becomesAgent(); err != nil || offer != nil {
			t.Errorf("an agent with data of its own hands over %+v, %v", offer, err)
		}
	})
	t.Run("other hosts without workspaces are no obstacle", func(t *testing.T) {
		h := both(t)
		h.split(h.approves("heron"))
		held, offer, err := h.becomesAgent()
		if err != nil || offer == nil || len(offer.Offer.Workspaces) == 0 {
			t.Fatalf("it hands over %+v, %v", offer, err)
		}
		_ = held.Close()
	})

	// lost has an install whose offer waits, and whose database somebody removes.
	lost := func(t *testing.T) (h *host, e *elsewhere, was facts, copied string) {
		h, e = install(t), newElsewhere(t)
		was = before(t, h.controller())
		h.joins(e, stepOffered).killed(t)
		copied = filepath.Join(t.TempDir(), "copy.db")
		for _, of := range []string{"", "-wal"} {
			if _, err := os.Stat(h.controller() + of); err == nil {
				h.copy(h.controller()+of, copied+of)
			}
		}
		h.removes(h.controller())
		files, offer := slices.Sorted(maps.Keys(h.files())), h.offers()
		if _, _, err := h.becomesAgent(); err == nil || !all(err.Error(), []string{"still to be handed over", h.controller() + " is gone", "from a backup", h.controller() + ".before-split", "move " + h.agent() + " away", "without their backup repositories", "nothing was changed"}) {
			t.Fatalf("the start comes to %v", err)
		}
		if now := slices.Sorted(maps.Keys(h.files())); !slices.Equal(now, files) || h.offers() != offer {
			t.Errorf("the start leaves %v with the offer %q, and before %v with %q", now, h.offers(), files, offer)
		}
		return h, e, was, copied
	}
	joined := func(e *elsewhere, h *host) {
		e.Helper()
		h.joins(e, "")
		e.approves()
		e.eventually("the offer is settled", e.settled)
		e.awaitInventory()
		e.eventually("nothing is left to do", h.isHandedOver)
	}
	t.Run("the database is put back", func(t *testing.T) {
		t.Parallel()
		h, e, was, copied := lost(t)
		id := h.offers()
		for _, of := range []string{"", "-wal"} {
			if _, err := os.Stat(copied + of); err == nil {
				h.copy(copied+of, h.controller()+of)
			}
		}
		joined(e, h)
		if now := e.takeover(); now.Offer != id {
			t.Errorf("another offer is taken: %s, not %s", now.Offer, id)
		} else {
			e.joined(h, was, *now.Report)
		}
	})
	t.Run("the copy of the earlier release is used", func(t *testing.T) {
		t.Parallel()
		h, e, was, _ := lost(t)
		h.copy(h.controller()+".before-split", h.controller())
		joined(e, h)
		e.joined(h, was, *e.takeover().Report)
	})
	t.Run("there is neither", func(t *testing.T) {
		t.Parallel()
		h, e, _, _ := lost(t)
		if err := os.Rename(h.agent(), h.agent()+".old"); err != nil {
			t.Fatal(err)
		}
		h.removeAgent()
		h.joins(e, "")
		e.approves()
		e.awaitInventory()
		for _, name := range []string{"bound", "failed", "retiring", "unbacked"} {
			if on := e.of(name); on != called {
				t.Errorf("%s is on %q", name, on)
			}
			e.unbacked(name)
		}
		if e.takeover() != nil {
			t.Errorf("something is taken over: %+v", e.takeover())
		}
	})
}

// TestAnInstallThatWasTakenOverCanGoBack goes back in each way, and then joins once more.
func TestAnInstallThatWasTakenOverCanGoBack(t *testing.T) {
	// takenOver is an install that the controller has.
	takenOver := func(t *testing.T) (*host, *elsewhere, facts) {
		h, e := install(t), newElsewhere(t)
		was := before(t, h.controller())
		p := h.joins(e, "")
		e.approves()
		e.eventually("the offer is settled", e.settled)
		e.awaitInventory()
		e.eventually("nothing is left to do", h.isHandedOver)
		p.kill()
		return h, e, was
	}
	again := func(e *elsewhere, h *host, first string) store.TakeoverReport {
		e.Helper()
		h.joins(e, "")
		e.eventually("the install joins again", func() bool { return e.settled() && e.takeover().Offer != first })
		e.eventually("nothing is left to do", h.isHandedOver)
		return *e.takeover().Report
	}
	t.Run("before it was taken over", func(t *testing.T) {
		t.Parallel()
		h, e := install(t), newElsewhere(t)
		was := before(t, h.controller())
		h.joins(e, stepOffered).killed(t)
		first := h.offers()
		if err := h.started("").close(); err != nil {
			t.Fatal(err)
		}
		if id := h.offers(); id != "" {
			t.Errorf("an install of its own still hands over %s", id)
		}
		compare(t, after(t, h), was)
		h.joins(e, stepOffered).killed(t)
		if id := h.offers(); id == "" || id == first {
			t.Errorf("it hands over %q, after %q", id, first)
		}
	})
	t.Run("to this release with both roles", func(t *testing.T) {
		t.Parallel()
		h, e, was := takenOver(t)
		if err := os.Rename(h.controller()+".taken-over", h.controller()); err != nil {
			t.Fatal(err)
		}
		d := h.started("")
		if err := d.decided.Update(t.Context(), func(tx *store.Tx) error { return tx.SetWorkspaceBackupRepository("bound", "other") }); err != nil {
			t.Fatal(err)
		}
		if err := d.close(); err != nil {
			t.Fatal(err)
		}
		was["workspace bound"] = strings.Replace(was["workspace bound"], "backups", "other", 1)
		compare(t, afterButApplied(t, h), withoutApplied(was))
		// The controller still has the same workspaces. What was decided of them here stays.
		report := again(e, h, e.takeover().Offer)
		if len(report.Workspaces) != 7 || len(report.Replaced) != 0 || len(report.Kept) != 1 || !strings.Contains(report.Kept[0].Message, "Workspace bound was here already and keeps it. This host had Other.") {
			t.Errorf("the report is %+v", report)
		}
		if b, _, err := e.decided.WorkspaceBackupRepository(t.Context(), "bound"); err != nil || b.ID != "backups" {
			t.Errorf("bound backs up to %+v, %v", b, err)
		}
	})
	t.Run("to the earlier release", func(t *testing.T) {
		t.Parallel()
		h, e, was := takenOver(t)
		h.copy(h.controller()+".before-split", h.controller())
		compare(t, before(t, h.controller()), was)
		// That release goes on for a while.
		db := open(t, h.controller())
		for _, change := range []string{`UPDATE workspaces SET backup_repository = 'other' WHERE name = 'bound'`, `INSERT INTO workspaces (name, backup_repository) VALUES ('later', 'backups')`,
			`DELETE FROM workspace_policies WHERE workspace = 'unbacked'`, `DELETE FROM workspaces WHERE name = 'unbacked'`} {
			if _, err := db.Exec(change); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(db.Close(), os.RemoveAll(h.folder("unbacked"))); err != nil {
			t.Fatal(err)
		}
		h.folders("later")
		report := again(e, h, e.takeover().Offer)
		if len(report.Workspaces) != 7 || !slices.Contains(report.Workspaces, "later") || len(report.Replaced) != 6 {
			t.Errorf("the report is %+v", report)
		}
		for name, id := range map[string]string{"bound": "other", "later": "backups"} {
			if b, _, err := e.decided.WorkspaceBackupRepository(t.Context(), name); err != nil || b.ID != id {
				t.Errorf("%s backs up to %+v, %v", name, b, err)
			}
		}
		e.eventually("the workspace that was deleted meanwhile is gone", func() bool { return e.of("unbacked") == "" })
		if n := len(e.takeover().Report.Templates); n != 0 {
			t.Errorf("%d templates are taken again", n)
		}
	})
}

// afterButApplied and withoutApplied are the facts but for the selection revision that a binding
// has, and an unfinished create's folder, which an agent finds out by itself.
func afterButApplied(t testing.TB, h *host) facts { return withoutApplied(after(t, h)) }

func withoutApplied(f facts) facts {
	out := maps.Clone(f)
	maps.DeleteFunc(out, func(key, _ string) bool { return strings.HasPrefix(key, "held ") })
	return out
}

// TestAnInstallThatIsSplitByACopyIsTheSame copies the data of an install with both roles for its
// two halves. The controller has the host as its own before it, and the agent hands over what the
// controller has already.
func TestAnInstallThatIsSplitByACopyIsTheSame(t *testing.T) {
	t.Parallel()
	h := both(t)
	dir := t.TempDir()
	for name := range h.files() {
		h.copy(filepath.Join(h.state, name), filepath.Join(dir, name))
	}
	e := elsewhereIn(t, dir, "crane")
	// The create that had not finished is over, and its folder is found.
	ids := func() facts {
		return ids(t, e.path(), `SELECT name, id || host FROM workspaces WHERE name != 'creating'`)
	}
	was := ids()
	h.joins(e, "")
	e.approves()
	e.eventually("the offer is settled", e.settled)
	e.awaitInventory()
	if report := e.takeover().Report; len(report.Workspaces) != 7 || len(report.Replaced)+len(report.Kept)+len(report.Templates)+len(report.BackupRepositories)+len(report.NameTaken) != 0 || report.PolicySettings {
		t.Errorf("the report is %+v", report)
	}
	compare(t, ids(), was)
	// The controller keeps that the host was its own, so it does not take it back.
	if is := e.enrolled(); len(is) != 1 || is[0].Own || !is[0].WasOwn {
		t.Errorf("the host is %+v", is)
	}
	e.stops()
	if _, _, err := Run(t.Context(), Options{Controller: e.path(), Agent: filepath.Join(dir, "agent.db"), Runtime: h, Workspaces: h.root, Records: h.records, Logf: t.Logf}); err == nil || !strings.Contains(err.Error(), "the host crane has an agent of its own") {
		t.Errorf("a start with both roles comes to %v", err)
	}
}

// TestACreateThatMadeItsFolderIsHandedOver has an install with both roles stop after a create had
// made its folder, and before the controller there heard of the end. The folder is the workspace.
func TestACreateThatMadeItsFolderIsHandedOver(t *testing.T) {
	h := both(t)
	d := h.started("")
	h.folders("fresh")
	var id string
	if err := errors.Join(d.decided.Update(t.Context(), func(tx *store.Tx) (err error) {
		if err := tx.BeginCreate(store.Create{Workspace: "fresh", Host: "crane", Job: "job", Process: "process"}, "kit", "backups"); err != nil {
			return err
		}
		id, err = tx.WorkspaceID("fresh")
		return err
	})); err != nil {
		t.Fatal(err)
	}
	// As the create leaves it once it has made the folder.
	if err := errors.Join(d.held.Update(t.Context(), func(tx *agentstore.Tx) error {
		if err := tx.HasFolder("fresh"); err != nil {
			return err
		}
		_, err := tx.Take("fresh", id, agentprotocol.RoleActive)
		return err
	}), d.close()); err != nil {
		t.Fatal(err)
	}
	held, offer, err := h.becomesAgent()
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	roles := map[string]string{}
	for _, w := range offer.Offer.Workspaces {
		roles[w.Assignment.Workspace] = w.Assignment.Role
	}
	if roles["fresh"] != agentprotocol.RoleActive || roles["creating"] != agentprotocol.RoleCreating {
		t.Errorf("the roles are %v", roles)
	}
	if a, err := held.BackedUp(t.Context(), "fresh"); err != nil || a.BackupRepository == nil {
		t.Errorf("fresh is backed up as %+v, %v", a, err)
	}
}
