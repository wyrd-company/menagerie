package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/backup/backuptest"
)

// endsWithin is how long a transfer may take to end once its context has. It has nothing to wait
// for then.
const endsWithin = 5 * time.Second

// TestAPushEndsWithItsContextWhereverItHangs has the network to the Git host hang after each piece
// of a push that either side has sent: as the client waits for the host's first word, in the
// handshake, before the branches are listed, as the pack is sent and before the host reports. Each
// time the push ends with its context, and what the branch has then it still has once the network
// is there again: a push that was given up does not land later.
func TestAPushEndsWithItsContextWhereverItHangs(t *testing.T) {
	f := backuptest.New(t)
	bare(t, f.Dir, "backups.git")
	relay := f.Relay(t)
	folder := newWorkspace(t, "alpha")
	if _, err := CommitRoot(folder, "alpha", generate(t, folder), "root", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	remote := &Remote{URL: relay.URL("backups.git"), Auth: AgentAuth(f.AgentPath, relay.KnownHosts)}
	at := func() string {
		commit, _, err := (&Remote{URL: filepath.Join(f.Dir, "backups.git")}).BranchCommit(t.Context(), "alpha")
		if err != nil {
			t.Fatal(err)
		}
		return commit.String()
	}
	// changes gives the next push something to send.
	n := 0
	changes := func() {
		t.Helper()
		n++
		write(t, folder, "notes.txt", fmt.Sprintf("%d\n", n))
		if _, err := CommitAll(folder, "alpha", "next", &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := remote.Push(t.Context(), folder, "alpha", nil); err != nil {
		t.Fatal(err)
	}
	relay.Hangs(backuptest.FromHost, -1)
	changes()
	if _, err := remote.Push(t.Context(), folder, "alpha", nil); err != nil {
		t.Fatal(err)
	}
	pieces := relay.Passed()
	if pieces[backuptest.FromHost] < 8 || pieces[backuptest.FromClient] < 8 {
		t.Fatalf("a push has only the pieces %v", pieces)
	}
	for side, name := range map[int]string{backuptest.FromHost: "from the host", backuptest.FromClient: "from the client"} {
		for after := range pieces[side] {
			t.Run(fmt.Sprintf("%s after %d", name, after), func(t *testing.T) {
				changes()
				hung := relay.Hangs(side, after)
				defer relay.Goes()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ended := make(chan error, 1)
				go func() { _, err := remote.Push(ctx, folder, "alpha", nil); ended <- err }()
				select {
				case <-hung:
				case err := <-ended:
					t.Skipf("the push needed no more pieces: %v", err)
				}
				cancel()
				select {
				case err := <-ended:
					// It can have succeeded when only the end of the session was missing.
					if err != nil && !errors.Is(err, context.Canceled) {
						t.Errorf("the push ends with %v", err)
					}
				case <-time.After(endsWithin):
					t.Fatal("the push goes on after its context has ended")
				}
				before := at()
				relay.Goes()
				f.Wait()
				if after := at(); after != before {
					t.Errorf("the branch goes from %s to %s after the push was given up", before, after)
				}
			})
		}
	}
}

// TestEachTransferEndsWithItsContext has a Git host that accepts connections and says nothing, over
// SSH and over HTTPS, and each kind of transfer.
func TestEachTransferEndsWithItsContext(t *testing.T) {
	f := backuptest.New(t)
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	accepted := make(chan net.Conn, 8)
	go func() {
		for {
			conn, err := silent.Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}
	}()
	folder := newWorkspace(t, "alpha")
	if _, err := CommitRoot(folder, "alpha", generate(t, folder), "root", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	for scheme, remote := range map[string]*Remote{
		"ssh":   {URL: "ssh://git@" + silent.Addr().String() + "/srv/backups.git", Auth: AgentAuth(f.AgentPath, f.KnownHosts)},
		"https": {URL: "https://" + silent.Addr().String() + "/backups.git"},
	} {
		for name, transfers := range map[string]func(ctx context.Context) error{
			"push":   func(ctx context.Context) error { _, err := remote.Push(ctx, folder, "alpha", nil); return err },
			"extend": func(ctx context.Context) error { _, err := remote.Extend(ctx, folder, "alpha", nil); return err },
			"fetch": func(ctx context.Context) error {
				_, err := remote.Fetch(ctx, folder, "alpha", "review", nil)
				return err
			},
			"list":  func(ctx context.Context) error { _, _, err := remote.BranchCommit(ctx, "alpha"); return err },
			"check": func(ctx context.Context) error { return remote.CheckWrite(ctx, nil) },
			"archive": func(ctx context.Context) error {
				_, err := remote.Archive(ctx, folder, "alpha", time.Now(), nil)
				return err
			},
		} {
			t.Run(scheme+" "+name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ended := make(chan error, 1)
				go func() { ended <- transfers(ctx) }()
				select {
				case conn := <-accepted:
					defer conn.Close()
				case err := <-ended:
					t.Fatalf("it ends before it connects: %v", err)
				}
				cancel()
				select {
				case err := <-ended:
					if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "the operation ended before the workspace repository answered") {
						t.Errorf("it ends with %v", err)
					}
				case <-time.After(endsWithin):
					t.Error("it goes on after its context has ended")
				}
			})
		}
	}
}
