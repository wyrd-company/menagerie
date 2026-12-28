package controller_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// These tests make their cases from the table of keys in the package documentation. Agents
// dial over SSH connections of the network, with keys of their own. Each row is run by
// itself and before each row that can follow it, and compared with what can be seen from
// outside: in the list that managers see, in what a manager gets, and at the agents.

// keyRow is a row of the table.
type keyRow struct{ happens, name, key, thenName, thenKey, gets, ends string }

func keyTable(t *testing.T) (rows []keyRow) {
	t.Helper()
	source, err := os.ReadFile("doc.go")
	if err != nil {
		t.Fatal(err)
	}
	_, text, ok := strings.Cut(string(source), "//\tWhat happens                       The name is ")
	text, _, _ = strings.Cut(text, "\n//\n")
	if !ok {
		t.Fatal("the package documentation has no table of keys")
	}
	for _, line := range strings.Split(text, "\n")[1:] {
		c := columns.Split(strings.TrimPrefix(line, "//\t"), -1)
		if len(c) != 7 {
			t.Fatalf("the row %q has %d columns", line, len(c))
		}
		rows = append(rows, keyRow{c[0], c[1], c[2], c[3], c[4], c[5], c[6]})
	}
	return rows
}

// standings are each state of a key with each of its name, and how it is brought there.
var standings = map[[2]string]func(e *enrolling){
	{"nobody", "unknown"}:       func(*enrolling) {},
	{"nobody", "pending"}:       func(e *enrolling) { e.dials(e.this) },
	{"another", "unknown"}:      func(e *enrolling) { e.enrolls(e.other) },
	{"another", "pending"}:      func(e *enrolling) { e.enrolls(e.other); e.dials(e.this) },
	{"its host", "approved"}:    func(e *enrolling) { e.enrolls(e.this) },
	{"the own host", "unknown"}: func(e *enrolling) { e.names() },
	{"the own host", "pending"}: func(e *enrolling) { e.names(); e.dials(e.this) },
}

// enrollings make each thing happen, and return what the manager gets.
var enrollings = map[string]func(e *enrolling) error{
	"it dials":       func(e *enrolling) error { e.dials(e.this); return nil },
	"it is approved": func(e *enrolling) error { return e.hosts.Approve(e.Context(), e.name, e.this.fingerprint) },
	"it is rejected": func(e *enrolling) error { return e.hosts.Reject(e.Context(), e.name, e.this.fingerprint) },
	"another key is approved": func(e *enrolling) error {
		third := e.newAgent()
		e.dials(third)
		return e.hosts.Approve(e.Context(), e.name, third.fingerprint)
	},
	"the host is removed": func(e *enrolling) error { return e.hosts.RemoveHost(e.Context(), e.name) },
	"it is to go, and has a workspace": func(e *enrolling) error {
		e.changes(func(tx *store.Tx) error { return tx.AddWorkspace("sample", e.name) })
		defer e.changes(func(tx *store.Tx) error { return tx.RemoveWorkspace("sample") })
		return e.hosts.RemoveHost(e.Context(), e.name)
	},
	"too many keys dial after it": func(e *enrolling) error {
		for i := range 256 {
			if ok, err := controller.Dials(e.Context(), e.hosts, agentsession.Peer{Name: fmt.Sprintf("host-%d", i), Fingerprint: "SHA256:flood", Address: "192.0.2.7"}); ok || err != nil {
				e.Fatalf("an unknown key: %t, %v", ok, err)
			}
		}
		return nil
	},
	"the controller restarts": func(e *enrolling) error { e.stop(); e.start(); return nil },
}

// neverEnrolling says why something cannot happen to a name, for each key.
var neverEnrolling = map[string]map[string]string{
	"it is to go, and has a workspace": {"nobody": "a workspace has a host", "the own host": "it is not removed, with or without one"},
}

func TestTheTableOfKeysHasEachRow(t *testing.T) {
	count := map[[3]string]int{}
	for _, r := range keyTable(t) {
		count[[3]string{r.happens, r.name, r.key}]++
		if enrollings[r.happens] == nil {
			t.Errorf("no test makes happen: %s", r.happens)
		}
		for _, is := range [][2]string{{r.name, r.key}, {r.thenName, r.thenKey}} {
			if standings[is] == nil {
				t.Errorf("%s: no key and name are %v", r.happens, is)
			}
		}
	}
	for happens := range enrollings {
		for is := range standings {
			want := 1
			if neverEnrolling[happens][is[0]] != "" {
				want = 0
			}
			if got := count[[3]string{happens, is[0], is[1]}]; got != want {
				t.Errorf("%s, %v: %d rows, not %d", happens, is, got, want)
			}
		}
	}
}

