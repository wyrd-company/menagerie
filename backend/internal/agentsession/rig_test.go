package agentsession

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// The design's own times, so that a test fails when the code's differ.
const (
	designSilence   = 45 * time.Second
	designPing      = 15 * time.Second
	designFirstWait = time.Second
)

const (
	testHost = "host-a"
	jobA     = "0000000000000000000000000000000a"
	idB      = "0000000000000000000000000000000b"
	idC      = "0000000000000000000000000000000c"
)

func newKey(t testing.TB) ssh.Signer {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func testHello() agentprotocol.Hello {
	return agentprotocol.Hello{
		Host:      agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"},
		ProcessID: idC,
	}
}

const helloText = `{"type":"hello","protocol":1,"host":{"menagerieVersion":"1.0.0","architecture":"arm64","workspaceRoot":"/srv/workspaces","freeBytes":1,"xolotlKeyPolicy":null,"credentials":[]},"jobs":[],"assignmentRevision":0,"processId":"` + idC + `","takeover":null}`

const welcomeText = `{"type":"welcome","controllerVersion":"1.0.0"}`

func event(id int64) agentprotocol.JobEvent {
	return agentprotocol.JobEvent{JobID: jobA, Event: agentprotocol.Event{ID: id, Type: "log", Data: json.RawMessage(`{"text":"building"}`)}}
}

// buffer is one direction of a connection in memory. A write waits while the
// buffer is full, as a socket's does.
type buffer struct {
	mu     sync.Mutex
	change *sync.Cond
	data   []byte
	closed bool
}

func newBuffer() *buffer {
	b := &buffer{}
	b.change = sync.NewCond(&b.mu)
	return b
}

func (b *buffer) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for len(b.data) == 0 && !b.closed {
		b.change.Wait()
	}
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	b.change.Broadcast()
	return n, nil
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for len(b.data) > 256<<10 && !b.closed {
		b.change.Wait()
	}
	if b.closed {
		return 0, io.ErrClosedPipe
	}
	b.data = append(b.data, p...)
	b.change.Broadcast()
	return len(p), nil
}

func (b *buffer) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.change.Broadcast()
	return nil
}

// socket is one end of a connection in memory, which a fake clock can see,
// unlike the network's.
type socket struct{ in, out *buffer }

func (s socket) Read(p []byte) (int, error)     { return s.in.Read(p) }
func (s socket) Write(p []byte) (int, error)    { return s.out.Write(p) }
func (s socket) Close() error                   { return errors.Join(s.in.Close(), s.out.Close()) }
func (socket) LocalAddr() net.Addr              { return address("192.0.2.1:22") }
func (socket) RemoteAddr() net.Addr             { return address("192.0.2.7:4711") }
func (socket) SetDeadline(time.Time) error      { return errors.ErrUnsupported }
func (socket) SetReadDeadline(time.Time) error  { return errors.ErrUnsupported }
func (socket) SetWriteDeadline(time.Time) error { return errors.ErrUnsupported }

type address string

func (address) Network() string  { return "memory" }
func (a address) String() string { return string(a) }

