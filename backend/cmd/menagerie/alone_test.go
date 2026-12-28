package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/backup/backuptest"
	"github.com/wyrd-company/menagerie/backend/internal/backups"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
	"github.com/wyrd-company/menagerie/backend/internal/workspacesocket"
)

// TestCommitsAreBackedUpWithoutTheController has the agent learn where its workspaces back
// up, and then runs what a host does by itself with the controller's side stopped and its
// data gone: the schedule and the workspaces' sockets, in a new process of the agent. Both
// reach the branch at the Git host. A folder whose name another host has is left as it is.
func TestCommitsAreBackedUpWithoutTheController(t *testing.T) {
	git := backuptest.New(t)
	t.Setenv("SSH_KNOWN_HOSTS", git.KnownHosts)
	remote := filepath.Join(git.Dir, "backups.git")
	if _, err := gogit.PlainInit(remote, true); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	root, err := workspace.NewRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, file, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name, file), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"alpha", "taken"} {
		folder := filepath.Join(dir, name)
		if err := errors.Join(os.Mkdir(folder, 0o755), backup.Init(folder, name)); err != nil {
			t.Fatal(err)
		}
		write(name, ".toha.json", "{}\n")
		if _, err := backup.CommitRoot(folder, name, backup.Output{Record: ".toha.json"}, "root", io.Discard); err != nil {
			t.Fatal(err)
		}
	}

	// The controller tells the agent once.
	state := t.TempDir()
	path := filepath.Join(state, "agent.db")
	held, err := agentstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	decided, err := store.Open(filepath.Join(state, "menagerie.db"))
	if err != nil {
		t.Fatal(err)
	}
	repository, err := decided.RegisterBackupRepository(t.Context(), store.BackupRepository{Name: "Backups", URL: git.URL("backups.git"), Credential: store.Credential{Key: backuptest.AuthorizedKey(git.UserKey)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(decided.AddHost(t.Context(), "another-host"), decided.Update(t.Context(), func(tx *store.Tx) error { return tx.AddWorkspace("taken", "another-host") })); err != nil {
		t.Fatal(err)
	}
	t.Run("with the controller", func(t *testing.T) {
		cfg := &config.Config{WorkspaceRoot: dir, TemplateService: config.TemplateService{Socket: filepath.Join(state, "absent.sock")}}
		compose(t, composition{cfg: cfg, root: root, data: decided, held: held, runtime: devcontainer.New(nil, devcontainer.Options{}), jobs: jobs.NewManager(t.Context(), jobs.Options{})})
		if err := decided.Update(t.Context(), func(tx *store.Tx) error {
			return errors.Join(tx.SetWorkspaceBackupRepository("alpha", repository.ID), tx.SetWorkspaceBackupRepository("taken", repository.ID))
		}); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if a, err := held.BackedUp(t.Context(), "alpha"); err == nil && a.BackupRepository != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the agent is not told where alpha backs up")
			}
		}
	})
	if err := errors.Join(decided.Close(), held.Close()); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(filepath.Join(state, "menagerie.db"+suffix)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}

	// A new process of the agent, alone.
	if held, err = agentstore.Open(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	manager := jobs.NewManager(ctx, jobs.Options{Place: agent.Places(held, root)})
	t.Cleanup(manager.Wait)
	t.Cleanup(cancel)
	own := newCommits(root, held, &backups.Repositories{Credentials: gitCredentials(&config.Config{WyrwoodDirectory: filepath.Dir(git.AgentPath)}, nil)}, manager)
	branch := func(name, file string) string {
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
		found, err := commit.File(file)
		if err != nil {
			return ""
		}
		text, _ := found.Contents()
		return text
	}

	// The schedule.
	write("alpha", "notes.txt", "one\n")
	write("taken", "notes.txt", "of nobody here\n")
	var logged []string
	ticks, swept := make(chan time.Time), make(chan struct{})
	go func() {
		defer close(swept)
		own.Schedule(ctx, ticks, func(format string, _ ...any) { logged = append(logged, format) })
	}()
	ticks <- time.Now()
	// The next tick is taken once the sweep of the first is over.
	ticks <- time.Now()
	manager.Wait()
	if got := branch("alpha", "notes.txt"); got != "one\n" {
		t.Errorf("after a scheduled commit the branch has %q; the jobs are %+v", got, manager.List())
	}
	if len(logged) > 0 {
		t.Errorf("the schedule logs %q", logged)
	}

	// The workspace's socket.
	folder, err := os.MkdirTemp("", "ws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(folder) })
	client := filepath.Join(t.TempDir(), workspacesocket.ClientName)
	if err := os.WriteFile(client, []byte("sample client"), 0o755); err != nil {
		t.Fatal(err)
	}
	sockets, err := workspaceSockets(ctx, &config.Config{WorkspaceSocket: &config.WorkspaceSocket{Folder: folder}}, root, nil, own, client, &devcontainer.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sockets.Close)
	ask := func(name string) (int, string) {
		t.Helper()
		c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(folder, name, devcontainer.WorkspaceSocketName))
		}}}
		resp, err := c.Post("http://workspace"+workspacesocket.CommitsPath, "application/json", bytes.NewReader([]byte(`{"message":"docs: note"}`)))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	// The workspace root is away, and an empty folder is in its place.
	if err := errors.Join(os.Rename(dir, dir+".away"), os.Mkdir(dir, 0o755)); err != nil {
		t.Fatal(err)
	}
	ran := len(manager.List())
	if status, body := ask("alpha"); status != http.StatusConflict || !strings.Contains(body, `"workspace-busy"`) || strings.Contains(body, "activeJobId") {
		t.Errorf("a commit without the workspace root: %d %s", status, body)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 || len(manager.List()) != ran {
		t.Errorf("a commit without the workspace root leaves %v, %v, and the jobs %+v", left, err, manager.List())
	}
	if err := errors.Join(os.Remove(dir), os.Rename(dir+".away", dir)); err != nil {
		t.Fatal(err)
	}

	// It is back.
	write("alpha", "notes.txt", "two\n")
	if status, body := ask("alpha"); status != http.StatusOK || !strings.Contains(body, `"pushed":true`) {
		t.Errorf("a commit through the socket: %d %s", status, body)
	}
	if got := branch("alpha", "notes.txt"); got != "two\n" {
		t.Errorf("after a commit through the socket the branch has %q", got)
	}

	// The folder whose name another host has.
	if status, body := ask("taken"); status != http.StatusNotFound {
		t.Errorf("a commit of another host's name: %d %s", status, body)
	}
	if dirty, err := backup.Pending(filepath.Join(dir, "taken"), "taken"); err != nil || !dirty {
		t.Errorf("the folder is committed: %v", err)
	}
	if got := branch("taken", ".toha.json"); got != "" {
		t.Error("the folder is backed up to the other workspace's branch")
	}
	if ran := manager.List(); slices.ContainsFunc(ran, func(j jobs.Snapshot) bool { return j.Workspace != "alpha" || j.State != jobs.Succeeded }) || len(ran) != 2 {
		t.Errorf("the jobs are %+v", ran)
	}
	cancel()
	<-swept
}
