package backuptest

import (
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh/knownhosts"
)

// Relay is the way to a Git host, on which a connection can hang: both ends stay connected, and
// nothing comes through any more.
type Relay struct {
	// Addr is where the relay is, in place of the host's address, and KnownHosts a known_hosts
	// file that names the host's key there.
	Addr, KnownHosts string

	dir string

	mu sync.Mutex
	// now is how the connections that are made from here on hang.
	now   *hanging
	conns sync.WaitGroup
}

// hanging is how connections hang that were made in one time.
type hanging struct {
	mu sync.Mutex
	// from has how many reads of the host and of the client come through before they hang, -1 for
	// all, and passed how many have.
	from, passed [2]int
	// hung is closed when one hangs, and over when none does any more.
	hung, over chan struct{}
	hang, goes func()
}

// The sides whose bytes a relay passes on.
const (
	FromHost = iota
	FromClient
)

// Relay starts a relay to the host, which hangs only once it is told.
func (f *Host) Relay(t *testing.T) *Relay {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &Relay{Addr: l.Addr().String(), KnownHosts: filepath.Join(t.TempDir(), "known_hosts"), dir: f.Dir}
	line := knownhosts.Line([]string{knownhosts.Normalize(r.Addr)}, f.HostKey)
	if err := os.WriteFile(r.KnownHosts, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Hangs(FromHost, -1)
	t.Cleanup(func() { _ = l.Close(); r.Goes(); r.conns.Wait() })
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			host, err := net.Dial("tcp", f.Addr)
			if err != nil {
				_ = client.Close()
				continue
			}
			r.mu.Lock()
			now := r.now
			r.mu.Unlock()
			r.conns.Add(2)
			go r.pass(now, FromClient, host, client)
			go r.pass(now, FromHost, client, host)
		}
	}()
	return r
}

// URL returns the SSH address of a repository of the host by way of the relay.
func (r *Relay) URL(name string) string { return "ssh://git@" + r.Addr + filepath.Join(r.dir, name) }

// Hangs has the connections that are made from here on hang once this many reads of one side have
// come through, and never for -1. It gives what is closed when one hangs. One that hung before
// goes on.
func (r *Relay) Hangs(side, after int) (hung <-chan struct{}) {
	h := &hanging{from: [2]int{-1, -1}, hung: make(chan struct{}), over: make(chan struct{})}
	h.from[side] = after
	h.hang, h.goes = sync.OnceFunc(func() { close(h.hung) }), sync.OnceFunc(func() { close(h.over) })
	r.Goes()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now = h
	return h.hung
}

// Goes ends the hang: what the host had said comes to the client. What the client had said is
// lost, as on a network that dropped it.
func (r *Relay) Goes() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.now != nil {
		r.now.goes()
	}
}

// Passed is how many reads of each side have come through on the connections since the last Hangs.
func (r *Relay) Passed() [2]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now.mu.Lock()
	defer r.now.mu.Unlock()
	return r.now.passed
}

func (r *Relay) pass(now *hanging, side int, to, from net.Conn) {
	defer r.conns.Done()
	defer func() { _ = to.Close(); _ = from.Close() }()
	buffer, over := make([]byte, 64<<10), false
	for {
		now.mu.Lock()
		hangs := !over && now.from[side] == now.passed[side]
		now.mu.Unlock()
		if hangs {
			now.hang()
			<-now.over
			if over = true; side == FromClient {
				return
			}
		}
		n, err := from.Read(buffer)
		if n > 0 {
			now.mu.Lock()
			now.passed[side]++
			now.mu.Unlock()
			if _, err := to.Write(buffer[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
