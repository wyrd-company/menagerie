// ---
// relationships:
//   implements: [agent-protocol, controller-and-agents]
// ---

package agentsession

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

const (
	// firstWait and lastWait bound the wait before an agent dials again, which
	// doubles from one to the other.
	firstWait = time.Second
	lastWait  = time.Minute
)

// Dial opens a connection to the controller that carries a session's lines.
type Dial func(ctx context.Context) (io.ReadWriteCloser, error)

// AgentOptions configure an agent's side.
type AgentOptions struct {
	// Dial reaches the controller: SSH's Dial, or Controller.Pipe.
	Dial Dial
	// Hello is asked for before each session, for what the agent has then.
	Hello   func() agentprotocol.Hello
	Handler Handler
	// Logf, when not nil, gets one line for each session that starts, and one
	// for what keeps the agent from the controller each time that changes.
	Logf func(format string, args ...any)

	watch watch
}

// Run keeps an agent's session with the controller until ctx ends. When a
// session ends, or none starts, it dials again after a wait that doubles from
// one second to one minute, and starts at one second again after a session. After one
// that another connection of the host replaced it does not start again: two agents that
// have one key would end each other's session every second.
func Run(ctx context.Context, opts AgentOptions) {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	wait, said := firstWait, ""
	for {
		welcomed, err := connect(ctx, opts)
		if ctx.Err() != nil {
			return
		}
		if welcomed {
			said = ""
		}
		var told *GoodbyeError
		if welcomed && !(errors.As(err, &told) && told.Reason == agentprotocol.Replaced) {
			wait = firstWait
		}
		if text := err.Error(); text != said {
			opts.Logf("menagerie: not connected to the controller, dialing again: %s", text)
			said = text
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, lastWait)
	}
}

// connect dials once and runs the session to its end. welcomed says that the
// controller accepted it.
func connect(ctx context.Context, opts AgentOptions) (welcomed bool, err error) {
	l := newLife(ctx, context.Canceled, opts.watch)
	var conn io.ReadWriteCloser
	if err := l.take(stepDial, func() (err error) { conn, err = opts.Dial(l.ctx); return err }); err != nil {
		l.end(err)
		return false, err
	}
	s := newSession(l, agentprotocol.Agent, "", conn, opts.Handler, opts.Logf)
	var welcome agentprotocol.Welcome
	welcomed = s.goesOn(stepHello, func() (err error) { welcome, err = s.greet(opts.Hello); return err })
	s.run(nil, "connected to the controller, Menagerie "+welcome.ControllerVersion)
	return welcomed, s.cause()
}

// greet sends the hello and waits for the welcome.
func (s *Session) greet(hello func() agentprotocol.Hello) (agentprotocol.Welcome, error) {
	var none agentprotocol.Welcome
	s.hello = hello()
	line, err := agentprotocol.Encode(agentprotocol.Agent, s.hello)
	if err != nil {
		return none, err
	}
	if err := s.link.write(line); err != nil {
		return none, err
	}
	if line, err = s.link.readLine(); err != nil {
		return none, err
	}
	message, err := agentprotocol.Decode(agentprotocol.Controller, line)
	if err != nil {
		return none, err
	}
	switch m := message.(type) {
	case agentprotocol.Welcome:
		return m, nil
	case agentprotocol.Goodbye:
		return none, &GoodbyeError{m.Reason}
	default:
		return none, &agentprotocol.InvalidError{Path: "/type", Problem: "a message before the welcome"}
	}
}
