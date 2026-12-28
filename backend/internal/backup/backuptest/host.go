// ---
// relationships:
//   references: [menagerie]
// ---

// Package backuptest provides an isolated Git host for tests: an SSH server
// and an SSH agent in the test process, with keys generated per test.
// Only tests import it.
package backuptest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// AgentSocketName mirrors the Wyrwood agent socket's name.
const AgentSocketName = "ssh-agent.sock"

// Host is an isolated Git host: an in-process SSH server, by default on the
// loopback address, that runs git-receive-pack for repositories under its
// folder, and an in-process SSH agent on a Unix socket holding a key the
// server accepts. Every key is generated for the test; nothing is read
// from the host's SSH configuration. The Git subprocess runs only on the
// fixture's server side, as a real Git host would.
type Host struct {
	// Dir holds the host's repositories.
	Dir string
	// Addr is the SSH server's address.
	Addr string
	// AgentPath is the agent's Unix socket.
	AgentPath string
	// KnownHosts is a known_hosts file naming the server's key.
	KnownHosts string
	// HostKey is the server's public host key.
	HostKey ssh.PublicKey
	// UserKey is the public key of the agent's key, which the server
	// accepts; the agent names it UserKeyName.
	UserKey ssh.PublicKey

	mu         sync.Mutex
	before     func(command string)
	commands   []string
	offered    []string
	authorized map[string]bool
	// sessions is how many Git commands run, and idle is told when none does any more.
	sessions int
	idle     *sync.Cond
}

// New starts a Host for the test.
func New(t *testing.T) *Host { return NewAt(t, "127.0.0.1") }

// NewAt is New at another address of this machine, which others reach.
func NewAt(t *testing.T, address string) *Host {
	t.Helper()
	if _, err := exec.LookPath("git-receive-pack"); err != nil {
		if _, err := exec.LookPath("git"); err != nil {
			t.Fatal("the SSH fixture's server needs git on PATH")
		}
	}
	f := &Host{Dir: t.TempDir(), authorized: map[string]bool{}}
	f.idle = sync.NewCond(&f.mu)

	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	f.HostKey = hostSigner.PublicKey()

	_, userPriv, _ := ed25519.GenerateKey(rand.Reader)
	userSigner, _ := ssh.NewSignerFromKey(userPriv)
	f.UserKey = userSigner.PublicKey()
	f.Authorize(f.UserKey)

	config := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			f.mu.Lock()
			ok := f.authorized[string(key.Marshal())]
			f.offered = append(f.offered, ssh.FingerprintSHA256(key))
			f.mu.Unlock()
			if meta.User() == "git" && ok {
				return nil, nil
			}
			return nil, errors.New("key not authorized")
		},
	}
	config.AddHostKey(hostSigner)
	l, err := net.Listen("tcp", net.JoinHostPort(address, "0"))
	if err != nil {
		t.Fatal(err)
	}
	// Cleanups run last first: this one, registered after Dir, stops the
	// server and waits for its Git processes before Dir is removed.
	t.Cleanup(func() {
		_ = l.Close()
		f.Wait()
	})
	f.Addr = l.Addr().String()
	go f.serve(l, config)

	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: userPriv, Comment: UserKeyName}); err != nil {
		t.Fatal(err)
	}
	f.AgentPath = f.ServeAgent(t, keyring)

	f.KnownHosts = filepath.Join(f.Dir, "known_hosts")
	f.WriteKnownHosts(t, f.KnownHosts, f.HostKey)
	return f
}

// UserKeyName is the agent's comment on the host's own key, as Wyrwood
// names a key by its Transit key.
const UserKeyName = "sample-git-key"

// AuthorizedKey is key in authorized-keys form with no comment, as a
// backup repository's credential records it.
func AuthorizedKey(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

// Offered lists the SHA256 fingerprints of the keys clients offered the
// server, in order, and forgets them.
func (f *Host) Offered() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.offered
	f.offered = nil
	return out
}

// Authorize lets key sign in as git, beside the host's own agent key: an
// identity another agent holds, such as a Wyrwood Transit key.
func (f *Host) Authorize(key ssh.PublicKey) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authorized[string(key.Marshal())] = true
}

// ServeAgent serves keyring on a new Unix socket and returns its path.
func (f *Host) ServeAgent(t *testing.T, keyring agent.Agent) string {
	t.Helper()
	sock, err := os.MkdirTemp("", "agent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sock) })
	path := filepath.Join(sock, AgentSocketName)
	al, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = al.Close() })
	go func() {
		for {
			c, err := al.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(keyring, c); _ = c.Close() }()
		}
	}()
	return path
}

