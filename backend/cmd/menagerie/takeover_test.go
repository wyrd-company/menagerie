package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/backup/backuptest"
	"github.com/wyrd-company/menagerie/backend/internal/backups"
	"github.com/wyrd-company/menagerie/backend/internal/commits"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/firststart"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// joining is an install with a Git host that has become the agent of another controller, whose host
// "first" has a workspace shared on the same backup branch as the install's. The key of the install
// waits for its approval.
type joining struct {
	*testing.T
	git *backuptest.Host
	// relay is the way of the install to its Git host.
	relay *backuptest.Relay
	// remote is the backup repository, dir the workspace root with the workspaces alpha and shared,
	// and kept the name that the other controller has for the repository.
	remote, dir, kept string
	repositories      *backups.Repositories
	hosts             *controller.Controller
	there             *store.Store
	held              *agentstore.Store
	manager           *jobs.Manager
	// ticks have the schedule of the host sweep.
	ticks chan time.Time
	key   string
	// stops ends the process of the install.
	stops func()

	mu     sync.Mutex
	logged []string
}

func joins(t *testing.T) *joining {
	t.Helper()
	j := &joining{T: t, git: backuptest.New(t), dir: t.TempDir(), kept: "Everything", ticks: make(chan time.Time)}
	j.relay = j.git.Relay(t)
	t.Setenv("SSH_KNOWN_HOSTS", j.git.KnownHosts+string(os.PathListSeparator)+j.relay.KnownHosts)
	j.remote = filepath.Join(j.git.Dir, "backups.git")
	if _, err := gogit.PlainInit(j.remote, true); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	root, err := workspace.NewRoot(j.dir)
	if err != nil {
		t.Fatal(err)
	}
	workspacesIn(t, j.dir, "alpha", "shared")
	docker := bareHost{hostname: hostname{name: "crane"}}
	options := firststart.Options{Controller: filepath.Join(state, "menagerie.db"), Agent: filepath.Join(state, "agent.db"), Runtime: docker, Workspaces: root,
		Records: firststart.Records{Folder: filepath.Join(state, "records")}, Logf: t.Logf}
	repository := store.BackupRepository{Name: "Backups", URL: j.relay.URL("backups.git"), Credential: store.Credential{Key: backuptest.AuthorizedKey(j.git.UserKey)}}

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
	j.there = there
	t.Cleanup(func() { _ = there.Close() })
	repository.Name = j.kept
	if _, err := there.RegisterBackupRepository(t.Context(), repository); err != nil {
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
	if j.hosts, err = controller.New(running, controller.Options{Version: "1.0.0", Data: there, HostKey: key, Alone: true, Logf: t.Logf}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop(); j.hosts.Wait() })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = j.hosts.Serve(listener) }()

	// The install starts as an agent alone.
	held, handOver, err := firststart.RunAgent(t.Context(), options)
	if err != nil || handOver == nil {
		t.Fatalf("it hands over %+v, %v", handOver, err)
	}
	t.Cleanup(func() { _ = held.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	credentials := gitCredentials(&config.Config{WyrwoodDirectory: filepath.Dir(j.git.AgentPath)}, nil)
	j.held, j.manager, j.repositories = held, jobs.NewManager(ctx, jobs.Options{Place: agent.Places(held, root)}), &backups.Repositories{Credentials: credentials}
	go newCommits(root, held, j.repositories, j.manager).Schedule(ctx, j.ticks, t.Logf)
	dial, err := agentsession.Enroll(agentsession.SSH{Address: listener.Addr().String(), HostKey: j.hosts.HostKey(), Name: "office"}, filepath.Join(state, "agent-key"), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	j.key = ssh.FingerprintSHA256(dial.Key.PublicKey())
	leave := dialController(ctx, agent.Options{Data: held, HandOver: handOver, Jobs: j.manager, HostRequests: agent.HostRequests{Root: root, Status: docker, Credentials: credentials},
		Host: func() agentprotocol.Host { return host(&config.Config{}, root) }, Logf: j.logs}, dial.Dial)
	j.stops = sync.OnceFunc(func() { cancel(); leave(); j.manager.Wait() })
	t.Cleanup(j.stops)
	// A test that fails while its Git host hangs ends too.
	t.Cleanup(j.relay.Goes)
	return j
}

// workspacesIn makes folders of workspaces that have been created.
func workspacesIn(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		folder := filepath.Join(dir, name)
		if err := errors.Join(os.Mkdir(folder, 0o755), backup.Init(folder, name), os.WriteFile(filepath.Join(folder, ".toha.json"), []byte("{}\n"), 0o644)); err != nil {
			t.Fatal(err)
		}
		if _, err := backup.CommitRoot(folder, name, backup.Output{Record: ".toha.json"}, "root", io.Discard); err != nil {
			t.Fatal(err)
		}
	}
}

// logs is the log of the agent.
func (j *joining) logs(format string, args ...any) {
	j.Logf(format, args...)
	j.mu.Lock()
	defer j.mu.Unlock()
	j.logged = append(j.logged, fmt.Sprintf(format, args...))
}

func (j *joining) says(text string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.ContainsFunc(j.logged, func(line string) bool { return strings.Contains(line, text) })
}

func (j *joining) eventually(what string, is func() bool) {
	j.Helper()
	for deadline := time.Now().Add(20 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			j.Fatalf("this has not happened: %s", what)
		}
	}
}

