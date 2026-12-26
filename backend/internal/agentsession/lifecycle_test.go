package agentsession

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// TestASilentSessionEnds has each side in a session with one that takes all it
// is sent and sends nothing.
func TestASilentSessionEnds(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		silent := func(t *testing.T, s *side) {
			t.Helper()
			time.Sleep(silenceLimit - time.Millisecond)
			s.expect(t, "started")
			time.Sleep(time.Millisecond)
			s.expect(t, "started", "ended")
			if err := s.cause(t); !errors.Is(err, ErrSilent) {
				t.Errorf("the session of %s ended with %v", s.name, err)
			}
		}
		c := newRig(t)
		p := dialPeer(t, over.dial(t, c.Controller, testHost))
		p.send(helloText)
		p.expect(welcomeText)
		go func() { _, _ = io.Copy(io.Discard, p.lines) }()
		silent(t, &c.side)
		if _, ok := c.Session(testHost); ok {
			t.Error("the host is still connected")
		}

		a := newAgent(t, over.script(t, func(p *peer) {
			p.read()
			p.send(welcomeText)
			p.expect("")
		}), nil)
		silent(t, &a.side)
		time.Sleep(firstWait)
		a.expect(t, "started", "ended", "started")
	})
}

// TestADeadNetworkIsNoticed has a session in which nothing happens for an
// hour, which its pings keep, and then loses all that its connection carries,
// without an error. The agent dials again.
func TestADeadNetworkIsNoticed(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		a := newAgent(t, over.dial(t, c.Controller, testHost), nil)
		time.Sleep(time.Hour)
		c.expect(t, "started")
		a.expect(t, "started")
		// The last pings and pongs just crossed.
		died := time.Now()
		a.connection().dead.Store(true)
		time.Sleep(silenceLimit + firstWait)
		c.expect(t, "started", "ended", "started")
		a.expect(t, "started", "ended", "started")
		if got := a.dialed()[1].Sub(died); got != silenceLimit+firstWait {
			t.Errorf("the agent dialed again after %v", got)
		}
	})
}

// TestASilentHandshakeEnds has each side wait for the other's first message.
func TestASilentHandshakeEnds(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		began := time.Now()
		p := dialPeer(t, over.dial(t, c.Controller, testHost))
		p.expect("")
		if got := time.Since(began); got != silenceLimit {
			t.Errorf("the controller waited %v for the hello", got)
		}

		closed := make(chan time.Duration, 1)
		a := newAgent(t, over.script(t, func(p *peer) {
			began := time.Now()
			p.read()
			p.expect("")
			select {
			case closed <- time.Since(began):
			default:
			}
		}), nil)
		if got := <-closed; got != silenceLimit {
			t.Errorf("the agent waited %v for the welcome", got)
		}
		a.expect(t)
	})
}

// TestASlowMessageIsNotSilence sends one message a piece at a time, for longer
// than a side may be silent.
func TestASlowMessageIsNotSilence(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		p := dialPeer(t, over.dial(t, c.Controller, testHost))
		p.send(helloText)
		p.expect(welcomeText)
		go func() { _, _ = io.Copy(io.Discard, p.lines) }()
		line, err := agentprotocol.Encode(agentprotocol.Agent, event(1))
		if err != nil {
			t.Fatal(err)
		}
		for piece := range slices.Chunk(line, 10) {
			_, _ = p.conn.Write(piece)
			time.Sleep(silenceLimit - time.Second)
		}
		c.expect(t, "started", "event 1")
	})
}

// TestTheAgentDialsAgain checks the waits: they double from one second to one
// minute, and start at one second again after a session.
func TestTheAgentDialsAgain(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		reach := over.dial(t, c.Controller, testHost)
		var down atomic.Bool
		down.Store(true)
		a := newAgent(t, func(ctx context.Context) (io.ReadWriteCloser, error) {
			if down.Load() {
				return nil, errors.New("connection refused")
			}
			return reach(ctx)
		}, nil)
		seconds := func(n ...int) []time.Duration {
			var out []time.Duration
			for _, s := range n {
				out = append(out, time.Duration(s)*time.Second)
			}
			return out
		}
		time.Sleep(5 * time.Minute)
		if got := a.waits(); !slices.Equal(got, seconds(1, 2, 4, 8, 16, 32, 60, 60, 60)) {
			t.Fatalf("waited %v", got)
		}
		if got := a.logs(); len(got) != 1 {
			t.Errorf("logged %q for one cause", got)
		}
		a.expect(t)
		down.Store(false)
		time.Sleep(time.Minute)
		a.expect(t, "started")
		down.Store(true)
		_ = a.connection().Close()
		closed := time.Now()
		time.Sleep(10 * time.Second)
		var got []time.Duration
		for _, at := range a.dialed() {
			if at.After(closed) {
				got = append(got, at.Sub(closed))
			}
		}
		if !slices.Equal(got, seconds(1, 1+2, 1+2+4)) {
			t.Errorf("dialed %v after the end of a session", got)
		}
		if logs := a.logs(); !strings.Contains(logs[len(logs)-1], "connection refused") {
			t.Errorf("logged %q", logs)
		}
	})
}

