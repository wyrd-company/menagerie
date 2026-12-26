package agentsession

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// These tests run over the network's own connections.

// approvals answer Approved and keep what it was asked.
type approvals struct {
	mu     sync.Mutex
	asked  []Peer
	answer func(n int, peer Peer) (bool, error)
}

func (a *approvals) approved(_ context.Context, peer Peer) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, peer)
	return a.answer(len(a.asked), peer)
}

func (a *approvals) peers() []Peer {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.asked)
}

// listen runs a controller on a port of this machine.
func listen(t *testing.T, a *approvals) (*rig, string) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	r := &rig{side: side{name: "the controller"}, stop: stop}
	r.Controller = NewController(ctx, ControllerOptions{Version: "1.0.0", HostKey: newKey(t), Approved: a.approved, Handler: r.handler(), Logf: r.log})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- r.Serve(listener) }()
	t.Cleanup(func() {
		stop()
		r.Wait()
		if err := <-served; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	return r, listener.Addr().String()
}

func (r *rig) agent(t *testing.T, address, name string) SSH {
	t.Helper()
	return SSH{Address: address, HostKey: ssh.FingerprintSHA256(r.opts.HostKey.PublicKey()), Name: name, Key: newKey(t)}
}

// eventually waits for something another connection does.
func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !is(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 10 seconds for %s", what)
		}
	}
}

func (r *side) has(want ...string) func() bool {
	return func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.Equal(r.said, want)
	}
}

func TestASessionOverTheNetwork(t *testing.T) {
	t.Parallel()
	known := &approvals{answer: func(int, Peer) (bool, error) { return true, nil }}
	c, address := listen(t, known)
	d := c.agent(t, address, testHost)
	ctx, stop := context.WithCancel(context.Background())
	a := &side{name: "the agent", answer: func(_ context.Context, _ *Session, params agentprotocol.Params) (agentprotocol.Result, error) {
		return agentprotocol.StartJobResult{JobID: params.(agentprotocol.StartJob).JobID}, nil
	}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, AgentOptions{Dial: d.Dial, Hello: testHello, Handler: a.handler(), Logf: a.log})
	}()
	eventually(t, "the session", c.has("started"))
	s, ok := c.Session(testHost)
	if !ok {
		t.Fatal("the host is not connected")
	}
	result, err := Call(t.Context(), s, agentprotocol.StartJob{JobID: jobA, Operation: "start",
		Assignment: agentprotocol.Assignment{Workspace: "sample", Role: agentprotocol.RoleActive}, Parameters: agentprotocol.NoParameters{}})
	if err != nil || result.JobID != jobA {
		t.Errorf("%+v, %v", result, err)
	}
	want := Peer{Name: testHost, Fingerprint: ssh.FingerprintSHA256(d.Key.PublicKey()), Address: "127.0.0.1"}
	for _, peer := range known.peers() {
		if peer != want {
			t.Errorf("asked about %+v, not %+v", peer, want)
		}
	}
	stop()
	<-done
	eventually(t, "the end", c.has("started", "ended"))
}

// TestAnotherHostKeyIsRefused pins a key the controller does not have. The
// controller hears nothing of the agent.
func TestAnotherHostKeyIsRefused(t *testing.T) {
	t.Parallel()
	known := &approvals{answer: func(int, Peer) (bool, error) { return true, nil }}
	c, address := listen(t, known)
	d := c.agent(t, address, testHost)
	d.HostKey = ssh.FingerprintSHA256(newKey(t).PublicKey())
	_, err := d.Dial(t.Context())
	if !errors.Is(err, ErrHostKey) || !strings.Contains(err.Error(), ssh.FingerprintSHA256(c.opts.HostKey.PublicKey())) {
		t.Errorf("dialed with %v", err)
	}
	eventually(t, "the refusal", func() bool { c.side.mu.Lock(); defer c.side.mu.Unlock(); return len(c.logged) == 1 })
	if peers := known.peers(); len(peers) != 0 {
		t.Errorf("the controller was told of %+v", peers)
	}
	if got := c.logged[0]; strings.Contains(got, testHost) {
		t.Errorf("the controller logged the agent's name: %q", got)
	}
}

