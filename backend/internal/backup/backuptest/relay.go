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
	mu  sync.Mutex
	// from has how much more comes from the host and from the client before it hangs, in what
	// one read gives, and passed how much has.
	from, passed [2]int
	hung         chan struct{}
	hang         func()
	over         chan struct{}
	conns        sync.WaitGroup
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
			r.conns.Add(2)
			go r.pass(FromClient, host, client)
			go r.pass(FromHost, client, host)
		}
	}()
	return r
}

// URL returns the SSH address of a repository of the host by way of the relay.
func (r *Relay) URL(name string) string { return "ssh://git@" + r.Addr + filepath.Join(r.dir, name) }

// Hangs has the relay hang once this many reads of one side have come through, and never for -1.
// It gives what is closed when it hangs.
func (r *Relay) Hangs(side, after int) (hung <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.from, r.passed = [2]int{-1, -1}, [2]int{}
	r.from[side] = after
	is := make(chan struct{})
	r.hung, r.hang, r.over = is, sync.OnceFunc(func() { close(is) }), make(chan struct{})
	return is
}

// Goes ends the hang: what the host had said comes to the client. What the client had said is
// lost, as on a network that dropped it.
func (r *Relay) Goes() {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-r.over:
	default:
		close(r.over)
	}
}

// Passed is how many reads of each side have come through since the last Hangs.
func (r *Relay) Passed() [2]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.passed
}

func (r *Relay) pass(side int, to, from net.Conn) {
	defer r.conns.Done()
	defer func() { _ = to.Close(); _ = from.Close() }()
	buffer := make([]byte, 64<<10)
	for {
		r.mu.Lock()
		hangs, hang, over := r.from[side] == r.passed[side], r.hang, r.over
		r.mu.Unlock()
		if hangs {
			hang()
			<-over
			if side == FromClient {
				return
			}
			r.mu.Lock()
			r.from[side] = -1
			r.mu.Unlock()
		}
		n, err := from.Read(buffer)
		if n > 0 {
			r.mu.Lock()
			r.passed[side]++
			r.mu.Unlock()
			if _, err := to.Write(buffer[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