// StalledAgent serves an SSH agent that accepts each connection, reads its
// requests and never replies, on a new Unix socket, and returns its path.
func StalledAgent(t *testing.T) string {
	t.Helper()
	sock, err := os.MkdirTemp("", "agent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sock) })
	path := filepath.Join(sock, AgentSocketName)
	al, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = al.Close() })
	go func() {
		for {
			c, err := al.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c); _ = c.Close() }()
		}
	}()
	return path
}

// Within runs f and returns its error, failing the test when f has not
// returned within d.
func Within(t *testing.T, d time.Duration, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("still waiting after %s", d)
		return nil
	}
}

// WriteKnownHosts writes a known_hosts file that names key for the server.
func (f *Host) WriteKnownHosts(t *testing.T, path string, key ssh.PublicKey) {
	t.Helper()
	line := knownhosts.Line([]string{knownhosts.Normalize(f.Addr)}, key)
	if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// URL returns the SSH address of a repository under Dir.
func (f *Host) URL(name string) string {
	return fmt.Sprintf("ssh://git@%s%s", f.Addr, filepath.Join(f.Dir, name))
}

// Commands lists the commands clients ran on the server.
func (f *Host) Commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commands...)
}

// Wait waits until no Git command runs.
func (f *Host) Wait() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for f.sessions > 0 {
		f.idle.Wait()
	}
}

// runs counts a Git command that begins, or one that is over.
func (f *Host) runs(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessions += n; f.sessions == 0 {
		f.idle.Broadcast()
	}
}

// Before has does called before each Git command runs, with the client connected and nothing
// answered yet, nil for nothing.
func (f *Host) Before(does func(command string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.before = does
}

func (f *Host) serve(l net.Listener, config *ssh.ServerConfig) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			_, chans, reqs, err := ssh.NewServerConn(conn, config)
			if err != nil {
				_ = conn.Close()
				return
			}
			go ssh.DiscardRequests(reqs)
			for ch := range chans {
				if ch.ChannelType() != "session" {
					_ = ch.Reject(ssh.UnknownChannelType, "session only")
					continue
				}
				channel, requests, err := ch.Accept()
				if err != nil {
					continue
				}
				f.runs(1)
				go func() {
					defer f.runs(-1)
					f.session(channel, requests)
				}()
			}
		}()
	}
}

func (f *Host) session(channel ssh.Channel, requests <-chan *ssh.Request) {
	defer channel.Close()
	for req := range requests {
		if req.Type != "exec" {
			_ = req.Reply(false, nil)
			continue
		}
		var payload struct{ Command string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			_ = req.Reply(false, nil)
			return
		}
		f.mu.Lock()
		f.commands = append(f.commands, payload.Command)
		before := f.before
		f.mu.Unlock()
		program, repo, ok := strings.Cut(payload.Command, " ")
		repo = strings.Trim(repo, "'")
		if !ok || (program != "git-receive-pack" && program != "git-upload-pack") || !strings.HasPrefix(repo, f.Dir+"/") {
			_ = req.Reply(false, nil)
			return
		}
		_ = req.Reply(true, nil)
		if before != nil {
			before(payload.Command)
		}
		cmd := exec.Command("git", strings.TrimPrefix(program, "git-"), repo)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		cmd.Stdout, cmd.Stderr = channel, channel.Stderr()
		// Git can exit before the client sends anything, for example for a
		// missing repository. The copy into its stdin then stays blocked on
		// the channel, so the session does not wait for it: Wait closes the
		// pipe, and closing the channel ends the copy.
		stdin, err := cmd.StdinPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err == nil {
			go func() { _, _ = io.Copy(stdin, channel); _ = stdin.Close() }()
			err = cmd.Wait()
		}
		code := uint32(0)
		if err != nil {
			code = 1
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				code = uint32(exit.ExitCode())
			}
		}
		_ = channel.CloseWrite()
		status := make([]byte, 4)
		binary.BigEndian.PutUint32(status, code)
		_, _ = channel.SendRequest("exit-status", false, status)
		return
	}
}

// AliasAgent is keyring listing key a second time, first, under the name
// alias, as Wyrwood lists one Transit key that two identities name.
func AliasAgent(keyring agent.Agent, key ssh.PublicKey, alias string) agent.Agent {
	return aliasAgent{keyring, key, alias}
}

type aliasAgent struct {
	agent.Agent
	key   ssh.PublicKey
	alias string
}

func (a aliasAgent) List() ([]*agent.Key, error) {
	keys, err := a.Agent.List()
	if err != nil {
		return nil, err
	}
	return append([]*agent.Key{{Format: a.key.Type(), Blob: a.key.Marshal(), Comment: a.alias}}, keys...), nil
}