// TestAnUnknownAgentStartsNoSession dials with a key that is not approved. The
// controller's caller is told its name and key, once for each dial.
func TestAnUnknownAgentStartsNoSession(t *testing.T) {
	t.Parallel()
	known := &approvals{answer: func(int, Peer) (bool, error) { return false, nil }}
	c, address := listen(t, known)
	d := c.agent(t, address, testHost)
	_, err := d.Dial(t.Context())
	if !errors.Is(err, ErrNotApproved) || !strings.Contains(err.Error(), ssh.FingerprintSHA256(d.Key.PublicKey())) {
		t.Errorf("dialed with %v", err)
	}
	want := []Peer{{Name: testHost, Fingerprint: ssh.FingerprintSHA256(d.Key.PublicKey()), Address: "127.0.0.1"}}
	if got := known.peers(); !slices.Equal(got, want) {
		t.Errorf("the controller was told of %+v, not %+v", got, want)
	}
	if !c.has()() || len(c.Hosts()) != 0 {
		t.Error("a session started")
	}
}

// TestAFailedLookupStartsNoSession has the controller unable to tell whether a
// key is approved.
func TestAFailedLookupStartsNoSession(t *testing.T) {
	t.Parallel()
	c, address := listen(t, &approvals{answer: func(int, Peer) (bool, error) { return true, errors.New("the database is locked") }})
	_, err := c.agent(t, address, testHost).Dial(t.Context())
	if err == nil || errors.Is(err, ErrNotApproved) {
		t.Errorf("dialed with %v", err)
	}
	if !c.has()() {
		t.Error("a session started")
	}
}

// TestAHostRemovedMeanwhileStartsNoSession takes the approval away between the
// key and the hello.
func TestAHostRemovedMeanwhileStartsNoSession(t *testing.T) {
	t.Parallel()
	known := &approvals{answer: func(n int, _ Peer) (bool, error) { return n == 1, nil }}
	c, address := listen(t, known)
	conn, err := c.agent(t, address, testHost).Dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := newPeer(t, conn)
	p.send(helloText)
	p.expect("")
	if !c.has()() || len(known.peers()) != 2 {
		t.Errorf("asked %d times, and the handler got %q", len(known.peers()), c.said)
	}
}

// greeted dials, sends the hello and returns the connection.
func (r *rig) greeted(t *testing.T, d SSH) *peer {
	t.Helper()
	p := dialPeer(t, d.Dial)
	p.send(helloText)
	return p
}

// TestAFailedLookupLeavesTheHostConnected dials a second time as a connected
// host. Its approval is lost, or cannot be looked up, between the key and the
// session.
func TestAFailedLookupLeavesTheHostConnected(t *testing.T) {
	t.Parallel()
	for name, refuse := range map[string]func() (bool, error){
		"an error":  func() (bool, error) { return true, errors.New("the database is locked") },
		"a refusal": func() (bool, error) { return false, nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Each connection is looked up twice.
			c, address := listen(t, &approvals{answer: func(n int, _ Peer) (bool, error) {
				if n == 4 {
					return refuse()
				}
				return true, nil
			}})
			d := c.agent(t, address, testHost)
			first := c.greeted(t, d)
			first.expect(welcomeText)
			eventually(t, "the session", c.has("started"))
			before, _ := c.Session(testHost)
			c.greeted(t, d).expect("")
			if after, ok := c.Session(testHost); !ok || after != before || !c.has("started")() {
				t.Errorf("the host is connected: %v, and the handler got %q", ok, c.said)
			}
			c.greeted(t, d).expect(welcomeText)
			first.expect(`{"type":"goodbye","reason":"replaced"}`)
		})
	}
}

// TestARemovalDuringTheLookupIsSeen removes a host after the database was read
// for its approval and before the answer arrives, with a session running and
// without one.
func TestARemovalDuringTheLookupIsSeen(t *testing.T) {
	t.Parallel()
	for _, connected := range []bool{false, true} {
		removed := map[bool]int{false: 2, true: 4}[connected]
		var c *rig
		known := &approvals{answer: func(n int, _ Peer) (bool, error) {
			if n == removed {
				c.End(testHost, agentprotocol.HostRemoved)
			}
			return true, nil
		}}
		c, address := listen(t, known)
		d := c.agent(t, address, testHost)
		if connected {
			first := c.greeted(t, d)
			first.expect(welcomeText)
			eventually(t, "the session", c.has("started"))
			defer first.expect(`{"type":"goodbye","reason":"host-removed"}`)
		}
		c.greeted(t, d).expect(`{"type":"goodbye","reason":"host-removed"}`)
		if hosts := c.Hosts(); len(hosts) != 0 {
			t.Errorf("connected hosts %q", hosts)
		}
	}
}

