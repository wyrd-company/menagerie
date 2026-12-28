package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/firststart"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// bareHost is a host without a container, as a start reads it.
type bareHost struct {
	noContainers
	hostname
}

func (bareHost) Definition(string) (devcontainer.Definition, error) {
	return devcontainer.Definition{}, nil
}
func (bareHost) ContainerHolder(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (bareHost) ContainerNames(context.Context, string) ([]string, error) { return nil, nil }

// TestAHostKeepsItsWorkspacesWithAnAgentOfItsOwn splits a process with both roles: it is the
// controller alone from then on, and the host's agent is another process, which dials it over SSH.
// Once a manager has approved the agent's key, the host has its workspaces as before, each with its
// ID and its backup repository, whether the agent got its earlier data or begins with new ones.
func TestAHostKeepsItsWorkspacesWithAnAgentOfItsOwn(t *testing.T) {
	for name, moved := range map[string]bool{"with its earlier data": true, "with new data": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := errors.Join(os.MkdirAll(filepath.Join(dir, "alpha", ".git"), 0o755), os.WriteFile(filepath.Join(dir, "alpha", ".git", "HEAD"), nil, 0o644)); err != nil {
				t.Fatal(err)
			}
			root, err := workspace.NewRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			docker := bareHost{hostname: hostname{name: "crane"}}
			before, own := t.TempDir(), t.TempDir()
			at := func(folder string) firststart.Options {
				return firststart.Options{Controller: filepath.Join(folder, "menagerie.db"), Agent: filepath.Join(folder, "agent.db"), Runtime: docker, Workspaces: root,
					Records: firststart.Records{Folder: filepath.Join(folder, "records")}, Logf: func(string, ...any) {}}
			}
			agentOn := func(held *agentstore.Store) agent.Options {
				return agent.Options{Data: held, HostRequests: agent.HostRequests{Root: root, Status: docker}, Jobs: jobs.NewManager(t.Context(), jobs.Options{}),
					Host: func() agentprotocol.Host { return host(&config.Config{}, root) }}
			}

			// Both roles.
			decided, held, err := firststart.Run(t.Context(), at(before))
			if err != nil {
				t.Fatal(err)
			}
			called, err := ownHost(t.Context(), held, decided, docker)
			if err != nil {
				t.Fatal(err)
			}
			_, disconnect, err := connectAgent(t.Context(), called, controller.Options{Version: "1.0.0", Data: decided}, agentOn(held))
			if err != nil {
				t.Fatal(err)
			}
			repository, err := decided.RegisterBackupRepository(t.Context(), store.BackupRepository{Name: "Backups", URL: "ssh://git@git.example.test/backups.git"})
			if err != nil {
				t.Fatal(err)
			}
			var id string
			if err := decided.Update(t.Context(), func(tx *store.Tx) (err error) {
				if id, err = tx.WorkspaceID("alpha"); err != nil {
					return err
				}
				return tx.SetWorkspaceBackupRepository("alpha", repository.ID)
			}); err != nil || id == "" {
				t.Fatalf("alpha is %q, %v", id, err)
			}
			disconnect()
			if err := errors.Join(decided.Close(), held.Close()); err != nil {
				t.Fatal(err)
			}

			// The controller alone.
			if decided, err = firststart.RunController(t.Context(), at(before)); err != nil {
				t.Fatal(err)
			}
			defer decided.Close()
			key, _, err := agentsession.LoadOrCreateKey(filepath.Join(before, "controller-key"))
			if err != nil {
				t.Fatal(err)
			}
			running, stop := context.WithCancel(context.Background())
			hosts, err := controller.New(running, controller.Options{Version: "1.0.0", Data: decided, HostKey: key, Alone: true})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { stop(); hosts.Wait() }()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = hosts.Serve(listener) }()

			// The agent alone, on the same workspaces.
			if moved {
				if err := os.Rename(filepath.Join(before, "agent.db"), filepath.Join(own, "agent.db")); err != nil {
					t.Fatal(err)
				}
			}
			if held, _, err = firststart.RunAgent(t.Context(), at(own)); err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			if called, err = hostName(t.Context(), held, docker, ""); err != nil {
				t.Fatal(err)
			}
			dial, err := agentsession.Enroll(agentsession.SSH{Address: listener.Addr().String(), HostKey: hosts.HostKey(), Name: called}, filepath.Join(own, "agent-key"), func(string, ...any) {})
			if err != nil {
				t.Fatal(err)
			}
			defer dialController(t.Context(), agentOn(held), dial.Dial)()
			eventually := func(what string, is func() bool) {
				t.Helper()
				for deadline := time.Now().Add(20 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("this has not happened: %s", what)
					}
				}
			}
			listed := func() (host controller.EnrolledHost, pending []controller.PendingKey) {
				t.Helper()
				all, pending, err := hosts.Enrolled(t.Context())
				if err != nil || len(all) != 1 {
					t.Fatalf("the hosts are %+v, %v", all, err)
				}
				return all[0], pending
			}
			eventually("the key waits for an approval, in place of the host's", func() bool {
				_, pending := listed()
				return len(pending) == 1 && pending[0].Name == "crane" && pending[0].Replaces
			})
			fingerprint := ssh.FingerprintSHA256(dial.Key.PublicKey())
			if err := hosts.Approve(t.Context(), "crane", fingerprint); err != nil {
				t.Fatal(err)
			}
			eventually("the host has its first inventory over SSH", func() bool {
				is, _ := listed()
				return is.Connected && is.Described != nil
			})
			waiting, enough := context.WithTimeout(t.Context(), 20*time.Second)
			defer enough()
			if err := hosts.AwaitInventory(waiting, "crane"); err != nil {
				t.Fatal(err)
			}

			if is, _ := listed(); is.Own || is.Key != fingerprint || !slices.Equal(is.Workspaces, []string{"alpha"}) || len(is.NamesTaken) != 0 {
				t.Errorf("the host is %+v", is)
			}
			if err := decided.Update(t.Context(), func(tx *store.Tx) error {
				if now, err := tx.WorkspaceID("alpha"); err != nil || now != id {
					t.Errorf("the workspace is %q now, %v, not %q", now, err, id)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			// The agent commits and backs it up by itself from here on.
			if _, err := held.See(t.Context(), root); err != nil {
				t.Fatal(err)
			}
			eventually("the agent knows where alpha backs up", func() bool {
				a, err := held.BackedUp(t.Context(), "alpha")
				return err == nil && a.WorkspaceID == id && a.BackupRepository != nil && a.BackupRepository.ID == repository.ID
			})
			// The way back is closed, and says so.
			stop()
			hosts.Wait()
			if err := decided.Close(); err != nil {
				t.Fatal(err)
			}
			if _, _, err := firststart.Run(t.Context(), at(before)); err == nil {
				t.Error("a start with both roles takes the host back")
			}
		})
	}
}
