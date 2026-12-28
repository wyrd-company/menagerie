// ---
// relationships:
//   implements: menagerie
// ---

package gitclient

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"golang.org/x/net/proxy"
)

// boundScheme is the scheme of a proxy that is none: go-git's SSH transport dials through what is
// registered for it, and that dials for the transfer that the rest of the URL names.
const boundScheme = "menagerie-transfer"

// bound has each transfer that runs, by its name.
var (
	bound sync.Map
	names atomic.Int64
)

func init() {
	proxy.RegisterDialerType(boundScheme, func(u *url.URL, _ proxy.Dialer) (proxy.Dialer, error) {
		transfer, ok := bound.Load(u.Host)
		if !ok {
			return nil, errors.New("the transfer is over")
		}
		return transfer.(dialer), nil
	})
}

// Bound gives the options with which a push, a fetch or a list over SSH ends when ctx does,
// wherever it is: as it connects, in the handshake, and while it waits for the host. go-git's SSH
// transport takes no context for the first two, no limit on either and no dialer, but it takes a
// proxy. release forgets the transfer once it is over, and closes what go-git left open.
func Bound(ctx context.Context) (options transport.ProxyOptions, release func()) {
	name := strconv.FormatInt(names.Add(1), 10)
	own, end := context.WithCancel(ctx)
	bound.Store(name, dialer{ctx: own, given: ctx})
	return transport.ProxyOptions{URL: boundScheme + "://" + name}, func() { bound.Delete(name); end() }
}

// dialer dials for one transfer, as go-git does without a proxy of its own. ctx ends with the
// transfer, or with the context that it was given.
type dialer struct{ ctx, given context.Context }

func (d dialer) Dial(network, address string) (net.Conn, error) {
	conn, err := proxy.Dial(d.ctx, network, address)
	if err != nil {
		return nil, err
	}
	c := &connection{Conn: conn, of: d}
	c.stop = context.AfterFunc(d.ctx, func() { _ = c.drop() })
	return c, nil
}

// DialContext is Dial: the context that go-git gives has no end of its own.
func (d dialer) DialContext(_ context.Context, network, address string) (net.Conn, error) {
	return d.Dial(network, address)
}

// connection is one that the end of its transfer's context closes.
type connection struct {
	net.Conn
	of   dialer
	stop func() bool
}

// Close closes the connection. Whoever is first as the context ends, this or that end, drops what
// was not sent. go-git has the given context, and can close the connection for its end before that
// has reached the transfer's own.
func (c *connection) Close() error {
	c.stop()
	if c.of.given.Err() != nil || c.of.ctx.Err() != nil {
		return c.drop()
	}
	return c.Conn.Close()
}

// drop closes the connection without what was not sent yet: a host that takes it by then is not
// to get it later.
func (c *connection) drop() error {
	if tcp, ok := c.Conn.(interface{ SetLinger(sec int) error }); ok {
		_ = tcp.SetLinger(0)
	}
	return c.Conn.Close()
}