// branch is what the notes of a workspace are in its backup branch.
func (j *joining) branch(name string) string {
	j.Helper()
	repo, err := gogit.PlainOpen(j.remote)
	if err != nil {
		j.Fatal(err)
	}
	at, err := repo.Reference(plumbing.NewBranchReferenceName(name), true)
	if err != nil {
		return ""
	}
	commit, err := repo.CommitObject(at.Hash())
	if err != nil {
		j.Fatal(err)
	}
	found, err := commit.File("notes.txt")
	if err != nil {
		return ""
	}
	text, _ := found.Contents()
	return text
}

func (j *joining) writes(dir, name, notes string) {
	j.Helper()
	if err := os.WriteFile(filepath.Join(dir, name, "notes.txt"), []byte(notes), 0o644); err != nil {
		j.Fatal(err)
	}
}

// sweeps runs the schedule of the host. The next tick is taken once the sweep of the first is over.
func (j *joining) sweeps() {
	j.ticks <- time.Now()
	j.ticks <- time.Now()
}

// office is what the controller has of the takeover of the host.
func (j *joining) office() *controller.HostTakeover {
	j.Helper()
	all, _, err := j.hosts.Enrolled(j.Context())
	if err != nil {
		j.Fatal(err)
	}
	for _, h := range all {
		if h.Name == "office" {
			return h.Takeover
		}
	}
	return nil
}

// approved has a manager approve the key, and waits until the offer waits for them.
func (j *joining) approved() {
	j.Helper()
	j.eventually("the key is pending", func() bool {
		_, pending, err := j.hosts.Enrolled(j.Context())
		return err == nil && len(pending) == 1 && pending[0].Fingerprint == j.key
	})
	if err := j.hosts.Approve(j.Context(), "office", j.key); err != nil {
		j.Fatal(err)
	}
	j.eventually("the offer waits", func() bool { return j.office() != nil })
}

func (j *joining) confirmed() {
	j.Helper()
	if err := j.hosts.ConfirmTakeover(j.Context(), "office", j.office().Offer, []string{"shared"}); err != nil {
		j.Fatal(err)
	}
}

