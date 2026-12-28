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

// bound has the context of each transfer that runs, by its name.
var (
	bound sync.Map
	names atomic.Int64
)

func init() {
	proxy.RegisterDialerType(boundScheme, func(u *url.URL, _ proxy.Dialer) (proxy.Dialer, error) {
		ctx, ok := bound.Load(u.Host)
		if !ok {
			return nil, errors.New("the transfer is over")
		}
		return dialer{ctx.(context.Context)}, nil
	})
}

// Bound gives the options with which a push, a fetch or a list over SSH ends when ctx does,
// wherever it is: as it connects, in the handshake, and while it waits for the host. go-git's SSH
// transport takes no context for the first two, no limit on either and no dialer, but it takes a
// proxy. release forgets the transfer once it is over.
func Bound(ctx context.Context) (options transport.ProxyOptions, release func()) {
	name := strconv.FormatInt(names.Add(1), 10)
	bound.Store(name, ctx)
	return transport.ProxyOptions{URL: boundScheme + "://" + name}, func() { bound.Delete(name) }
}

// dialer dials for one transfer, as go-git does without a proxy of its own.
type dialer struct{ ctx context.Context }

func (d dialer) Dial(network, address string) (net.Conn, error) {
	conn, err := proxy.Dial(d.ctx, network, address)
	if err != nil {
		return nil, err
	}
	c := &connection{Conn: conn}
	c.stop = context.AfterFunc(d.ctx, func() {
		// What was not sent yet is not to be sent later, to a host that takes it by then.
		if tcp, ok := conn.(interface{ SetLinger(sec int) error }); ok {
			_ = tcp.SetLinger(0)
		}
		_ = conn.Close()
	})
	return c, nil
}

// DialContext is Dial: the context that go-git gives has no end of its own.
func (d dialer) DialContext(_ context.Context, network, address string) (net.Conn, error) {
	return d.Dial(network, address)
}

// connection is one that the end of its transfer's context closes.
type connection struct {
	net.Conn
	stop func() bool
}

func (c *connection) Close() error {
	c.stop()
	return c.Conn.Close()
}