// TestANewSessionReplacesTheOneBefore dials twice as one host. The first
// session's last call returns before the second one's first is made.
func TestANewSessionReplacesTheOneBefore(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		slow := true
		c.received = func(ctx context.Context, _ *Session, _ agentprotocol.Report) {
			if slow {
				slow = false
				<-ctx.Done()
				time.Sleep(3 * time.Second)
			}
		}
		dial := over.dial(t, c.Controller, testHost)
		first := dialPeer(t, dial)
		first.send(helloText)
		first.expect(welcomeText)
		line, err := agentprotocol.Encode(agentprotocol.Agent, event(1))
		if err != nil {
			t.Fatal(err)
		}
		first.send(strings.TrimSpace(string(line)), strings.TrimSpace(string(line)))
		before := c.session(t)

		began := time.Now()
		second := dialPeer(t, dial)
		second.send(helloText)
		first.expect(`{"type":"goodbye","reason":"replaced"}`)
		first.close()
		second.expect(welcomeText)
		if got := time.Since(began); got != 3*time.Second {
			t.Errorf("the second session waited %v for the first", got)
		}
		c.expect(t, "started", "event 1", "ended", "started")
		if got, ok := c.Session(testHost); !ok || got == before || got != c.session(t) {
			t.Error("the host's session is not the second")
		}
		var cause *GoodbyeError
		if err := c.cause(t); !errors.As(err, &cause) || cause.Reason != agentprotocol.Replaced {
			t.Errorf("the first session ended with %v", err)
		}
		second.send(strings.TrimSpace(string(line)))
		c.expect(t, "started", "event 1", "ended", "started", "event 1")
	})
}

// TestADeadSessionIsReplacedAtOnce replaces a session whose network is dead,
// so that its goodbye arrives nowhere.
func TestADeadSessionIsReplacedAtOnce(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		dial := over.dial(t, c.Controller, testHost)
		dead := newAgent(t, dial, nil)
		dead.connection().dead.Store(true)
		began := time.Now()
		p := dialPeer(t, dial)
		p.send(helloText)
		p.expect(welcomeText)
		if got := time.Since(began); got != 0 {
			t.Errorf("the second session waited %v", got)
		}
		c.expect(t, "started", "ended", "started")
	})
}

// TestTwoHostsHaveASessionEach ends one of two.
func TestTwoHostsHaveASessionEach(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		b := newAgent(t, over.dial(t, c.Controller, "host-b"), nil)
		b.expect(t, "started")
		a := newAgent(t, over.dial(t, c.Controller, testHost), nil)
		a.expect(t, "started")
		if got := c.Hosts(); !slices.Equal(got, []string{testHost, "host-b"}) {
			t.Errorf("connected hosts %q", got)
		}
		c.End("host-b", agentprotocol.HostRemoved)
		a.expect(t, "started")
		b.expect(t, "started", "ended")
		if got := c.Hosts(); !slices.Equal(got, []string{testHost}) {
			t.Errorf("connected hosts %q", got)
		}
		c.End("host-c", agentprotocol.HostRemoved)
		var cause *GoodbyeError
		if err := b.cause(t); !errors.As(err, &cause) || cause.Reason != agentprotocol.HostRemoved {
			t.Errorf("the session of host-b ended with %v", err)
		}
	})
}

// TestTheControllerSaysGoodbye stops the controller while a session runs, and
// checks that Wait returns once the agent has the goodbye, or cannot get it.
func TestTheControllerSaysGoodbye(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		for _, gone := range []bool{false, true} {
			c := newRig(t)
			a := newAgent(t, over.dial(t, c.Controller, testHost), nil)
			a.expect(t, "started")
			if gone {
				a.connection().dead.Store(true)
			}
			began := time.Now()
			c.stop()
			c.Wait()
			if got, want := time.Since(began), map[bool]time.Duration{true: goodbyeLimit}[gone]; got != want {
				t.Errorf("the controller took %v to stop, with the agent gone: %v", got, gone)
			}
			c.expect(t, "started", "ended")
			var cause *GoodbyeError
			if err := c.cause(t); !errors.As(err, &cause) || cause.Reason != agentprotocol.ShuttingDown {
				t.Errorf("the session ended with %v", err)
			}
			if !gone {
				if err := a.cause(t); !errors.As(err, &cause) || cause.Reason != agentprotocol.ShuttingDown {
					t.Errorf("the agent's session ended with %v", err)
				}
			}
			time.Sleep(5 * time.Second)
			a.expect(t, "started", "ended")
			a.stop()
		}
	})
}

