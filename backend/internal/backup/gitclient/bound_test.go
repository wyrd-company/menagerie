package gitclient

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/proxy"
)

// dials connects as go-git's SSH transport does with the options of a transfer.
func dials(t *testing.T, proxyURL, address string) (net.Conn, error) {
	t.Helper()
	u, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	d, err := proxy.FromURL(u, proxy.Direct)
	if err != nil {
		return nil, err
	}
	return d.(proxy.ContextDialer).DialContext(context.Background(), "tcp", address)
}

// late is a context whose end has not reached those that were made of it.
type late struct {
	context.Context
	over *atomic.Bool
}

func (l late) Err() error {
	if l.over.Load() {
		return context.Canceled
	}
	return l.Context.Err()
}

// TestABoundConnectionSendsNothingAfterItsContext has a host that takes nothing until the transfer
// was given up. What it finds then breaks off: the rest was not sent, and the host knows that
// nothing more comes. A connection that ends by itself is whole.
func TestABoundConnectionSendsNothingAfterItsContext(t *testing.T) {
	var over atomic.Bool
	for name, ends := range map[string]func(conn net.Conn, cancel, release func()){
		"given up": func(_ net.Conn, cancel, _ func()) { cancel() },
		// The transport closes it before the end of the context does.
		"given up and closed": func(conn net.Conn, cancel, _ func()) {
			conn.(*connection).stop()
			cancel()
			_ = conn.Close()
		},
		// And before that end has reached the transfer.
		"given up and closed at once": func(conn net.Conn, _, _ func()) {
			over.Store(true)
			_ = conn.Close()
		},
		"left open": func(_ net.Conn, _, release func()) { release() },
		"over":      nil,
	} {
		given := ends != nil
		t.Run(name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			over.Store(false)
			options, release := Bound(late{ctx, &over})
			conn, err := dials(t, options.URL, listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			host, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer host.Close()
			sent, piece := 0, make([]byte, 64<<10)
			for {
				_ = conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
				n, err := conn.Write(piece)
				if sent += n; err != nil {
					break
				}
			}
			if given {
				ends(conn, cancel, release)
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				if _, err := conn.Read(piece); !errors.Is(err, net.ErrClosed) {
					t.Errorf("the connection is not closed: %v", err)
				}
			} else {
				_ = conn.Close()
				// Its transfer is over, so nothing is left to do.
				cancel()
			}
			_ = host.SetReadDeadline(time.Now().Add(10 * time.Second))
			got, err := io.Copy(io.Discard, host)
			// All of it can have come before the end: then it breaks off after that.
			if given && !errors.Is(err, syscall.ECONNRESET) {
				t.Errorf("the host gets %d of %d bytes, and then %v", got, sent, err)
			}
			if !given && (err != nil || got != int64(sent)) {
				t.Errorf("the host gets %d of %d bytes, %v", got, sent, err)
			}
			release()
			if _, err := dials(t, options.URL, listener.Addr().String()); err == nil {
				t.Error("a transfer that is over connects again")
			}
		})
	}
}

func TestABoundConnectionIsNotMadeAfterItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	options, release := Bound(ctx)
	defer release()
	if _, err := dials(t, options.URL, "127.0.0.1:1"); !errors.Is(err, context.Canceled) {
		t.Errorf("it comes to %v", err)
	}
}
