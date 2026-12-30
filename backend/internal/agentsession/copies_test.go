// ---
// relationships:
//   validates: [agent-protocol, workspace-moves]
// ---

package agentsession

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"testing"
	"time"
)

const (
	copyA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	copyB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// copying is a controller with a host over the network and one in its own process.
func copying(t *testing.T) (c *rig, far, near *Session) {
	t.Helper()
	c, address := listen(t, &approvals{answer: func(int, Peer) (bool, error) { return true, nil }})
	session := func(host string, dial Dial) *Session {
		a := &side{name: host}
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			Run(ctx, AgentOptions{Dial: dial, Hello: testHello, Handler: a.handler(), Logf: a.log})
		}()
		t.Cleanup(func() { stop(); <-done })
		eventually(t, "the session of "+host, a.has("started"))
		return a.last()
	}
	return c, session("far", c.agent(t, address, "far").Dial), session("near", c.Pipe("near"))
}

func (r *side) last() *Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[len(r.sessions)-1]
}

func TestTheControllerJoinsTheTwoSidesOfACopy(t *testing.T) {
	t.Parallel()
	c, far, near := copying(t)
	end := c.ExpectCopy(copyA, "far", "near")
	defer end()
	a, err := far.OpenCopy(t.Context(), copyA)
	if err != nil {
		t.Fatal(err)
	}
	b, err := near.OpenCopy(t.Context(), copyA)
	if err != nil {
		t.Fatal(err)
	}
	sent := make([]byte, 5<<20)
	_, _ = rand.Read(sent)
	for _, way := range []struct{ from, to Stream }{{a, b}, {b, a}} {
		go func() {
			_, _ = way.from.Write(sent)
			_ = way.from.CloseWrite()
		}()
		if got, err := io.ReadAll(way.to); err != nil || !bytes.Equal(got, sent) {
			t.Fatalf("%d bytes came, %v", len(got), err)
		}
	}
	if _, err := far.OpenCopy(t.Context(), copyA); !errors.Is(err, ErrNoCopy) {
		t.Errorf("a copy was opened twice: %v", err)
	}
}

func TestOnlyACopyThatIsExpectedOpens(t *testing.T) {
	t.Parallel()
	c, far, near := copying(t)
	defer c.ExpectCopy(copyA, "far", "another")()
	if _, err := near.OpenCopy(t.Context(), copyA); !errors.Is(err, ErrNoCopy) {
		t.Errorf("a host opened the copy of others: %v", err)
	}
	if _, err := far.OpenCopy(t.Context(), copyB); !errors.Is(err, ErrNoCopy) {
		t.Errorf("a copy that nobody expects was opened: %v", err)
	}
	c.ExpectCopy(copyB, "far", "near")()
	if _, err := far.OpenCopy(t.Context(), copyB); !errors.Is(err, ErrNoCopy) {
		t.Errorf("a copy that is over was opened: %v", err)
	}
}

func TestACopyEndsOnBothSides(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]func(a, b Stream, far *Session, end func()){
		"a side closes":          func(a, _ Stream, _ *Session, _ func()) { _ = a.Close() },
		"the other side closes":  func(_, b Stream, _ *Session, _ func()) { _ = b.Close() },
		"the controller ends it": func(_, _ Stream, _ *Session, end func()) { end() },
		"the connection is lost": func(_, _ Stream, far *Session, _ func()) { _ = far.link.conn.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, far, near := copying(t)
			end := c.ExpectCopy(copyA, "far", "near")
			a, err := far.OpenCopy(t.Context(), copyA)
			if err != nil {
				t.Fatal(err)
			}
			b, err := near.OpenCopy(t.Context(), copyA)
			if err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{}, 2)
			for _, s := range []Stream{a, b} {
				go func() {
					// A copy both reads and writes.
					go func() {
						for {
							if _, err := s.Write(make([]byte, 1024)); err != nil {
								return
							}
						}
					}()
					_, _ = io.Copy(io.Discard, s)
					_ = s.Close()
					ended <- struct{}{}
				}()
			}
			stop(a, b, far, end)
			for range 2 {
				select {
				case <-ended:
				case <-time.After(10 * time.Second):
					t.Fatal("a side of the copy goes on")
				}
			}
		})
	}
}
