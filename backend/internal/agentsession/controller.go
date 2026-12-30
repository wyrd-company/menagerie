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

	watch watch
}

// Controller is the controller's side of the sessions of all hosts.
type Controller struct {
	ctx  context.Context
	opts ControllerOptions

	mu sync.Mutex
	// connections has the host of each connection, from the moment the agent said
	// who it is.
	connections map[*life]string
	// current has each host's session: the one approved last.
	current map[string]*Session
	// strangers are the connections whose agent is not approved yet, the oldest first.
	strangers []net.Conn
	// copies are those that two hosts may open, by their ID.
	copies  map[string]*expected
	serving sync.WaitGroup
}

// NewController returns a Controller that has no session. When ctx ends,
// every session ends with the goodbye shutting-down and no other starts.
func NewController(ctx context.Context, opts ControllerOptions) *Controller {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	return &Controller{ctx: ctx, opts: opts, connections: map[*life]string{}, current: map[string]*Session{}, copies: map[string]*expected{}}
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
// not wait for the calls under way to return.
func (c *Controller) End(host string, reason agentprotocol.Reason) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for l, of := range c.connections {
		if of == host {
			l.end(&GoodbyeError{reason})
		}
	}
}

// arrive begins the life of a connection of a host, which End finds from here
// on. leave ends it.
func (c *Controller) arrive(host string) *life {
	l := newLife(c.ctx, &GoodbyeError{agentprotocol.ShuttingDown}, c.opts.watch)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.connections[l] = host
	return l
}

func (c *Controller) leave(l *life) {
	l.end(ErrEnded)
	c.mu.Lock()
	defer c.mu.Unlock()
	host := c.connections[l]
	delete(c.connections, l)
	if s := c.current[host]; s != nil && s.life == l {
		delete(c.current, host)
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
			l := c.arrive(host)
			defer c.leave(l)
			c.serve(l, Peer{Name: host}, controller, func(context.Context, Peer) (bool, error) { return true, nil })
		}()
		return pipeLines{agent, c, host}, nil
	}
}

// serve runs the session of one connection to its end.
func (c *Controller) serve(l *life, peer Peer, conn io.ReadWriteCloser, approved func(context.Context, Peer) (bool, error)) {
	s := newSession(l, agentprotocol.Controller, peer.Name, conn, c.opts.Handler, c.opts.Logf)
	s.key = peer.Fingerprint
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
	var version int
	if err := s.take(stepHello, func() (err error) { version, err = s.awaitHello(); return err }); err != nil {
		return err
	}
	// The approval can have been taken back since the key was accepted. Either
	// this sees it, or End finds the connection.
	if err := s.take(stepApproval, func() error {
		ok, err := approved(s.ctx, peer)
		if err == nil && !ok {
			err = ErrNotApproved
		}
		return err
	}); err != nil {
		return err
	}
	if version != agentprotocol.Version {
		return s.take(stepVersion, func() error {
			if c.opts.ProtocolDiffers != nil {
				c.opts.ProtocolDiffers(s.ctx, peer, version)
			}
			return fmt.Errorf("its agent speaks version %d of the protocol and this controller %d: %w", version, agentprotocol.Version, &GoodbyeError{agentprotocol.ProtocolDiffers})
		})
	}
	return s.take(stepReplacement, func() error { c.replace(s); return nil })
}

// awaitHello reads an agent's first line and returns its version of the
// protocol. It reads the version before the rest, which another one can have
// changed. Before that line there is nobody to say goodbye to, so an end closes
// the connection.
func (s *Session) awaitHello() (version int, err error) {
	defer context.AfterFunc(s.ctx, s.link.close)()
	line, err := s.link.readLine()
	if err != nil {
		return 0, err
	}
	version, err = agentprotocol.HelloVersion(line)
	if err != nil || version != agentprotocol.Version {
		return version, err
	}
	message, err := agentprotocol.Decode(agentprotocol.Agent, line)
	if err != nil {
		return 0, err
	}
	s.hello = message.(agentprotocol.Hello)
	return version, nil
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