func TestWhatHappensToAKey(t *testing.T) {
	t.Parallel()
	rows := keyTable(t)
	for _, first := range rows {
		t.Run(strings.Join([]string{first.happens, first.name, first.key}, "/"), func(t *testing.T) {
			t.Parallel()
			e := newEnrolling(t)
			standings[[2]string{first.name, first.key}](e)
			e.happens(first)
		})
		for _, second := range rows {
			if second.name != first.thenName || second.key != first.thenKey {
				continue
			}
			t.Run(strings.Join([]string{first.happens, first.name, first.key, second.happens}, "/"), func(t *testing.T) {
				t.Parallel()
				e := newEnrolling(t)
				standings[[2]string{first.name, first.key}](e)
				e.happens(first)
				e.happens(second)
			})
		}
	}
}

// TestAHostLeftFromBothRolesIsAnyOther has the controller alone find the host that was its own
// when its process had an agent too. Each row of another host is so for that one, by itself and
// before each row that can follow.
func TestAHostLeftFromBothRolesIsAnyOther(t *testing.T) {
	t.Parallel()
	rows, ran := keyTable(t), 0
	left := func(t *testing.T, key string) *enrolling {
		e := newEnrolling(t)
		e.stop()
		e.alone = true
		e.start()
		e.names()
		if key == "pending" {
			e.dials(e.this)
		}
		return e
	}
	for _, first := range rows {
		if first.name != "another" {
			continue
		}
		ran++
		t.Run(strings.Join([]string{first.happens, first.key}, "/"), func(t *testing.T) {
			t.Parallel()
			e := left(t, first.key)
			e.happens(first)
			host, _ := e.list()
			if approved := strings.Contains(first.happens, "approved") && first.gets == "done"; approved && (host == nil || host.Own || host.Key == "") {
				t.Errorf("with a key of its own the host is %+v", host)
			} else if !approved && host != nil && !host.Own {
				t.Errorf("without one the host has lost its mark: %+v", host)
			}
		})
		for _, second := range rows {
			if second.name != first.thenName || second.key != first.thenKey {
				continue
			}
			t.Run(strings.Join([]string{first.happens, first.key, second.happens}, "/"), func(t *testing.T) {
				t.Parallel()
				e := left(t, first.key)
				e.happens(first)
				e.happens(second)
			})
		}
	}
	if ran == 0 {
		t.Error("the table has no row of another host")
	}
}

// TestDecisionsAtOnceLeaveOneStanding has agents dial while managers approve, reject and
// remove. Whatever comes first, no key is both pending and approved, none is there twice, and
// who is let in has the key of the host.
func TestDecisionsAtOnceLeaveOneStanding(t *testing.T) {
	t.Parallel()
	e := newEnrolling(t)
	keys := []string{"SHA256:one", "SHA256:two", "SHA256:three"}
	var working sync.WaitGroup
	for _, key := range keys {
		for _, does := range []func() error{
			func() error {
				_, err := controller.Dials(t.Context(), e.hosts, agentsession.Peer{Name: e.name, Fingerprint: key, Address: "127.0.0.1"})
				return err
			},
			func() error { return e.hosts.Approve(t.Context(), e.name, key) },
			func() error { return e.hosts.Reject(t.Context(), e.name, key) },
			func() error { return e.hosts.RemoveHost(t.Context(), e.name) },
		} {
			working.Go(func() {
				defer func() {
					if failed := recover(); failed != nil {
						t.Errorf("a decision fails: %v", failed)
					}
				}()
				for range 150 {
					if err := does(); err != nil && !errors.Is(err, controller.ErrUnknownKey) {
						t.Error(err)
					}
				}
			})
		}
	}
	done := make(chan struct{})
	go func() { defer close(done); working.Wait() }()
	for looking := true; looking; {
		select {
		case <-done:
			looking = false
		default:
		}
		host, pending := e.list()
		seen := map[string]bool{}
		for _, p := range pending {
			if seen[p.Fingerprint] || host != nil && host.Key == p.Fingerprint || p.Replaces != (host != nil) {
				t.Fatalf("the host is %+v, and the list has %+v", host, pending)
			}
			seen[p.Fingerprint] = true
		}
	}
}

