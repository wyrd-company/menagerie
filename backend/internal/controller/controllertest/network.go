// ---
// relationships:
//   implements: controller-and-agents
// ---

package controllertest

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
)

// Network is what an agent reaches its controller over. A test cuts it, and has
// it lose one line together with the connection. The zero Network reaches no
// controller.
type Network struct {
	// Name is the host of the agent, Host when it is "".
	Name string

	mu         sync.Mutex
	controller *controller.Controller
	cut        bool
	conn       *conn
	// dialed is how many connections the agent has made, and atCut how many it
	// had before the last cut.
	dialed, atCut int
	// lost says which line is lost next, nil for none.
	lost func(from agentprotocol.Side, text []byte) bool
	sent []line
}

type line struct {
	from agentprotocol.Side
	text []byte
}

var errCut = errors.New("the network is cut")

// Reach has the agent's next connections reach c, nil for none.
func (n *Network) Reach(c *controller.Controller) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.controller = c
}

// Dial is the agent's.
func (n *Network) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cut || n.controller == nil {
		return nil, errCut
	}
	pipe, err := n.controller.Pipe(cmp.Or(n.Name, Host))(ctx)
	if err != nil {
		return nil, err
	}
	n.dialed++
	n.conn = &conn{network: n, pipe: pipe, lines: bufio.NewReaderSize(pipe, 64<<10), closed: make(chan struct{})}
	return n.conn, nil
}

// Cut ends the connection. No other is made until Restore.
func (n *Network) Cut() {
	n.mu.Lock()
	n.cut, n.atCut = true, n.dialed
	c := n.conn
	n.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// Reconnect restores the network after a Cut and waits until the agent has
// connected again, a second or more later.
func (n *Network) Reconnect(t testing.TB, c *controller.Controller) {
	t.Helper()
	n.Restore()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		n.mu.Lock()
		again := n.dialed > n.atCut
		n.mu.Unlock()
		if again {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent does not dial again")
		}
	}
	if err := c.AwaitHost(t.Context(), cmp.Or(n.Name, Host)); err != nil {
		t.Fatal(err)
	}
}

// Restore lets the agent connect again.
func (n *Network) Restore() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.cut = false
}

// Hold has the agent read nothing more over the present connection until release is
// called. The controller's next line leaves it still, and the one after that keeps its
// writer, as a slow connection does.
func (n *Network) Hold() (release func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	held := make(chan struct{})
	n.conn.held = held
	return sync.OnceFunc(func() { close(held) })
}

// Lose ends the connection in place of the next line that from sends with one of
// the texts in it, which does not arrive. No other connection is made until
// Restore.
func (n *Network) Lose(from agentprotocol.Side, texts ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lost = func(by agentprotocol.Side, sent []byte) bool {
		return by == from && slices.ContainsFunc(texts, func(text string) bool { return bytes.Contains(sent, []byte(text)) })
	}
}

// Sent are the lines that from sent with text in them, lost ones included, in
// order.
func (n *Network) Sent(from agentprotocol.Side, text string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []string
	for _, l := range n.sent {
		if l.from == from && bytes.Contains(l.text, []byte(text)) {
			out = append(out, string(l.text))
		}
	}
	return out
}

// passes records a line, and says whether it arrives.
func (n *Network) passes(from agentprotocol.Side, text []byte) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, line{from, bytes.Clone(text)})
	if n.lost == nil || !n.lost(from, text) {
		return true
	}
	n.lost, n.cut = nil, true
	return false
}

// conn is the agent's end.
type conn struct {
	network *Network
	pipe    io.ReadWriteCloser
	lines   *bufio.Reader
	rest    []byte
	// held keeps every line from the agent until it is closed, nil for none. closed is
	// when the connection is, by this side.
	held, closed chan struct{}
	once         sync.Once
}

// Unwrap is the connection that the copies beside the session go over. They are not lost with a
// line, and end when the agent ends them.
func (c *conn) Unwrap() io.ReadWriteCloser { return c.pipe }

func (c *conn) Write(p []byte) (int, error) {
	if !c.network.passes(agentprotocol.Agent, p) {
		_ = c.pipe.Close()
		return 0, errCut
	}
	return c.pipe.Write(p)
}

func (c *conn) Read(p []byte) (int, error) {
	if len(c.rest) == 0 {
		text, err := c.lines.ReadBytes('\n')
		if err != nil {
			return 0, err
		}
		c.network.mu.Lock()
		held := c.held
		c.network.mu.Unlock()
		if held != nil {
			select {
			case <-held:
			case <-c.closed:
				return 0, errCut
			}
		}
		if !c.network.passes(agentprotocol.Controller, text) {
			_ = c.pipe.Close()
			return 0, errCut
		}
		c.rest = text
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

// Close closes the pipe before a held reader goes on, which would take one more line.
func (c *conn) Close() error {
	err := c.pipe.Close()
	c.once.Do(func() { close(c.closed) })
	return err
}
