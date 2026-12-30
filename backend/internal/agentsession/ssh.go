// ---
// relationships:
//   implements: [agent-protocol, controller-and-agents]
//   references: [connect-agents-over-ssh, controller-commands-every-host]
// ---

package agentsession

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

var (
	// ErrHostKey means that the controller's host key is not the configured
	// one. The agent sent it nothing.
	ErrHostKey = errors.New("the controller's host key is not the configured one")
	// ErrNotApproved means that the controller does not know the agent's key
	// for its name.
	ErrNotApproved = errors.New("the controller has not approved this host's key")
)

// sessionChannel is the SSH channel that carries the subsystem.
const sessionChannel = "session"

// Peer is an agent that dialed over SSH and proved that it has its key.
type Peer struct {
	// Name is the host's name the agent gives itself.
	Name string
	// Fingerprint is the SHA-256 fingerprint of its key.
	Fingerprint string
	// Address is where it dialed from.
	Address string
}

// SSH dials a controller over SSH.
type SSH struct {
	// Address is the controller's host and port.
	Address string
	// HostKey is the SHA-256 fingerprint of the controller's host key.
	HostKey string
	// Name is the host's name.
	Name string
	// Key is the agent's own.
	Key ssh.Signer

	// dial replaces the network in tests, and connected is called before the
	// channel is opened.
	dial      func(ctx context.Context, network, address string) (net.Conn, error)
	connected func()
}

// Dial is a Dial. It fails with ErrHostKey or ErrNotApproved when that is why.
func (d SSH) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	dial := d.dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: silenceLimit}).DialContext
	}
	tcp, err := dial(ctx, "tcp", d.Address)
	if err != nil {
		return nil, err
	}
	conn, err := d.open(ctx, tcp)
	if err != nil {
		_ = tcp.Close()
		return nil, err
	}
	return conn, nil
}

// open opens the subsystem on a connection.
func (d SSH) open(ctx context.Context, tcp net.Conn) (io.ReadWriteCloser, error) {
	defer closeUnless(ctx, tcp)()
	conn, channels, requests, err := ssh.NewClientConn(tcp, d.Address, &ssh.ClientConfig{
		User: d.Name,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(d.Key)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if got := ssh.FingerprintSHA256(key); got != d.HostKey {
				return fmt.Errorf("%w: it is %s", ErrHostKey, got)
			}
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	go ssh.DiscardRequests(requests)
	go refuseChannels(channels)
	if d.connected != nil {
		d.connected()
	}
	channel, requests, err := conn.OpenChannel(sessionChannel, nil)
	var refused *ssh.OpenChannelError
	if errors.As(err, &refused) && refused.Reason == ssh.Prohibited {
		return nil, fmt.Errorf("%w: it is %s", ErrNotApproved, ssh.FingerprintSHA256(d.Key.PublicKey()))
	}
	if err != nil {
		return nil, err
	}
	go ssh.DiscardRequests(requests)
	ok, err := channel.SendRequest("subsystem", true, ssh.Marshal(subsystemRequest{agentprotocol.Subsystem}))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("the server at %s is no Menagerie controller", d.Address)
	}
	return sshLines{channel, conn}, nil
}

// closeUnless closes a connection when ctx ends, or when the time a side may
// be silent passes, before the returned function is called.
func closeUnless(ctx context.Context, conn net.Conn) func() {
	timer := time.AfterFunc(silenceLimit, func() { _ = conn.Close() })
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	return func() {
		timer.Stop()
		stop()
	}
}

type subsystemRequest struct{ Name string }

// sshLines are a channel's bytes. Closing them closes the connection, which
// nothing else uses.
type sshLines struct {
	ssh.Channel
	conn ssh.Conn
}

func (s sshLines) Close() error { return s.conn.Close() }

func refuseChannels(channels <-chan ssh.NewChannel) {
	for channel := range channels {
		_ = channel.Reject(ssh.UnknownChannelType, "")
	}
}

// strangersLimit is how many connections can wait at a time for their agent to be
// approved. Anyone who reaches the port can open one and say nothing on it.
const strangersLimit = 64

// meet counts a connection among the strangers until the returned function is called.
// When there are too many, the one that came first is closed: an agent needs a moment to
// say who it is, so a new one gets in however many connections say nothing.
func (c *Controller) meet(tcp net.Conn) (met func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.strangers) == strangersLimit {
		_ = c.strangers[0].Close()
		c.strangers = slices.Delete(c.strangers, 0, 1)
	}
	c.strangers = append(c.strangers, tcp)
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.strangers = slices.DeleteFunc(c.strangers, func(other net.Conn) bool { return other == tcp })
	}
}

