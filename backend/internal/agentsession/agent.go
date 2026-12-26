// ---
// relationships:
//   implements: [agent-protocol, controller-and-agents]
// ---

package agentsession

import (
	"context"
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
}

// Run keeps an agent's session with the controller until ctx ends. When a
// session ends, or none starts, it dials again after a wait that doubles from
// one second to one minute, and starts at one second again after a session.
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
			wait, said = firstWait, ""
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
	conn, err := opts.Dial(ctx)
	if err != nil {
		return false, err
	}
	l := newLink(conn)
	defer l.close()
	hello := opts.Hello()
	welcome, err := greet(ctx, l, hello)
	if err != nil {
		return false, err
	}
	opts.Logf("menagerie: connected to the controller, Menagerie %s", welcome.ControllerVersion)
	s := newSession(agentprotocol.Agent, "", hello, l, opts.Handler, opts.Logf)
	defer context.AfterFunc(ctx, func() { s.end(ctx.Err()) })()
	s.run(nil)
	return true, context.Cause(s.ctx)
}

// greet sends the hello and waits for the welcome.
func greet(ctx context.Context, l *link, hello agentprotocol.Hello) (agentprotocol.Welcome, error) {
	defer context.AfterFunc(ctx, l.close)()
	var none agentprotocol.Welcome
	line, err := agentprotocol.Encode(agentprotocol.Agent, hello)
	if err != nil {
		return none, err
	}
	if err := l.write(line); err != nil {
		return none, err
	}
	if line, err = l.read(); err != nil {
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