// TestAnInstallIsBackedUpThroughoutItsTakeover has an install become the agent of another
// controller, and commits on its schedule at each stage: before its key is approved, while a manager
// has to confirm, and after it. The workspace whose name another host has goes on as before until
// the answer, on the branch that both hosts had, and is left alone from then on.
func TestAnInstallIsBackedUpThroughoutItsTakeover(t *testing.T) {
	j := joins(t)
	// backs has something change in both workspaces, runs the schedule, and says what their branches
	// have then.
	backs := func(stage string, shared bool) {
		t.Helper()
		j.writes(j.dir, "alpha", stage)
		j.writes(j.dir, "shared", stage)
		want := j.branch("shared")
		j.sweeps()
		j.manager.Wait()
		if got := j.branch("alpha"); got != stage {
			t.Errorf("%s: the branch of alpha has %q", stage, got)
		}
		if shared {
			want = stage
		}
		if got := j.branch("shared"); got != want {
			t.Errorf("%s: the branch of shared has %q, not %q", stage, got, want)
		}
	}

	backs("before the approval", true)
	j.approved()
	backs("while a manager has to confirm", true)
	j.confirmed()
	j.eventually("the host has the assignments of its controller", func() bool {
		a, err := j.held.BackedUp(t.Context(), "alpha")
		return err == nil && a.BackupRepository != nil && a.BackupRepository.Name == j.kept
	})
	backs("after it was taken over", false)
	if report := j.office().Report; report == nil || !slices.Equal(report.Workspaces, []string{"alpha"}) || len(report.Kept) != 1 || !strings.Contains(report.Kept[0].Message, "This host called it Backups.") {
		t.Errorf("the report is %+v", report)
	}
	if dirty, err := backup.Pending(filepath.Join(j.dir, "shared"), "shared"); err != nil || !dirty {
		t.Errorf("the folder of the taken name is committed: %v", err)
	}
	for _, job := range j.manager.List() {
		if job.State != jobs.Succeeded {
			t.Errorf("a job failed: %+v, %+v", job, job.Error)
		}
	}
	// The controller has shown the commits of the host all the time.
	for _, name := range []string{"alpha", "shared"} {
		want := map[string]int{"alpha": 3, "shared": 2}[name]
		j.eventually(fmt.Sprintf("%d commits of %s are listed", want, name), func() bool {
			n := 0
			for _, job := range j.hosts.List() {
				if job.Workspace == name && job.State == jobs.Succeeded && job.Host == "office" {
					n++
				}
			}
			return n >= want
		})
	}
}

