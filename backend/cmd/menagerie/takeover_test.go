package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/backup/backuptest"
	"github.com/wyrd-company/menagerie/backend/internal/backups"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/firststart"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// TestAnInstallIsBackedUpThroughoutItsTakeover has an install with a Git host become the agent of
// another controller, and commits on its schedule at each stage: before its key is approved, while
// a manager has to confirm, and after it. The workspace whose name another host has goes on as
// before until the answer, on the branch that both hosts had, and is left alone from then on.
func TestAnInstallIsBackedUpThroughoutItsTakeover(t *testing.T) {
	git := backuptest.New(t)
	t.Setenv("SSH_KNOWN_HOSTS", git.KnownHosts)
	remote := filepath.Join(git.Dir, "backups.git")
	if _, err := gogit.PlainInit(remote, true); err != nil {
		t.Fatal(err)
	}
	dir, state := t.TempDir(), t.TempDir()
	root, err := workspace.NewRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha", "shared"} {
		folder := filepath.Join(dir, name)
		if err := errors.Join(os.Mkdir(folder, 0o755), backup.Init(folder, name), os.WriteFile(filepath.Join(folder, ".toha.json"), []byte("{}\n"), 0o644)); err != nil {
			t.Fatal(err)
		}
		if _, err := backup.CommitRoot(folder, name, backup.Output{Record: ".toha.json"}, "root", io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	docker := bareHost{hostname: hostname{name: "crane"}}
	options := firststart.Options{Controller: filepath.Join(state, "menagerie.db"), Agent: filepath.Join(state, "agent.db"), Runtime: docker, Workspaces: root,
		Records: firststart.Records{Folder: filepath.Join(state, "records")}, Logf: t.Logf}
	repository := store.BackupRepository{Name: "Backups", URL: git.URL("backups.git"), Credential: store.Credential{Key: backuptest.AuthorizedKey(git.UserKey)}}

	// The install, with both roles.
	decided, held, err := firststart.Run(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	own, err := decided.NameOwnHost(t.Context(), "crane")
	if err != nil {
		t.Fatal(err)
	}
	registered, err := decided.RegisterBackupRepository(t.Context(), repository)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(decided.Update(t.Context(), func(tx *store.Tx) error {
		for _, name := range []string{"alpha", "shared"} {
			if err := errors.Join(tx.AddWorkspace(name, own), tx.SetWorkspaceBackupRepository(name, registered.ID)); err != nil {
				return err
			}
		}
		return nil
	}), decided.Close(), held.Close()); err != nil {
		t.Fatal(err)
	}

	// Another controller, whose own host has a workspace of the name on the same branch. It calls the
	// repository otherwise.
	there, err := store.Open(filepath.Join(t.TempDir(), "menagerie.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer there.Close()
	repository.Name = "Everything"
	kept, err := there.RegisterBackupRepository(t.Context(), repository)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(there.AddHost(t.Context(), "first"), there.Update(t.Context(), func(tx *store.Tx) error { return tx.AddWorkspace("shared", "first") })); err != nil {
		t.Fatal(err)
	}
	key, _, err := agentsession.LoadOrCreateKey(filepath.Join(t.TempDir(), "controller-key"))
	if err != nil {
		t.Fatal(err)
	}
	running, stop := context.WithCancel(context.Background())
	hosts, err := controller.New(running, controller.Options{Version: "1.0.0", Data: there, HostKey: key, Alone: true, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { stop(); hosts.Wait() }()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = hosts.Serve(listener) }()

	// The install starts as an agent alone.
	held, handOver, err := firststart.RunAgent(t.Context(), options)
	if err != nil || handOver == nil {
		t.Fatalf("it hands over %+v, %v", handOver, err)
	}
	defer held.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	credentials := gitCredentials(&config.Config{WyrwoodDirectory: filepath.Dir(git.AgentPath)}, nil)
	manager := jobs.NewManager(ctx, jobs.Options{Place: agent.Places(held, root)})
	commits := newCommits(root, held, &backups.Repositories{Credentials: credentials}, manager)
	ticks := make(chan time.Time)
	go commits.Schedule(ctx, ticks, t.Logf)
	dial, err := agentsession.Enroll(agentsession.SSH{Address: listener.Addr().String(), HostKey: hosts.HostKey(), Name: "office"}, filepath.Join(state, "agent-key"), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer dialController(ctx, agent.Options{Data: held, HandOver: handOver, Jobs: manager, HostRequests: agent.HostRequests{Root: root, Status: docker, Credentials: credentials},
		Host: func() agentprotocol.Host { return host(&config.Config{}, root) }, Logf: t.Logf}, dial.Dial)()

	eventually := func(what string, is func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("this has not happened: %s", what)
			}
		}
	}
	branch := func(name string) string {
		t.Helper()
		repo, err := gogit.PlainOpen(remote)
		if err != nil {
			t.Fatal(err)
		}
		at, err := repo.Reference(plumbing.NewBranchReferenceName(name), true)
		if err != nil {
			return ""
		}
		commit, err := repo.CommitObject(at.Hash())
		if err != nil {
			t.Fatal(err)
		}
		found, err := commit.File("notes.txt")
		if err != nil {
			return ""
		}
		text, _ := found.Contents()
		return text
	}
	// backs has something change in both workspaces, runs the schedule, and says what their branches
	// have then.
	backs := func(stage string, shared bool) {
		t.Helper()
		for _, name := range []string{"alpha", "shared"} {
			if err := os.WriteFile(filepath.Join(dir, name, "notes.txt"), []byte(stage), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		before := branch("shared")
		// The next tick is taken once the sweep of the first is over.
		ticks <- time.Now()
		ticks <- time.Now()
		manager.Wait()
		if got := branch("alpha"); got != stage {
			t.Errorf("%s: the branch of alpha has %q", stage, got)
		}
		want := before
		if shared {
			want = stage
		}
		if got := branch("shared"); got != want {
			t.Errorf("%s: the branch of shared has %q, not %q", stage, got, want)
		}
	}
	office := func() *controller.HostTakeover {
		t.Helper()
		all, _, err := hosts.Enrolled(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range all {
			if h.Name == "office" {
				return h.Takeover
			}
		}
		return nil
	}

	backs("before the approval", true)
	fingerprint := ssh.FingerprintSHA256(dial.Key.PublicKey())
	eventually("the key is pending", func() bool {
		_, pending, err := hosts.Enrolled(t.Context())
		return err == nil && len(pending) == 1 && pending[0].Fingerprint == fingerprint
	})
	if err := hosts.Approve(t.Context(), "office", fingerprint); err != nil {
		t.Fatal(err)
	}
	eventually("the offer waits", func() bool { return office() != nil })
	backs("while a manager has to confirm", true)
	if err := hosts.ConfirmTakeover(t.Context(), "office", office().Offer, []string{"shared"}); err != nil {
		t.Fatal(err)
	}
	eventually("the host has the assignments of its controller", func() bool {
		a, err := held.BackedUp(t.Context(), "alpha")
		return err == nil && a.BackupRepository != nil && a.BackupRepository.Name == kept.Name
	})
	backs("after it was taken over", false)
	if report := office().Report; report == nil || !slices.Equal(report.Workspaces, []string{"alpha"}) || len(report.Kept) != 1 || !strings.Contains(report.Kept[0].Message, "This host called it Backups.") {
		t.Errorf("the report is %+v", report)
	}
	if dirty, err := backup.Pending(filepath.Join(dir, "shared"), "shared"); err != nil || !dirty {
		t.Errorf("the folder of the taken name is committed: %v", err)
	}
	for _, job := range manager.List() {
		if job.State != jobs.Succeeded {
			t.Errorf("a job failed: %+v, %+v", job, job.Error)
		}
	}
	// The controller has shown the commits of the host all the time.
	eventually("the commits are listed", func() bool {
		n := 0
		for _, job := range hosts.List() {
			if job.Workspace == "alpha" && job.State == jobs.Succeeded {
				n++
			}
		}
		return n >= 3
	})
}