// TestAGoodbyeReachesAnAgentThatWrites ends a session while the agent is in
// the middle of a message the controller has not read.
func TestAGoodbyeReachesAnAgentThatWrites(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		a := newAgent(t, over.dial(t, c.Controller, testHost), nil)
		s := a.session(t)
		go func() {
			for id := int64(1); ; id++ {
				report := event(id)
				report.Event.Data = longText(1 << 20)
				if s.Send(t.Context(), report) != nil {
					return
				}
				c.side.mu.Lock()
				ready := len(c.said) > 2
				c.side.mu.Unlock()
				if ready {
					c.End(testHost, agentprotocol.HostRemoved)
				}
			}
		}()
		time.Sleep(goodbyeLimit)
		var cause *GoodbyeError
		if err := a.cause(t); !errors.As(err, &cause) || cause.Reason != agentprotocol.HostRemoved {
			t.Errorf("the agent's session ended with %v", err)
		}
	})
}

// TestTheAgentStops ends an agent. The controller sees the end at once.
func TestTheAgentStops(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		a := newAgent(t, over.dial(t, c.Controller, testHost), nil)
		a.expect(t, "started")
		a.stop()
		a.expect(t, "started", "ended")
		c.expect(t, "started", "ended")
		if len(c.Hosts()) != 0 {
			t.Errorf("connected hosts %q", c.Hosts())
		}
		time.Sleep(time.Hour)
		if got := a.dialed(); len(got) != 1 {
			t.Errorf("a stopped agent dialed at %v", got)
		}
	})
}

// TestAStopComesBeforeTheStart stops each side at the last moment before a
// session starts: the controller as the session it replaces ends, and the agent
// as the welcome arrives. Nothing starts, however the goroutines run.
func TestAStopComesBeforeTheStart(t *testing.T) {
	t.Parallel()
	for _, over := range transports {
		t.Run(over.name, func(t *testing.T) {
			t.Parallel()
			for range 20 {
				synctest.Test(t, func(t *testing.T) {
					c := newRig(t)
					dial := over.dial(t, c.Controller, testHost)
					first := dialPeer(t, dial)
					first.send(helloText)
					first.expect(welcomeText)
					c.received = func(ctx context.Context, _ *Session, _ agentprotocol.Report) {
						<-ctx.Done()
						c.stop()
					}
					line, err := agentprotocol.Encode(agentprotocol.Agent, event(1))
					if err != nil {
						t.Fatal(err)
					}
					first.send(strings.TrimSpace(string(line)))
					synctest.Wait()
					second := dialPeer(t, dial)
					second.send(helloText)
					first.expect(`{"type":"goodbye","reason":"replaced"}`)
					first.close()
					second.expect(`{"type":"goodbye","reason":"shutting-down"}`)
					second.close()
					c.Wait()
					c.expect(t, "started", "event 1", "ended")
				})
				synctest.Test(t, func(t *testing.T) {
					ctx, stop := context.WithCancel(context.Background())
					a := &side{name: "the agent"}
					dial := over.script(t, func(p *peer) {
						defer p.close()
						p.read()
						p.send(welcomeText)
						p.read()
					})
					Run(ctx, AgentOptions{Hello: testHello, Handler: a.handler(), Dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
						conn, err := dial(ctx)
						return stopsAfterRead{conn, stop}, err
					}})
					a.expect(t)
				})
			}
		})
	}
}

// stopsAfterRead calls stop once something was read.
type stopsAfterRead struct {
	io.ReadWriteCloser
	stop func()
}

func (s stopsAfterRead) Read(p []byte) (int, error) {
	n, err := s.ReadWriteCloser.Read(p)
	s.stop()
	return n, err
}

// TestNoSessionStartsAfterTheEnd dials a controller that stopped.
func TestNoSessionStartsAfterTheEnd(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		dial := over.dial(t, c.Controller, testHost)
		synctest.Wait()
		c.stop()
		c.Wait()
		if conn, err := dial(t.Context()); err == nil {
			_ = conn.Close()
			t.Error("a stopped controller takes a connection")
		}
		c.expect(t)
	})
}