// TestABackupThatRunsAtTheAnswerEndsWithIt has the push of the workspace whose name another host has
// be under way as the offer is settled. It ends before the host says that nothing here backs the
// folder up any more, so it does not land on the branch later. What the host had pushed before stays
// there until the other workspace is committed: its schedule finds no change, and a commit that a
// manager asks for puts the branch right.
func TestABackupThatRunsAtTheAnswerEndsWithIt(t *testing.T) {
	j := joins(t)
	// The workspace that keeps the name, on its own host. The managers' commits are its own.
	first := t.TempDir()
	workspacesIn(t, first, "shared")
	root, err := workspace.NewRoot(first)
	if err != nil {
		t.Fatal(err)
	}
	keeper := jobs.NewManager(t.Context(), jobs.Options{})
	at := agentprotocol.Assignment{Workspace: "shared", WorkspaceID: agentprotocol.NewID(), Role: agentprotocol.RoleActive,
		BackupRepository: &agentprotocol.BackupRepository{ID: "everything", Name: j.kept, URL: j.git.URL("backups.git"), Credential: &agentprotocol.Credential{SSHKey: backuptest.AuthorizedKey(j.git.UserKey)}}}
	keeps := commits.New(commits.Options{Root: root, Jobs: keeper, Assigned: func(context.Context, string) (agentprotocol.Assignment, error) { return at, nil },
		Remote: func(a agentprotocol.Assignment) commits.Remote { return j.repositories.For(a) }})
	commit := func() {
		t.Helper()
		job, _, err := keeps.Start("shared", "asked for by a manager")
		if err != nil {
			t.Fatal(err)
		}
		if <-job.Done(); job.Snapshot().State != jobs.Succeeded {
			t.Fatalf("the commit of the workspace that keeps the name: %+v", job.Snapshot().Error)
		}
	}
	j.writes(first, "shared", "of the first host")
	commit()

	j.approved()
	j.writes(j.dir, "shared", "of the office, pushed before the answer")
	j.sweeps()
	j.manager.Wait()
	// The next push is held as the client waits for what the branch is at.
	arrived, goes := make(chan struct{}), make(chan struct{})
	goOn := sync.OnceFunc(func() { close(goes) })
	defer goOn()
	hold := sync.OnceFunc(func() { close(arrived); <-goes })
	j.git.Before(func(string) { hold() })
	j.writes(j.dir, "shared", "of the office, not pushed before the answer")
	j.sweeps()
	<-arrived
	job, ok := j.manager.Active("shared")
	if !ok {
		t.Fatal("no job of shared runs")
	}
	j.confirmed()
	j.eventually("the host says that shared is not backed up any more", func() bool { return j.says("shared is not committed or backed up here any more") })
	if snap := job.Snapshot(); snap.State != jobs.Failed || snap.Error.Kind != agent.KindNameTaken {
		t.Errorf("by then the job is %+v, %+v", snap, snap.Error)
	}
	goOn()
	j.git.Wait()
	if got := j.branch("shared"); got != "of the office, pushed before the answer" {
		t.Errorf("after the answer the branch of shared has %q", got)
	}
	j.eventually("the end of the job is listed, for the host that ran it", func() bool {
		return slices.ContainsFunc(j.hosts.List(), func(s jobs.Snapshot) bool {
			return s.JobID == job.ID() && s.Host == "office" && s.Error != nil && s.Error.Kind == agent.KindNameTaken
		})
	})

	if started := keeps.Sweep(t.Logf); len(started) != 0 {
		t.Errorf("the schedule commits %v without a change", started)
	}
	commit()
	if got := j.branch("shared"); got != "of the first host" {
		t.Errorf("after a commit of the workspace that keeps the name its branch has %q", got)
	}
}

// TestATakeoverDoesNotWaitForAGitHostThatHangs has the push of the workspace whose name another host
// has hang as the offer is settled: the Git host accepts the connection and says nothing. The job
// ends nevertheless, so the host joins and reports its other workspace, and the push does not land
// once the Git host answers. Then a push hangs as the process is to stop, and it stops.
func TestATakeoverDoesNotWaitForAGitHostThatHangs(t *testing.T) {
	j := joins(t)
	j.approved()
	j.writes(j.dir, "shared", "of the office")
	hung := j.relay.Hangs(backuptest.FromHost, 0)
	j.sweeps()
	<-hung
	job, ok := j.manager.Active("shared")
	if !ok {
		t.Fatal("no job of shared runs")
	}
	j.confirmed()
	j.eventually("the host says that shared is not backed up any more", func() bool { return j.says("shared is not committed or backed up here any more") })
	if snap := job.Snapshot(); snap.State != jobs.Failed || snap.Error.Kind != agent.KindNameTaken {
		t.Errorf("by then the job is %+v, %+v", snap, snap.Error)
	}
	j.eventually("the host has reported its other workspace", func() (found bool) {
		if err := j.there.Update(t.Context(), func(tx *store.Tx) (err error) { _, found, err = tx.Report("office", "alpha"); return err }); err != nil {
			t.Fatal(err)
		}
		return found
	})
	j.relay.Goes()
	j.git.Wait()
	if got := j.branch("shared"); got != "" {
		t.Errorf("once the Git host answers the branch of shared has %q", got)
	}

	hung = j.relay.Hangs(backuptest.FromHost, 0)
	j.writes(j.dir, "alpha", "of the office")
	j.sweeps()
	<-hung
	stopped := make(chan struct{})
	go func() { j.stops(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Error("the process does not stop while a push hangs")
		j.relay.Goes()
		<-stopped
	}
}