// TestARetiredKeysVersionIsNotReported retires a key between its first lookup and
// a hello of another version, with a session of the host running. The version is
// reported only for a key that is approved still, and never ends that session.
func TestARetiredKeysVersionIsNotReported(t *testing.T) {
	t.Parallel()
	for _, retired := range []bool{true, false} {
		known := &approvals{answer: func(n int, _ Peer) (bool, error) { return n < 4 || !retired, nil }}
		c, address := listen(t, known)
		told := make(chan Peer, 2)
		c.opts.ProtocolDiffers = func(_ context.Context, peer Peer, version int) {
			if version != 2 {
				t.Errorf("version %d was reported", version)
			}
			told <- peer
		}
		c.greeted(t, c.agent(t, address, testHost)).expect(welcomeText)
		eventually(t, "the session", c.has("started"))
		d := c.agent(t, address, testHost)
		p := dialPeer(t, d.Dial)
		p.send(otherHello)
		p.expect(map[bool]string{true: "", false: differs}[retired])
		p.close()
		switch peer := (Peer{}); {
		case retired && len(told) > 0:
			t.Errorf("the version of %+v was reported", <-told)
		case !retired:
			if peer = <-told; peer.Fingerprint != ssh.FingerprintSHA256(d.Key.PublicKey()) || peer.Name != testHost {
				t.Errorf("the version was reported of %+v", peer)
			}
		}
		if _, ok := c.Session(testHost); !ok || !c.has("started")() {
			t.Error("the running session ended")
		}
	}
}

// signedByAnother offers one key and signs with another.
type signedByAnother struct {
	ssh.Signer
	offered ssh.PublicKey
}

func (s signedByAnother) PublicKey() ssh.PublicKey { return s.offered }

// TestAKeyIsToldOnlyOnceProved offers the public key of another agent, which
// anyone can know. Nobody is told of it: a manager could take it for that
// agent's own.
func TestAKeyIsToldOnlyOnceProved(t *testing.T) {
	t.Parallel()
	known := &approvals{answer: func(int, Peer) (bool, error) { return false, nil }}
	c, address := listen(t, known)
	d := c.agent(t, address, testHost)
	d.Key = signedByAnother{newKey(t), newKey(t).PublicKey()}
	if _, err := d.Dial(t.Context()); err == nil || errors.Is(err, ErrNotApproved) {
		t.Errorf("dialed with %v", err)
	}
	if peers := known.peers(); len(peers) != 0 {
		t.Errorf("the controller was told of %+v", peers)
	}
}

// TestOnlyANameOfAHostGetsIn dials with names no host can have.
func TestOnlyANameOfAHostGetsIn(t *testing.T) {
	t.Parallel()
	known := &approvals{answer: func(int, Peer) (bool, error) { return true, nil }}
	c, address := listen(t, known)
	for _, name := range []string{"", "-a", "a b", "a\nb", strings.Repeat("a", 129)} {
		if conn, err := c.agent(t, address, name).Dial(t.Context()); err == nil {
			_ = conn.Close()
			t.Errorf("%q got in", name)
		}
	}
	if peers := known.peers(); len(peers) != 0 {
		t.Errorf("the controller was told of %+v", peers)
	}
}

// TestOnlyAnEd25519KeyGetsIn dials with a key of another kind.
func TestOnlyAnEd25519KeyGetsIn(t *testing.T) {
	t.Parallel()
	known := &approvals{answer: func(int, Peer) (bool, error) { return true, nil }}
	c, address := listen(t, known)
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	d := c.agent(t, address, testHost)
	if d.Key, err = ssh.NewSignerFromKey(private); err != nil {
		t.Fatal(err)
	}
	if conn, err := d.Dial(t.Context()); err == nil {
		_ = conn.Close()
		t.Error("an ECDSA key got in")
	}
	if peers := known.peers(); len(peers) != 0 {
		t.Errorf("the controller was told of %+v", peers)
	}
}