// memory is a network in memory with one listener.
type memory struct {
	dialed chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newMemory() *memory {
	return &memory{dialed: make(chan net.Conn), closed: make(chan struct{})}
}

func (m *memory) Accept() (net.Conn, error) {
	select {
	case conn := <-m.dialed:
		return conn, nil
	case <-m.closed:
		return nil, net.ErrClosed
	}
}

func (m *memory) Close() error {
	m.once.Do(func() { close(m.closed) })
	return nil
}

func (m *memory) Addr() net.Addr { return address("192.0.2.1:22") }

func (m *memory) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	a, b := newBuffer(), newBuffer()
	select {
	case m.dialed <- socket{a, b}:
		return socket{b, a}, nil
	case <-m.closed:
		return nil, errors.New("connection refused")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// transport is one of the two ways an agent reaches a controller.
type transport struct {
	name string
	// dial reaches a controller as the agent of a host.
	dial func(t *testing.T, c *Controller, host string) Dial
	// script reaches a function that plays the controller, line by line.
	script func(t *testing.T, play func(*peer)) Dial
}

var transports = []transport{
	{
		name: "pipe",
		dial: func(_ *testing.T, c *Controller, host string) Dial { return c.Pipe(host) },
		script: func(t *testing.T, play func(*peer)) Dial {
			return func(context.Context) (io.ReadWriteCloser, error) {
				agent, controller := net.Pipe()
				go play(newPeer(t, controller))
				return agent, nil
			}
		},
	},
	{
		name: "ssh",
		dial: func(t *testing.T, c *Controller, host string) Dial {
			network := newMemory()
			go func() { _ = c.Serve(network) }()
			return SSH{HostKey: ssh.FingerprintSHA256(c.opts.HostKey.PublicKey()), Name: host, Key: newKey(t), dial: network.dial}.Dial
		},
		script: func(t *testing.T, play func(*peer)) Dial {
			ctx, stop := context.WithCancel(context.Background())
			c := NewController(ctx, ControllerOptions{HostKey: newKey(t), Approved: approve})
			network := newMemory()
			t.Cleanup(func() { stop(); _ = network.Close() })
			go func() {
				for {
					tcp, err := network.Accept()
					if err != nil {
						return
					}
					go func() {
						if err := c.accept(tcp, serverConfig(c.opts.HostKey), func(_ *life, _ Peer, conn io.ReadWriteCloser) {
							play(newPeer(t, conn))
						}); err != nil {
							// An agent can be stopped while it dials.
							t.Logf("accept: %v", err)
						}
					}()
				}
			}()
			return SSH{HostKey: ssh.FingerprintSHA256(c.opts.HostKey.PublicKey()), Name: testHost, Key: newKey(t), dial: network.dial}.Dial
		},
	},
}

func approve(context.Context, Peer) (bool, error) { return true, nil }

// each runs a session test over both transports, on a fake clock that moves
// when everything waits.
func each(t *testing.T, test func(t *testing.T, over transport)) {
	for _, over := range transports {
		t.Run(over.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) { test(t, over) })
		})
	}
}

// peer plays one side of a session line by line.
type peer struct {
	t     *testing.T
	conn  io.ReadWriteCloser
	lines *bufio.Reader
}

func newPeer(t *testing.T, conn io.ReadWriteCloser) *peer {
	return &peer{t, conn, bufio.NewReader(conn)}
}

// dialPeer dials and plays the agent.
func dialPeer(t *testing.T, dial Dial) *peer {
	t.Helper()
	conn, err := dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := newPeer(t, conn)
	t.Cleanup(p.close)
	return p
}

func (p *peer) send(lines ...string) {
	for _, line := range lines {
		_, _ = io.WriteString(p.conn, line+"\n")
	}
}

// read returns the next line that is no ping or pong, or "" at the end.
func (p *peer) read() string {
	for {
		line, err := agentprotocol.ReadLine(p.lines)
		if err != nil {
			return ""
		}
		if text := string(line); text != `{"type":"ping"}` && text != `{"type":"pong"}` {
			return text
		}
	}
}

func (p *peer) expect(want string) {
	p.t.Helper()
	if got := p.read(); got != want {
		p.t.Errorf("got the line %.200q, not %q", got, want)
	}
}

// sendAtOnce sends lines in one write, so that they arrive together.
func (p *peer) sendAtOnce(lines ...string) { p.send(strings.Join(lines, "\n")) }

func (p *peer) close() { _ = p.conn.Close() }

// side records what a side's handler gets.
type side struct {
	name string
	// starting, when not nil, is the handler's Starting.
	starting func(s *Session)
	// started, when not nil, is the handler's Started after it is recorded.
	started  func(ctx context.Context, s *Session)
	received func(ctx context.Context, s *Session, report agentprotocol.Report)
	answer   func(ctx context.Context, s *Session, params agentprotocol.Params) (agentprotocol.Result, error)

	mu       sync.Mutex
	said     []string
	sessions []*Session
	causes   []error
	logged   []string
}

func (r *side) note(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.said = append(r.said, fmt.Sprintf(format, args...))
}

func (r *side) log(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logged = append(r.logged, fmt.Sprintf(format, args...))
}