// happens makes the row's one thing happen and compares the row with what can be seen.
func (e *enrolling) happens(row keyRow) {
	e.Helper()
	what := func(format string, args ...any) string {
		return fmt.Sprintf("%s, of %s, %s: ", row.happens, row.name, row.key) + fmt.Sprintf(format, args...)
	}
	if is := e.standing(); is != [2]string{row.name, row.key} {
		e.Fatal(what("the key and its name are %v", is))
	}
	open := e.open()
	err := enrollings[row.happens](e)
	var inUse *controller.HostInUseError
	got := "done"
	switch {
	case errors.As(err, &inUse) && strings.Contains(inUse.Message, e.name):
		got = "in use"
	case errors.Is(err, controller.ErrUnknownKey):
		got = "unknown key"
	case err != nil:
		got = err.Error()
	}
	if want := cmp.Or(strings.Trim(row.gets, "-"), "done"); got != want {
		e.Error(what("the manager gets %q, not %q", got, want))
	}
	if is := e.standing(); is != [2]string{row.thenName, row.thenKey} {
		e.Error(what("then the key and its name are %v, not %v", is, [2]string{row.thenName, row.thenKey}))
	}
	switch {
	case open == nil, row.happens == "it dials" && open == e.this.visit:
	case row.ends != "-":
		if reason := open.reason(e.T); reason != row.ends {
			e.Error(what("the session of the host ended with %q, not %q", reason, row.ends))
		}
	case row.happens == "the controller restarts":
		if reason := open.reason(e.T); reason != string(agentprotocol.ShuttingDown) {
			e.Error(what("the session of the host ended with %q", reason))
		}
	case row.happens == "it dials" && row.key == "approved":
		// It is the host's own agent once more.
	default:
		if now := e.open(); now != open {
			e.Error(what("the session of the host is over"))
		}
	}
}

// enrolling is a controller that agents dial over the network.
type enrolling struct {
	*testing.T
	name        string
	data        *store.Store
	key         ssh.Signer
	hosts       *controller.Controller
	address     string
	stop        func()
	this, other *dialing
	// alone says that the controller's process has no agent.
	alone bool

	mu     sync.Mutex
	logged []string
}

// dialing is an agent with a key, which dials when the test says, and once each time.
type dialing struct {
	signer      ssh.Signer
	fingerprint string
	process     string
	// visit is its last session, nil for none.
	visit *visit
	// offers are its credentials, and starts counts the jobs that it was asked to start.
	offers agentprotocol.CredentialsResult
	starts atomic.Int64
}

// visit is one session, seen from the agent.
type visit struct {
	session *agentsession.Session
	ended   chan error
	cause   error
	leave   context.CancelFunc
}

// inVain says that a test has waited for an end that did not come. The others wait less then.
var inVain atomic.Bool

// reason is that of the goodbye with which the session ended.
func (v *visit) reason(t *testing.T) string {
	t.Helper()
	if v.cause == nil {
		patience := 10 * time.Second
		if inVain.Load() {
			patience = 100 * time.Millisecond
		}
		select {
		case v.cause = <-v.ended:
		case <-time.After(patience):
			inVain.Store(true)
			return "nothing: it goes on"
		}
	}
	var told *agentsession.GoodbyeError
	if !errors.As(v.cause, &told) {
		return v.cause.Error()
	}
	return string(told.Reason)
}