// Serve accepts agents over SSH until the Controller's context ends, and
// closes the listener then. It returns the error of a listener that fails
// before.
func (c *Controller) Serve(listener net.Listener) error {
	defer context.AfterFunc(c.ctx, func() { _ = listener.Close() })()
	config := serverConfig(c.opts.HostKey)
	for {
		tcp, err := listener.Accept()
		if c.ctx.Err() != nil {
			if err == nil {
				_ = tcp.Close()
			}
			return nil
		}
		if err != nil {
			return err
		}
		if !c.begin() {
			_ = tcp.Close()
			return nil
		}
		go func() {
			defer c.serving.Done()
			defer func() { _ = tcp.Close() }()
			if err := c.accept(tcp, config, func(l *life, peer Peer, conn io.ReadWriteCloser) {
				c.serve(l, peer, conn, c.opts.Approved)
			}); err != nil {
				c.opts.Logf("menagerie: refused a connection to the agents' port from %s: %v", tcp.RemoteAddr(), err)
			}
		}()
	}
}

// fingerprint is the extension that carries the key an agent proved to have.
const fingerprint = "fingerprint"

// serverConfig lets in every agent with a name and an Ed25519 key, so that it
// proves to have the key before anyone is told of it.
func serverConfig(hostKey ssh.Signer) *ssh.ServerConfig {
	config := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-Menagerie",
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if !agentprotocol.ValidName(conn.User()) {
				return nil, errors.New("not a host's name")
			}
			if key.Type() != ssh.KeyAlgoED25519 {
				return nil, errors.New("not an Ed25519 key")
			}
			return &ssh.Permissions{Extensions: map[string]string{fingerprint: ssh.FingerprintSHA256(key)}}, nil
		},
	}
	config.AddHostKey(hostKey)
	return config
}

// accept lets an agent in and gives serve the bytes of its session. It returns
// why an agent did not come so far.
func (c *Controller) accept(tcp net.Conn, config *ssh.ServerConfig, serve func(*life, Peer, io.ReadWriteCloser)) error {
	met := c.meet(tcp)
	defer met()
	stop := closeUnless(c.ctx, tcp)
	conn, channels, requests, err := ssh.NewServerConn(tcp, config)
	stop()
	if err != nil {
		return err
	}
	go ssh.DiscardRequests(requests)
	peer := Peer{Name: conn.User(), Fingerprint: conn.Permissions.Extensions[fingerprint], Address: tcp.RemoteAddr().String()}
	if host, _, err := net.SplitHostPort(peer.Address); err == nil {
		peer.Address = host
	}
	l := c.arrive(peer.Name)
	defer c.leave(l)
	stop = closeUnless(l.ctx, tcp)
	var lines ssh.Channel
	err = l.take(stepKey, func() (err error) { lines, err = c.admitKey(l, peer, channels); return err })
	stop()
	if err != nil {
		return err
	}
	met()
	serve(l, peer, sshLines{lines, conn})
	return nil
}

// admitKey asks whether an agent's key is approved, and waits for the channel of
// its session. An agent whose key is not approved gets none.
func (c *Controller) admitKey(l *life, peer Peer, channels <-chan ssh.NewChannel) (ssh.Channel, error) {
	ok, err := c.opts.Approved(l.ctx, peer)
	if err != nil {
		return nil, err
	}
	if !ok {
		// The agent learns it as the answer to its channel.
		if channel, waits := <-channels; waits {
			_ = channel.Reject(ssh.Prohibited, "a manager has to approve this host's key")
		}
		return nil, fmt.Errorf("%w: host %s with the key %s", ErrNotApproved, peer.Name, peer.Fingerprint)
	}
	for channel := range channels {
		if channel.ChannelType() != sessionChannel {
			_ = channel.Reject(ssh.UnknownChannelType, "")
			continue
		}
		lines, requests, err := channel.Accept()
		if err != nil {
			return nil, err
		}
		if !hasSubsystem(requests) {
			_ = lines.Close()
			continue
		}
		go ssh.DiscardRequests(requests)
		go c.takeChannels(peer.Name, channels)
		return lines, nil
	}
	return nil, errors.New("it opened no session")
}

// hasSubsystem waits for the request for the protocol's subsystem and refuses
// every other.
func hasSubsystem(requests <-chan *ssh.Request) bool {
	for request := range requests {
		var subsystem subsystemRequest
		ok := request.Type == "subsystem" && ssh.Unmarshal(request.Payload, &subsystem) == nil && subsystem.Name == agentprotocol.Subsystem
		_ = request.Reply(ok, nil)
		if ok {
			return true
		}
	}
	return false
}