func (r *side) handler() Handler {
	return Handler{
		Starting: func(s *Session) {
			if r.starting != nil {
				r.starting(s)
			}
		},
		Started: func(ctx context.Context, s *Session) {
			r.mu.Lock()
			r.sessions = append(r.sessions, s)
			r.mu.Unlock()
			r.note("started")
			if r.started != nil {
				r.started(ctx, s)
			}
		},
		Received: func(ctx context.Context, s *Session, report agentprotocol.Report) {
			if r.received != nil {
				r.received(ctx, s, report)
			}
			switch m := report.(type) {
			case agentprotocol.JobEvent:
				r.note("event %d", m.Event.ID)
			default:
				r.note("%T", m)
			}
		},
		Answer: func(ctx context.Context, s *Session, params agentprotocol.Params) (agentprotocol.Result, error) {
			if r.answer == nil {
				return nil, &agentprotocol.Error{Kind: "unexpected", Message: "no answer to " + params.Method()}
			}
			return r.answer(ctx, s, params)
		},
		Ended: func(_ *Session, cause error) {
			r.mu.Lock()
			r.causes = append(r.causes, cause)
			r.mu.Unlock()
			r.note("ended")
		},
	}
}

// history is what the handler got, once everything waits.
func (r *side) history() []string {
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.said)
}

// logs are the lines the side logged, once everything waits.
func (r *side) logs() []string {
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.logged)
}

func (r *side) expect(t *testing.T, want ...string) {
	t.Helper()
	if got := r.history(); !slices.Equal(got, want) {
		t.Errorf("%s got %q, not %q", r.name, got, want)
	}
}

// session is the last session the side had.
func (r *side) session(t *testing.T) *Session {
	t.Helper()
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sessions) == 0 {
		t.Fatalf("%s has no session; it logged %q", r.name, r.logged)
	}
	return r.sessions[len(r.sessions)-1]
}

// cause is what ended the side's last ended session.
func (r *side) cause(t *testing.T) error {
	t.Helper()
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.causes) == 0 {
		t.Fatalf("no session of %s ended", r.name)
	}
	return r.causes[len(r.causes)-1]
}

// rig is a controller and what its handler got.
type rig struct {
	*Controller
	side
	stop func()
	// differs has the versions of agents that were refused.
	differs []int
}

func newRig(t *testing.T) *rig {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	r := &rig{side: side{name: "the controller"}, stop: stop}
	r.Controller = NewController(ctx, ControllerOptions{
		Version: "1.0.0", HostKey: newKey(t), Approved: approve, Handler: r.handler(), Logf: r.log,
		ProtocolDiffers: func(_ context.Context, _ Peer, version int) { r.differs = append(r.differs, version) },
	})
	t.Cleanup(func() { stop(); r.Wait() })
	return r
}

// agentRig is a running agent, what its handler got, and its connections.
type agentRig struct {
	side
	stop func()
	// dials are the times it dialed.
	mu    sync.Mutex
	dials []time.Time
	taps  []*tap
}

// newAgent runs an agent. set, when not nil, changes it before it dials.
func newAgent(t *testing.T, dial Dial, set func(*agentRig)) *agentRig {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	a := &agentRig{side: side{name: "the agent"}, stop: stop}
	if set != nil {
		set(a)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, AgentOptions{Hello: testHello, Handler: a.handler(), Logf: a.log, Dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
			a.mu.Lock()
			a.dials = append(a.dials, time.Now())
			a.mu.Unlock()
			conn, err := dial(ctx)
			if err != nil {
				return nil, err
			}
			tapped := &tap{ReadWriteCloser: conn}
			a.mu.Lock()
			a.taps = append(a.taps, tapped)
			a.mu.Unlock()
			return tapped, nil
		}})
	}()
	t.Cleanup(func() { stop(); <-done })
	return a
}

// tap is a connection that can lose all it carries without an error, as one
// over a dead network does.
type tap struct {
	io.ReadWriteCloser
	dead atomic.Bool
}

func (c *tap) Read(p []byte) (int, error) {
	for {
		n, err := c.ReadWriteCloser.Read(p)
		if err != nil || !c.dead.Load() {
			return n, err
		}
	}
}

func (c *tap) Write(p []byte) (int, error) {
	if c.dead.Load() {
		return len(p), nil
	}
	return c.ReadWriteCloser.Write(p)
}

func (a *agentRig) connection() *tap {
	synctest.Wait()
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.taps[len(a.taps)-1]
}

// dialed are the times the agent dialed.
func (a *agentRig) dialed() []time.Time {
	synctest.Wait()
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.dials)
}

// waits are the times between two dials.
func (a *agentRig) waits() []time.Duration {
	dials := a.dialed()
	var out []time.Duration
	for i := 1; i < len(dials); i++ {
		out = append(out, dials[i].Sub(dials[i-1]))
	}
	return out
}

func longText(size int) json.RawMessage {
	return json.RawMessage(`"` + strings.Repeat("x", size) + `"`)
}
