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
	// ProtocolDiffers, when not nil, is called with an approved host whose
	// agent speaks another version of the protocol. No session starts.
	ProtocolDiffers func(host string, version int)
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
	// sessions has each host's session, from its approval to its end.
	sessions map[string]*Session
	// candidates are the sessions whose approval is being looked up.
	candidates map[*Session]struct{}
	serving    sync.WaitGroup
}

// NewController returns a Controller that has no session. When ctx ends,
// every session ends with the goodbye shutting-down and no other starts.
func NewController(ctx context.Context, opts ControllerOptions) *Controller {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	return &Controller{ctx: ctx, opts: opts, sessions: map[string]*Session{}, candidates: map[*Session]struct{}{}}
}

// Session returns the running session of a host.
func (c *Controller) Session(host string) (*Session, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessions[host]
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
	for host, s := range c.sessions {
		if s.isOpen() {
			out = append(out, host)
		}
	}
	slices.Sort(out)
	return out
}

// End ends a host's session, and one that is about to start, with a goodbye that
// gives the reason. Called after an approval was taken back, it leaves the host
// without a session: one that starts later asks Approved after that. It does not
// wait for the Handler's calls to return.
func (c *Controller) End(host string, reason agentprotocol.Reason) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.sessions[host]; s != nil {
		s.end(&GoodbyeError{reason})
	}
	for s := range c.candidates {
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
			c.serve(host, controller, func() (bool, error) { return true, nil })
		}()
		return agent, nil
	}
}

// serve runs the session of one connection of a host to its end.
func (c *Controller) serve(host string, conn io.ReadWriteCloser, approved func() (bool, error)) {
	l := newLink(conn)
	defer l.close()
	hello, err := c.receiveHello(host, l)
	if err != nil {
		c.opts.Logf("menagerie: no session with host %s: %v", host, err)
		return
	}
	s := newSession(c.ctx, &GoodbyeError{agentprotocol.ShuttingDown}, agentprotocol.Controller, host, hello, l, c.opts.Handler, c.opts.Logf)
	welcome, err := agentprotocol.Encode(agentprotocol.Controller, agentprotocol.Welcome{ControllerVersion: c.opts.Version})
	if err != nil {
		s.end(err)
	}
	c.admit(s, approved)
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.sessions[host] == s {
			delete(c.sessions, host)
		}
	}()
	if s.live() {
		c.opts.Logf("menagerie: host %s is connected", host)
	}
	s.run(welcome)
	c.opts.Logf("menagerie: the session with host %s ended: %v", host, context.Cause(s.ctx))
}

// admit makes s its host's session once its approval is certain, and ends it
// otherwise. The approval can have been taken back since the key was accepted.
// While it is looked up s is a candidate, which End finds, so either the lookup
// or End sees that. The session before goes on until s is approved.
func (c *Controller) admit(s *Session, approved func() (bool, error)) {
	c.mu.Lock()
	c.candidates[s] = struct{}{}
	c.mu.Unlock()
	if ok, err := approved(); err != nil {
		s.end(err)
	} else if !ok {
		s.end(ErrNotApproved)
	}
	c.mu.Lock()
	delete(c.candidates, s)
	var before *Session
	if s.live() {
		before = c.sessions[s.host]
		c.sessions[s.host] = s
	}
	c.mu.Unlock()
	if before != nil {
		before.end(&GoodbyeError{agentprotocol.Replaced})
		<-before.finished
	}
}

// receiveHello reads an agent's first message. It reads the version before the
// rest, and refuses another one with a goodbye.
func (c *Controller) receiveHello(host string, l *link) (agentprotocol.Hello, error) {
	defer context.AfterFunc(c.ctx, l.close)()
	line, err := l.read()
	if err != nil {
		return agentprotocol.Hello{}, err
	}
	version, err := agentprotocol.HelloVersion(line)
	if err != nil {
		return agentprotocol.Hello{}, err
	}
	if version != agentprotocol.Version {
		if c.opts.ProtocolDiffers != nil {
			c.opts.ProtocolDiffers(host, version)
		}
		goodbye, _ := agentprotocol.Encode(agentprotocol.Controller, agentprotocol.Goodbye{Reason: agentprotocol.ProtocolDiffers})
		l.leave(goodbye)
		return agentprotocol.Hello{}, fmt.Errorf("its agent speaks version %d of the protocol and this controller %d", version, agentprotocol.Version)
	}
	message, err := agentprotocol.Decode(agentprotocol.Agent, line)
	if err != nil {
		return agentprotocol.Hello{}, err
	}
	return message.(agentprotocol.Hello), nil
}
