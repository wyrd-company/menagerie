// ---
// relationships:
//   implements: [agent-protocol, controller-and-agents]
//   references: controller-commands-every-host
// ---

package agentsession

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// ControllerOptions configure a Controller.
type ControllerOptions struct {
	// Version is Menagerie's version, which the agents are told.
	Version string
	// HostKey is the key agents pin. Serve needs it.
	HostKey ssh.Signer
	// Approved reports whether peer's key is approved for its name. It is
	// called with each agent that dials over SSH, which has proved that it has
	// the key, and again when its hello arrived. For an agent it refuses it has
	// all there is to know of a pending one, and no session starts. An error
	// refuses the agent too. A running session of the same host goes on unless
	// both calls approve. Serve needs it.
	Approved func(ctx context.Context, peer Peer) (bool, error)
	// ProtocolDiffers, when not nil, is called with an agent that both calls of
	// Approved approved and that speaks another version of the protocol. No
	// session starts, and a running one of the same host goes on. Record it for
	// peer's fingerprint, not for its name alone: the host can have got another
	// key since.
	ProtocolDiffers func(ctx context.Context, peer Peer, version int)
	Handler         Handler
	// Logf, when not nil, gets one line for each session that starts, ends or
	// is refused.
	Logf func(format string, args ...any)
}

// Controller is the controller's side of the sessions of all hosts.
type Controller struct {
	ctx  context.Context
	opts ControllerOptions

	mu sync.Mutex
	// connections are the sessions of all connections, from before their hello.
	connections map[*Session]struct{}
	// current has each host's session: the one approved last.
	current map[string]*Session
	serving sync.WaitGroup
}

// NewController returns a Controller that has no session. When ctx ends,
// every session ends with the goodbye shutting-down and no other starts.
func NewController(ctx context.Context, opts ControllerOptions) *Controller {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	return &Controller{ctx: ctx, opts: opts, connections: map[*Session]struct{}{}, current: map[string]*Session{}}
}

// Session returns the running session of a host.
func (c *Controller) Session(host string) (*Session, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.current[host]
	if s == nil || !s.isOpen() {
		return nil, false
	}
	return s, true
}

// Hosts are the names of the hosts with a running session, in order.
func (c *Controller) Hosts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for host, s := range c.current {
		if s.isOpen() {
			out = append(out, host)
		}
	}
	slices.Sort(out)
	return out
}

// End ends a host's session and every connection of it that could become one,
// with a goodbye that gives the reason. Take an approval back first and call End
// then: a connection that End does not find asks Approved afterwards. It does
// not wait for the Handler's calls to return.
func (c *Controller) End(host string, reason agentprotocol.Reason) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for s := range c.connections {
		if s.host == host {
			s.end(&GoodbyeError{reason})
		}
	}
}

// Wait waits, after the Controller's context ended, until every session has.
func (c *Controller) Wait() {
	<-c.ctx.Done()
	// begin refuses from here on, and its lock says that none is half begun.
	c.begin()
	c.serving.Wait()
}

// begin counts one more connection, unless the controller is shutting down.
func (c *Controller) begin() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return false
	}
	c.serving.Add(1)
	return true
}

// Pipe returns a Dial for the agent in this process, which is on host. That
// agent needs no key and no approval.
func (c *Controller) Pipe(host string) Dial {
	return func(context.Context) (io.ReadWriteCloser, error) {
		if !c.begin() {
			return nil, &GoodbyeError{agentprotocol.ShuttingDown}
		}
		agent, controller := net.Pipe()
		go func() {
			defer c.serving.Done()
			c.serve(Peer{Name: host}, controller, func(context.Context, Peer) (bool, error) { return true, nil })
		}()
		return agent, nil
	}
}

// serve runs the session of one connection to its end.
func (c *Controller) serve(peer Peer, conn io.ReadWriteCloser, approved func(context.Context, Peer) (bool, error)) {
	s := newSession(c.ctx, &GoodbyeError{agentprotocol.ShuttingDown}, agentprotocol.Controller, peer.Name, conn, c.opts.Handler, c.opts.Logf)
	c.mu.Lock()
	c.connections[s] = struct{}{}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.connections, s)
		if c.current[s.host] == s {
			delete(c.current, s.host)
		}
	}()
	if err := c.admit(s, peer, approved); err != nil {
		s.end(err)
	}
	welcome, err := agentprotocol.Encode(agentprotocol.Controller, agentprotocol.Welcome{ControllerVersion: c.opts.Version})
	if err != nil {
		s.end(err)
	}
	s.run(welcome, fmt.Sprintf("host %s is connected", s.host))
	c.opts.Logf("menagerie: the connection of host %s ended: %v", s.host, s.cause())
}

// admit takes the steps from the hello to the session's place as its host's.
// Its error ends the session, unless something else has.
func (c *Controller) admit(s *Session, peer Peer, approved func(context.Context, Peer) (bool, error)) error {
	line, err := s.awaitHello()
	if err != nil {
		return err
	}
	version, err := agentprotocol.HelloVersion(line)
	if err != nil {
		return err
	}
	// The version is read before the rest, which another one can have changed.
	if version == agentprotocol.Version {
		message, err := agentprotocol.Decode(agentprotocol.Agent, line)
		if err != nil {
			return err
		}
		s.hello = message.(agentprotocol.Hello)
	}
	// The approval can have been taken back since the key was accepted. Either
	// this sees it, or End finds the session.
	var ok bool
	s.take(func() { ok, err = approved(s.ctx, peer) })
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotApproved
	}
	if version != agentprotocol.Version {
		s.take(func() {
			if c.opts.ProtocolDiffers != nil {
				c.opts.ProtocolDiffers(s.ctx, peer, version)
			}
		})
		return fmt.Errorf("its agent speaks version %d of the protocol and this controller %d: %w", version, agentprotocol.Version, &GoodbyeError{agentprotocol.ProtocolDiffers})
	}
	s.take(func() { c.replace(s) })
	return nil
}

// awaitHello reads an agent's first line. Before that there is nobody to say
// goodbye to, so an end closes the connection.
func (s *Session) awaitHello() ([]byte, error) {
	defer context.AfterFunc(s.ctx, s.link.close)()
	return s.link.readLine()
}

// replace makes s its host's session, ends the one before and waits until its
// last call returned.
func (c *Controller) replace(s *Session) {
	c.mu.Lock()
	before := c.current[s.host]
	c.current[s.host] = s
	c.mu.Unlock()
	if before != nil {
		before.end(&GoodbyeError{agentprotocol.Replaced})
		<-before.finished
	}
}