func newKey(t testing.TB) ssh.Signer {
	t.Helper()
	key, _, err := agentsession.LoadOrCreateKey(filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func newEnrolling(t *testing.T) *enrolling {
	t.Helper()
	databases, err := empty()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "menagerie.db")
	if err := os.WriteFile(path, databases[0], 0o600); err != nil {
		t.Fatal(err)
	}
	e := &enrolling{T: t, name: "host-b", key: newKey(t)}
	if e.data, err = store.Open(path); err != nil {
		t.Fatal(err)
	}
	e.this, e.other = e.newAgent(), e.newAgent()
	e.start()
	t.Cleanup(func() { e.stop(); _ = e.data.Close() })
	return e
}

func (e *enrolling) logf(format string, args ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.logged = append(e.logged, fmt.Sprintf(format, args...))
}

func (e *enrolling) start() {
	e.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	hosts, err := controller.New(ctx, controller.Options{Version: "1.0.0", Data: e.data, HostKey: e.key, Alone: e.alone, Logf: e.logf})
	if err != nil {
		e.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		e.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- hosts.Serve(listener) }()
	e.hosts, e.address = hosts, listener.Addr().String()
	e.stop = sync.OnceFunc(func() {
		cancel()
		hosts.Wait()
		if err := <-served; err != nil {
			e.Errorf("serve: %v", err)
		}
	})
}

func (e *enrolling) newAgent() *dialing {
	key := newKey(e)
	return &dialing{signer: key, fingerprint: ssh.FingerprintSHA256(key.PublicKey()), process: agentprotocol.NewID()}
}

func (e *enrolling) ssh(a *dialing) agentsession.SSH {
	return agentsession.SSH{Address: e.address, HostKey: e.hosts.HostKey(), Name: e.name, Key: a.signer}
}

// dials has an agent dial once, and returns when it has a session or knows why not.
func (e *enrolling) dials(a *dialing) error {
	e.Helper()
	ctx, leave := context.WithCancel(context.Background())
	v := &visit{ended: make(chan error, 1), leave: leave}
	opened, refused := make(chan struct{}), make(chan error, 1)
	dialed := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		agentsession.Run(ctx, agentsession.AgentOptions{
			Dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
				if dialed {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				dialed = true
				conn, err := e.ssh(a).Dial(ctx)
				if err != nil {
					refused <- err
				}
				return conn, err
			},
			Hello: func() agentprotocol.Hello {
				return agentprotocol.Hello{At: time.Now(), ProcessID: a.process, Host: agentprotocol.Host{MenagerieVersion: "1.2.3", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces", FreeBytes: 42}}
			},
			Handler: agentsession.Handler{
				Started: func(_ context.Context, s *agentsession.Session) { v.session = s; close(opened) },
				Answer: func(_ context.Context, _ *agentsession.Session, params agentprotocol.Params) (agentprotocol.Result, error) {
					switch p := params.(type) {
					case agentprotocol.Assign:
						return agentprotocol.AssignResult{Revision: p.Revision}, nil
					case agentprotocol.Credentials:
						return a.offers, nil
					case agentprotocol.StartJob:
						a.starts.Add(1)
						return nil, &agentprotocol.Error{Kind: "invalid-branch", Message: "refused"}
					}
					return nil, errors.New("not asked in this test")
				},
				Ended: func(_ *agentsession.Session, cause error) { v.ended <- cause },
			},
		})
	}()
	e.Cleanup(func() { leave(); <-done })
	select {
	case <-opened:
		a.visit = v
		if !eventually(func() bool { return e.connected() }) {
			e.Fatal("the controller does not show the session")
		}
		return nil
	case err := <-refused:
		if !errors.Is(err, agentsession.ErrNotApproved) || !strings.Contains(err.Error(), a.fingerprint) {
			e.Fatalf("the agent hears %v", err)
		}
		return err
	case <-time.After(20 * time.Second):
		e.Fatal("the agent neither has a session nor is refused")
		return nil
	}
}

func eventually(is func() bool) bool {
	for deadline := time.Now().Add(10 * time.Second); !is(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

// enrolls has an agent dial, approves it and has it dial again.
func (e *enrolling) enrolls(a *dialing) {
	e.Helper()
	if err := e.dials(a); err == nil {
		e.Fatal("a session began with a key that nobody has approved")
	}
	if err := e.hosts.Approve(e.Context(), e.name, a.fingerprint); err != nil {
		e.Fatal(err)
	}
	if err := e.dials(a); err != nil {
		e.Fatalf("an approved agent is refused: %v", err)
	}
}

// names gives the controller's own host the name.
func (e *enrolling) names() {
	e.Helper()
	if name, err := e.data.NameOwnHost(e.Context(), e.name); err != nil || name != e.name {
		e.Fatalf("%q, %v", name, err)
	}
}

func (e *enrolling) changes(change func(*store.Tx) error) {
	e.Helper()
	if err := e.data.Update(context.Background(), change); err != nil {
		e.Fatal(err)
	}
}

func (e *enrolling) connected() bool { return slices.Contains(e.hosts.Hosts(), e.name) }

// open is the session that the host has now, nil for none.
func (e *enrolling) open() *visit {
	if !e.connected() {
		return nil
	}
	for _, a := range []*dialing{e.this, e.other} {
		if v := a.visit; v != nil && v.cause == nil && len(v.ended) == 0 {
			return v
		}
	}
	return nil
}

// list is the host as managers see it, nil for none, and the pending keys of its name.
func (e *enrolling) list() (host *controller.EnrolledHost, pending []controller.PendingKey) {
	e.Helper()
	hosts, all, err := e.hosts.Enrolled(context.Background())
	if err != nil {
		e.Fatal(err)
	}
	for i := range hosts {
		if hosts[i].Name == e.name {
			host = &hosts[i]
		}
	}
	for _, p := range all {
		if p.Name == e.name {
			pending = append(pending, p)
		}
	}
	return host, pending
}

// standing is where the key and its name are, by what managers see.
func (e *enrolling) standing() [2]string {
	e.Helper()
	host, pending := e.list()
	name, key := "nobody", "unknown"
	switch {
	case host == nil:
	case host.Own && !e.alone:
		name = "the own host"
	case host.Key == e.this.fingerprint:
		name, key = "its host", "approved"
	default:
		name = "another"
	}
	for _, p := range pending {
		if p.Address != "127.0.0.1" || p.Replaces != (host != nil) {
			e.Errorf("the list has %+v of a name that is of %s", p, name)
		}
		if p.Fingerprint != e.this.fingerprint {
			continue
		}
		if key != "unknown" {
			key = "both " + key + " and"
		}
		key = strings.TrimPrefix(key+" pending", "unknown ")
	}
	return [2]string{name, key}
}
