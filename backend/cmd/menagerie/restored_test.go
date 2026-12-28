package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/firststart"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// lasting is a controller and the agent of the host "crane" with the workspace alpha, which stop and
// start again on their data. They are one process, or two that speak over SSH.
type lasting struct {
	*testing.T
	root   *workspace.Root
	remote bool
	// controllers and agents are the folders of the two databases, and configured is the
	// workspace-repository of the configuration, "" for none.
	controllers, agents, configured string

	decided *store.Store
	held    *agentstore.Store
	stops   func()
}

// swaps puts the controller's database aside under a name, and the one that has another name, "" for
// none, in its place, each with the files that belong to it.
func (l *lasting) swaps(aside, back string) {
	l.Helper()
	path := filepath.Join(l.controllers, "menagerie.db")
	for _, move := range [][2]string{{path, path + aside}, {path + back, path}} {
		if move[0] == move[1] {
			continue
		}
		for _, file := range []string{"", "-wal", "-shm"} {
			if err := os.Rename(move[0]+file, move[1]+file); err != nil && (file == "" || !errors.Is(err, os.ErrNotExist)) {
				l.Fatal(err)
			}
		}
	}
}

func (l *lasting) must(errs ...error) {
	l.Helper()
	if err := errors.Join(errs...); err != nil {
		l.Fatal(err)
	}
}

func (l *lasting) eventually(what string, is func() bool) {
	l.Helper()
	for deadline := time.Now().Add(20 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			l.Fatalf("this has not happened: %s", what)
		}
	}
}

// starts starts both, has a manager approve the agent when its key waits, and returns once the
// controller has the inventory of the host.
func (l *lasting) starts() {
	l.Helper()
	docker := bareHost{hostname: hostname{name: "crane"}}
	at := func(folder string) firststart.Options {
		return firststart.Options{Controller: filepath.Join(folder, "menagerie.db"), Agent: filepath.Join(folder, "agent.db"), Runtime: docker, Workspaces: l.root,
			Records: firststart.Records{Folder: filepath.Join(folder, "records")}, WorkspaceRepository: l.configured, Logf: func(string, ...any) {}}
	}
	running, stop := context.WithCancel(context.Background())
	agentOn := func() agent.Options {
		return agent.Options{Data: l.held, HostRequests: agent.HostRequests{Root: l.root, Status: docker}, Jobs: jobs.NewManager(running, jobs.Options{}),
			Host: func() agentprotocol.Host { return host(&config.Config{}, l.root) }}
	}
	var err error
	var hosts *controller.Controller
	var leave func()
	if l.remote {
		l.decided, err = firststart.RunController(l.Context(), at(l.controllers))
		l.must(err)
		key, _, err := agentsession.LoadOrCreateKey(filepath.Join(l.controllers, "controller-key"))
		l.must(err)
		hosts, err = controller.New(running, controller.Options{Version: "1.0.0", Data: l.decided, HostKey: key, Alone: true})
		l.must(err)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		l.must(err)
		go func() { _ = hosts.Serve(listener) }()
		l.held, _, err = firststart.RunAgent(l.Context(), at(l.agents))
		l.must(err)
		dial, err := agentsession.Enroll(agentsession.SSH{Address: listener.Addr().String(), HostKey: hosts.HostKey(), Name: "crane"}, filepath.Join(l.agents, "agent-key"), func(string, ...any) {})
		l.must(err)
		leave = dialController(running, agentOn(), dial.Dial)
		l.eventually("the agent is approved and connected", func() bool {
			all, pending, err := hosts.Enrolled(l.Context())
			l.must(err)
			if len(pending) == 1 {
				l.must(hosts.Approve(l.Context(), "crane", ssh.FingerprintSHA256(dial.Key.PublicKey())))
			}
			return len(all) == 1 && all[0].Connected
		})
	} else {
		l.decided, l.held, err = firststart.Run(l.Context(), at(l.controllers))
		l.must(err)
		called, err := ownHost(l.Context(), l.held, l.decided, docker)
		l.must(err)
		hosts, leave, err = connectAgent(running, called, controller.Options{Version: "1.0.0", Data: l.decided}, agentOn())
		l.must(err)
	}
	waiting, enough := context.WithTimeout(l.Context(), 20*time.Second)
	defer enough()
	l.must(hosts.AwaitInventory(waiting, "crane"))
	l.stops = func() {
		leave()
		stop()
		hosts.Wait()
		l.must(l.decided.Close(), l.held.Close())
	}
}

// alpha is the ID of the workspace and its backup repository, as the controller has them once the
// agent has been told the same.
func (l *lasting) alpha() (id, repository string) {
	l.Helper()
	l.eventually("both have the same of alpha", func() bool {
		l.must(l.decided.Update(l.Context(), func(tx *store.Tx) error {
			var err error
			if id, err = tx.WorkspaceID("alpha"); err != nil {
				return err
			}
			r, _, err := tx.WorkspaceBackupRepository("alpha")
			repository = r.URL
			return err
		}))
		a, err := l.held.BackedUp(l.Context(), "alpha")
		return err == nil && a.WorkspaceID == id && (a.BackupRepository == nil && repository == "" || a.BackupRepository != nil && a.BackupRepository.URL == repository)
	})
	return id, repository
}

// TestARestoredDatabaseHasItsWorkspacesAgain starts a controller once without its database, which
// then finds the workspaces that its host has, and puts the database back. The host's folders are
// the workspaces of that database still, so each backs up as before.
func TestARestoredDatabaseHasItsWorkspacesAgain(t *testing.T) {
	const backups, configured = "ssh://git@git.example.test/backups.git", "ssh://git@git.example.test/configured.git"
	for name, c := range map[string]struct {
		remote bool
		// configured is the workspace-repository of the configuration, and meanwhile the
		// repository that alpha has without the database.
		configured, meanwhile string
	}{
		"both roles": {},
		"both roles, and the configuration has a repository":       {configured: configured, meanwhile: configured},
		"an agent of its own, which the empty controller approves": {remote: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			workspacesIn(t, dir, "alpha")
			root, err := workspace.NewRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			l := &lasting{T: t, root: root, remote: c.remote, controllers: t.TempDir(), configured: c.configured}
			if l.agents = l.controllers; c.remote {
				l.agents = t.TempDir()
			}

			l.starts()
			registered, err := l.decided.RegisterBackupRepository(t.Context(), store.BackupRepository{Name: "Backups", URL: backups})
			l.must(err, l.decided.Update(t.Context(), func(tx *store.Tx) error { return tx.SetWorkspaceBackupRepository("alpha", registered.ID) }))
			l.stops()
			l.starts()
			id, repository := l.alpha()
			if id == "" || repository != backups {
				t.Fatalf("alpha is %q and backs up to %q", id, repository)
			}
			l.stops()

			// A start without the database.
			l.swaps(".backup", "")
			l.starts()
			if now, repository := l.alpha(); now != id || repository != c.meanwhile {
				t.Errorf("without the database alpha is %q, not %q, and backs up to %q", now, id, repository)
			}
			l.stops()

			l.swaps(".meanwhile", ".backup")
			for range 2 {
				l.starts()
				if now, repository := l.alpha(); now != id || repository != backups {
					t.Errorf("with the database back alpha is %q, not %q, and backs up to %q", now, id, repository)
				}
				l.stops()
			}
		})
	}
}
