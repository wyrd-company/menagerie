// ---
// relationships:
//   implements: agent-protocol
//   references: controller-and-agents
// ---

package agentsession

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

const (
	// pingEvery is the time between two pings of a side.
	pingEvery = 15 * time.Second
	// silenceLimit is how long a side waits for a byte before it ends the
	// session. A long message arrives in many pieces, so a slow one is not
	// silence.
	silenceLimit = 45 * time.Second
	// goodbyeLimit is how long the controller leaves a connection open for its
	// goodbye to arrive. The agent closes it when it has read it.
	goodbyeLimit = 5 * time.Second
)

// ErrSilent means the other side sent nothing for 45 seconds.
var ErrSilent = errors.New("the other side was silent for 45 seconds")

// link carries lines over a connection and closes it when it falls silent.
type link struct {
	conn    io.ReadWriteCloser
	lines   *bufio.Reader
	silence *time.Timer
	silent  atomic.Bool
	once    sync.Once
}

func newLink(conn io.ReadWriteCloser) *link {
	l := &link{conn: conn}
	l.lines = bufio.NewReaderSize(l, 64<<10)
	l.silence = time.AfterFunc(silenceLimit, func() {
		l.silent.Store(true)
		l.shut()
	})
	return l
}

// Read is the connection's, and says that the other side is there.
func (l *link) Read(p []byte) (int, error) {
	n, err := l.conn.Read(p)
	if n > 0 {
		l.silence.Reset(silenceLimit)
	}
	return n, err
}

func (l *link) read() ([]byte, error) {
	line, err := agentprotocol.ReadLine(l.lines)
	return line, l.failure(err)
}

func (l *link) write(line []byte) error {
	_, err := l.conn.Write(line)
	return l.failure(err)
}

func (l *link) failure(err error) error {
	switch {
	case err == nil, errors.Is(err, agentprotocol.ErrTooLarge):
		return err
	case l.silent.Load():
		return ErrSilent
	default:
		return fmt.Errorf("the connection closed: %w", err)
	}
}

// close ends every read and write.
func (l *link) close() {
	l.silence.Stop()
	l.shut()
}

func (l *link) shut() { l.once.Do(func() { _ = l.conn.Close() }) }

// leave writes a goodbye and closes the connection once the other side has.
func (l *link) leave(goodbye []byte) {
	defer time.AfterFunc(goodbyeLimit, l.close).Stop()
	defer l.close()
	if l.write(goodbye) == nil {
		l.drain()
	}
}

// drain reads until the connection closes.
func (l *link) drain() { _, _ = io.Copy(io.Discard, l.lines) }