// TestASilentConnectionIsClosed connects each end of SSH to one that says
// nothing, and an agent that opens no session. A controller that stops does not
// wait for such a connection.
func TestASilentConnectionIsClosed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := newRig(t)
		network := newMemory()
		go func() { _ = c.Serve(network) }()
		closesAfter := func(want time.Duration, conn net.Conn) {
			t.Helper()
			began := time.Now()
			_, _ = io.Copy(io.Discard, conn)
			if got := time.Since(began); got != want {
				t.Errorf("the connection closed after %v, not %v", got, want)
			}
		}
		silent, err := network.dial(t.Context(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		closesAfter(designSilence, silent)

		began := time.Now()
		tcp, err := network.dial(t.Context(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		conn, _, _, err := ssh.NewClientConn(tcp, "", &ssh.ClientConfig{User: testHost, Auth: []ssh.AuthMethod{ssh.PublicKeys(newKey(t))}, HostKeyCallback: ssh.FixedHostKey(c.opts.HostKey.PublicKey())})
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Wait()
		if got := time.Since(began); got != designSilence {
			t.Errorf("an agent that opens no session was closed after %v", got)
		}

		// A server that accepts and says nothing.
		deaf := newMemory()
		go func() {
			if tcp, err := deaf.Accept(); err == nil {
				_, _ = io.Copy(io.Discard, tcp)
			}
		}()
		began = time.Now()
		if _, err := (SSH{Name: testHost, Key: newKey(t), dial: deaf.dial}).Dial(t.Context()); err == nil {
			t.Error("a silent server answered")
		}
		if got := time.Since(began); got != designSilence {
			t.Errorf("the agent waited %v for a silent server", got)
		}

		last, err := network.dial(t.Context(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		began = time.Now()
		c.stop()
		c.Wait()
		if got := time.Since(began); got != 0 {
			t.Errorf("the controller took %v to stop", got)
		}
		closesAfter(0, last)
	})
}

// TestAStopDuringTheKeyLookup is the table's row "key": it stops the controller
// while it asks whether the key is approved. The connection comes no further.
func TestAStopDuringTheKeyLookup(t *testing.T) {
	t.Parallel()
	var c *rig
	known := &approvals{answer: func(int, Peer) (bool, error) { c.stop(); return true, nil }}
	c, address := listen(t, known)
	p := newPeer(t, nil)
	if conn, err := c.agent(t, address, testHost).Dial(t.Context()); err == nil {
		p = newPeer(t, conn)
		p.send(helloText)
		if got := p.read(); got != "" && got != shuttingDown {
			t.Errorf("the agent read %q", got)
		}
		p.close()
	}
	c.Wait()
	if !c.has()() || len(known.peers()) != 1 {
		t.Errorf("asked %d times, and the handler got %q", len(known.peers()), c.said)
	}
}

// TestTheAgentsPortDoesNothingElse asks an approved agent's connection for
// what an SSH server can do.
func TestTheAgentsPortDoesNothingElse(t *testing.T) {
	t.Parallel()
	c, address := listen(t, &approvals{answer: func(int, Peer) (bool, error) { return true, nil }})
	d := c.agent(t, address, testHost)
	client, err := ssh.Dial("tcp", address, &ssh.ClientConfig{User: testHost, Auth: []ssh.AuthMethod{ssh.PublicKeys(d.Key)}, HostKeyCallback: ssh.FixedHostKey(c.opts.HostKey.PublicKey())})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Listen("tcp", "127.0.0.1:0"); err == nil {
		t.Error("it listens for an agent")
	}
	if _, err := client.Dial("tcp", address); err == nil {
		t.Error("it dials for an agent")
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	for name, ask := range map[string]func() error{
		"a command of the subsystem's name": func() error { return session.Start(agentprotocol.Subsystem) },
		"another subsystem":                 func() error { return session.RequestSubsystem("sftp") },
		"an environment":                    func() error { return session.Setenv("A", "b") },
	} {
		if err := ask(); err == nil {
			t.Errorf("it runs %s", name)
		}
	}
	if err := session.RequestSubsystem(agentprotocol.Subsystem); err != nil {
		t.Errorf("the subsystem: %v", err)
	}
	if _, err := client.NewSession(); err == nil {
		t.Error("it opens a second session on one connection")
	}
}

func TestADialEndsWithItsContext(t *testing.T) {
	t.Parallel()
	// A server that accepts and says nothing.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	began := time.Now()
	if _, err := (SSH{Address: listener.Addr().String(), Name: testHost, Key: newKey(t)}).Dial(ctx); err == nil {
		t.Error("a silent server answered")
	}
	if got := time.Since(began); got > 10*time.Second {
		t.Errorf("the dial took %v", got)
	}
}

func TestAKeyIsKept(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state", "agent_key")
	key, created, err := LoadOrCreateKey(path)
	if err != nil || !created || key.PublicKey().Type() != ssh.KeyAlgoED25519 {
		t.Fatalf("%v, created %v", err, created)
	}
	again, created, err := LoadOrCreateKey(path)
	if err != nil || created || !bytes.Equal(again.PublicKey().Marshal(), key.PublicKey().Marshal()) {
		t.Errorf("the next start has another key: %v, created %v", err, created)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the key's mode is %v (%v)", info.Mode(), err)
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
		t.Errorf("the folder has %v (%v)", entries, err)
	}
	if err := os.WriteFile(path, []byte("no key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadOrCreateKey(path); err == nil || strings.Contains(err.Error(), "no key") {
		t.Errorf("a file that holds no key: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "no key" {
		t.Errorf("the file was replaced with %q", data)
	}
}
