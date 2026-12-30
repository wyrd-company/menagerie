// ---
// relationships:
//   implements: [agent-protocol, workspace-moves]
//   references: copy-a-moving-workspace-through-the-controller
// ---

package agentsession

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"golang.org/x/crypto/ssh"
)

// copyChannel is the SSH channel that carries the bytes of one side of a copy.
const copyChannel = "menagerie-copy"

// ErrNoCopy means that the controller expects no copy with that ID from this host.
var ErrNoCopy = errors.New("the controller expects no such copy from this host")

// Stream carries the bytes of one side of a copy. An ssh.Channel is one.
type Stream interface {
	io.ReadWriteCloser
	// CloseWrite tells the other side that no more comes. It can still send.
	CloseWrite() error
}

// opensCopies is a connection that can carry copies beside its session.
type opensCopies interface {
	openCopy(ctx context.Context, id string) (Stream, error)
}

// wrapsConnection is a connection over another one, as the network of a test is.
type wrapsConnection interface{ Unwrap() io.ReadWriteCloser }

// OpenCopy opens the agent's side of the copy with an ID, which the controller joins with that
// of the other host. It is closed when that one is, and when the session's connection ends.
func (s *Session) OpenCopy(ctx context.Context, id string) (Stream, error) {
	if err := s.carries(); err != nil {
		return nil, err
	}
	under := s.link.conn
	for wrapped, ok := under.(wrapsConnection); ok; wrapped, ok = under.(wrapsConnection) {
		under = wrapped.Unwrap()
	}
	conn, ok := under.(opensCopies)
	if !ok {
		return nil, errors.New("this connection carries no copies")
	}
	return conn.openCopy(ctx, id)
}

func (s sshLines) openCopy(_ context.Context, id string) (Stream, error) {
	channel, requests, err := s.conn.OpenChannel(copyChannel, []byte(id))
	var refused *ssh.OpenChannelError
	if errors.As(err, &refused) {
		return nil, fmt.Errorf("%w: %s", ErrNoCopy, refused.Message)
	}
	if err != nil {
		return nil, err
	}
	go ssh.DiscardRequests(requests)
	return channel, nil
}

// pipeLines are the session of the agent in the controller's process.
type pipeLines struct {
	io.ReadWriteCloser
	c    *Controller
	host string
}

func (p pipeLines) openCopy(_ context.Context, id string) (Stream, error) {
	agent, controller := memoryStreams()
	if err := p.c.meetCopy(p.host, id, func() (Stream, error) { return controller, nil }); err != nil {
		return nil, err
	}
	return agent, nil
}

// expected is a copy whose two sides are to come.
type expected struct {
	id string
	// hosts are those whose side has not come.
	hosts map[string]bool
	came  []Stream
	over  bool
}

// ExpectCopy lets the two hosts of a move open the copy with this ID, each once, and joins them.
// The returned function ends it, whether they have come or not: both streams are closed.
func (c *Controller) ExpectCopy(id, source, destination string) (end func()) {
	e := &expected{id: id, hosts: map[string]bool{source: true, destination: true}}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.copies[id] = e
	return func() {
		c.mu.Lock()
		if c.copies[id] == e {
			delete(c.copies, id)
		}
		e.over = true
		came := e.came
		c.mu.Unlock()
		for _, stream := range came {
			_ = stream.Close()
		}
	}
}

// meetCopy takes a host's side of a copy, which accept opens, and joins the two once both are there.
func (c *Controller) meetCopy(host, id string, accept func() (Stream, error)) error {
	c.mu.Lock()
	e := c.copies[id]
	if e == nil || !e.hosts[host] {
		c.mu.Unlock()
		return ErrNoCopy
	}
	delete(e.hosts, host)
	c.mu.Unlock()
	stream, err := accept()
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.over {
		_ = stream.Close()
		return ErrNoCopy
	}
	if e.came = append(e.came, stream); len(e.came) == 2 {
		go join(e.came[0], e.came[1])
	}
	return nil
}

// join carries bytes both ways until both sides have said that no more comes, or one fails, and
// closes both then.
func join(a, b Stream) {
	var wg sync.WaitGroup
	closed := sync.OnceFunc(func() { _, _ = a.Close(), b.Close() })
	carry := func(to, from Stream) {
		if _, err := io.CopyBuffer(struct{ io.Writer }{to}, struct{ io.Reader }{from}, make([]byte, 256<<10)); err != nil || to.CloseWrite() != nil {
			closed()
		}
	}
	wg.Go(func() { carry(a, b) })
	wg.Go(func() { carry(b, a) })
	wg.Wait()
	closed()
}

// takeChannels takes the copies that an agent opens beside its session, and refuses every other
// channel.
func (c *Controller) takeChannels(host string, channels <-chan ssh.NewChannel) {
	for channel := range channels {
		if channel.ChannelType() != copyChannel {
			_ = channel.Reject(ssh.UnknownChannelType, "")
			continue
		}
		accepted := false
		if err := c.meetCopy(host, string(channel.ExtraData()), func() (Stream, error) {
			accepted = true
			stream, requests, err := channel.Accept()
			if err != nil {
				return nil, err
			}
			go ssh.DiscardRequests(requests)
			return stream, nil
		}); err != nil && !accepted {
			_ = channel.Reject(ssh.Prohibited, err.Error())
		}
	}
}

// memoryStreams are the two ends of a stream in this process.
func memoryStreams() (Stream, Stream) {
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	return memoryStream{ar, aw}, memoryStream{br, bw}
}

type memoryStream struct {
	*io.PipeReader
	*io.PipeWriter
}

func (m memoryStream) CloseWrite() error { return m.PipeWriter.Close() }
func (m memoryStream) Close() error {
	return errors.Join(m.PipeWriter.Close(), m.PipeReader.Close())
}
