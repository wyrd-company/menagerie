package commits

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"gopkg.in/yaml.v3"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/backup/backuptest"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// fakeRemote records pushes and fails while fail is set.
type fakeRemote struct {
	mu     sync.Mutex
	pushes []string
	fail   bool
}

func (r *fakeRemote) Push(_ context.Context, _, name string, _ io.Writer) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pushes = append(r.pushes, name)
	if r.fail {
		return false, errors.New("remote unreachable")
	}
	return true, nil
}

func (r *fakeRemote) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pushes)
}

type fixture struct {
	root   *workspace.Root
	remote *fakeRemote
	// repositories are those an assignment can name, by ID. "own" is remote.
	repositories map[string]*fakeRemote
	// unassigned is why the host cannot say where a workspace is backed up, by its name.
	unassigned map[string]error
	jobs       *jobs.Manager
	commits    *Commits
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root, err := workspace.NewRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{root: root, remote: &fakeRemote{}, jobs: jobs.NewManager(context.Background(), jobs.Options{})}
	f.repositories = map[string]*fakeRemote{"backups": {}, "own": f.remote}
	f.unassigned = map[string]error{}
	f.commits = New(f.options(f.jobs))
	t.Cleanup(f.jobs.Wait)
	return f
}

// options back up to the repository of an assignment. This host has assigned each
// workspace to "own".
func (f *fixture) options(manager *jobs.Manager) Options {
	return Options{Root: f.root, Jobs: manager,
		Assigned: func(_ context.Context, name string) (agentprotocol.Assignment, error) {
			return agentprotocol.Assignment{Workspace: name, BackupRepository: &agentprotocol.BackupRepository{ID: "own"}}, f.unassigned[name]
		},
		Remote: func(a agentprotocol.Assignment) Remote { return f.repositories[a.BackupRepository.ID] },
	}
}

// workspace creates a workspace whose branch has a root commit.
func (f *fixture) workspace(t *testing.T, name string) string {
	t.Helper()
	folder, err := f.root.FolderPath(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := backup.Init(folder, name); err != nil {
		t.Fatal(err)
	}
	write(t, folder, ".toha.json", "{}\n")
	write(t, folder, ".gitignore", "*.local\n")
	if _, err := backup.CommitRoot(folder, name, backup.Output{Record: ".toha.json", Reported: []string{".gitignore"}}, "root", io.Discard); err != nil {
		t.Fatal(err)
	}
	return folder
}

func write(t *testing.T, folder, rel, body string) {
	t.Helper()
	p := filepath.Join(folder, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// wait blocks until job ends and returns its snapshot.
func wait(t *testing.T, job *jobs.Job) jobs.Snapshot {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		_, ended, changed := job.EventsAfter(1 << 40)
		if ended {
			return job.Snapshot()
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatal("job did not end")
		}
	}
}

func tip(t *testing.T, folder, name string) string {
	t.Helper()
	repo, err := git.PlainOpen(folder)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(name), false)
	if err != nil {
		t.Fatal(err)
	}
	return ref.Hash().String()
}

func TestACommitJobCommitsThenBacksUp(t *testing.T) {
	f := newFixture(t)
	folder := f.workspace(t, "alpha")
	before := tip(t, folder, "alpha")
	write(t, folder, "notes/new.txt", "new\n")

	job, outcome, err := f.commits.Start("alpha", "docs: add notes")
	if err != nil {
		t.Fatal(err)
	}
	snap := wait(t, job)
	if snap.State != jobs.Succeeded || snap.Operation != agentprotocol.OperationCommit {
		t.Fatalf("job %+v", snap)
	}
	commit, changed, pushed := outcome.Result()
	if !changed || !pushed || commit == before || commit != tip(t, folder, "alpha") {
		t.Fatalf("outcome %s %t %t, tip before %s", commit, changed, pushed, before)
	}
	if f.remote.count() != 1 {
		t.Fatalf("pushes %v", f.remote.pushes)
	}

	// Nothing changed: the branch is pushed again, so a failed backup is
	// retried.
	job, outcome, err = f.commits.Start("alpha", "docs: again")
	if err != nil {
		t.Fatal(err)
	}
	if snap := wait(t, job); snap.State != jobs.Succeeded {
		t.Fatalf("job %+v", snap)
	}
	if again, changed, _ := outcome.Result(); changed || again != commit {
		t.Fatalf("second outcome %s %t", again, changed)
	}
	if f.remote.count() != 2 {
		t.Fatalf("an unchanged workspace was not pushed: %v", f.remote.pushes)
	}
}

func TestAFailedBackupKeepsTheCommit(t *testing.T) {
	f := newFixture(t)
	folder := f.workspace(t, "alpha")
	write(t, folder, "new.txt", "new\n")
	f.remote.fail = true
	job, outcome, err := f.commits.Start("alpha", "chore: x")
	if err != nil {
		t.Fatal(err)
	}
	snap := wait(t, job)
	if snap.State != jobs.Failed || snap.Error.Kind != KindBackupFailed || snap.Phase != "backup" {
		t.Fatalf("job %+v", snap)
	}
	if commit, changed, pushed := outcome.Result(); commit != tip(t, folder, "alpha") || !changed || pushed {
		t.Fatalf("outcome %s %t %t", commit, changed, pushed)
	}
}

func TestAFailedCommitBacksNothingUp(t *testing.T) {
	f := newFixture(t)
	folder, _ := f.root.FolderPath("plain")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	job, outcome, err := f.commits.Start("plain", "chore: x")
	if err != nil {
		t.Fatal(err)
	}
	snap := wait(t, job)
	if snap.State != jobs.Failed || snap.Error.Kind != KindCommitFailed {
		t.Fatalf("job %+v", snap)
	}
	if commit, _, _ := outcome.Result(); commit != "" || f.remote.count() != 0 {
		t.Fatalf("commit %q pushes %v", commit, f.remote.pushes)
	}
}

// TestTheOperationCommitsAnExistingWorkspace commits with the command's message
// and backs up to the repository of the command's assignment.
func TestTheOperationCommitsAnExistingWorkspace(t *testing.T) {
	f := newFixture(t)
	folder := f.workspace(t, "alpha")
	write(t, folder, "new.txt", "new\n")
	op := f.commits.Operation()
	command := func(name string) agentprotocol.StartJob {
		return agentprotocol.StartJob{Operation: agentprotocol.OperationCommit, Assignment: agentprotocol.Assignment{Workspace: name, BackupRepository: &agentprotocol.BackupRepository{ID: "backups"}},
			Parameters: agentprotocol.CommitParameters{Message: "docs: note"}}
	}
	for name, want := range map[string]string{"missing": "workspace-not-found", "..": "invalid-workspace-name"} {
		var refused *agentprotocol.Error
		if _, err := op(t.Context(), command(name)); !errors.As(err, &refused) || refused.Kind != want {
			t.Errorf("%s: %v, want %s", name, err, want)
		}
	}
	runner, err := op(t.Context(), command("alpha"))
	if err != nil {
		t.Fatal(err)
	}
	job, err := f.jobs.Start("alpha", agentprotocol.OperationCommit, runner)
	if err != nil {
		t.Fatal(err)
	}
	if snap := wait(t, job); snap.State != jobs.Succeeded {
		t.Fatalf("job %+v", snap)
	}
	repo, _ := git.PlainOpen(folder)
	head, _ := repo.Head()
	c, _ := repo.CommitObject(head.Hash())
	if c.Message != "docs: note" {
		t.Fatalf("message %q", c.Message)
	}
	if f.remote.count() != 0 || f.repositories["backups"].count() != 1 {
		t.Fatalf("pushed %d times to the workspace's repository and %d to the assignment's", f.remote.count(), f.repositories["backups"].count())
	}
}

// hold starts a job on name that runs until the returned function is
// called.
func hold(t *testing.T, f *fixture, name string) func() {
	t.Helper()
	release := make(chan struct{})
	job, err := f.jobs.Start(name, agentprotocol.OperationStart, func(context.Context, *jobs.Run) error {
		<-release
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	// A test that fails before it releases the job still ends.
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	return func() {
		once.Do(func() { close(release) })
		wait(t, job)
	}
}

type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func TestASweepCommitsOnlyIdleWorkspacesWithChanges(t *testing.T) {
	f := newFixture(t)
	dirty := f.workspace(t, "dirty")
	f.workspace(t, "clean")
	ignored := f.workspace(t, "ignored")
	busy := f.workspace(t, "busy")
	if err := os.Rename(f.workspace(t, "shared"), filepath.Join(filepath.Dir(dirty), ".shared")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(filepath.Dir(dirty), ".shared"), "new.txt", "new\n")
	write(t, dirty, "new.txt", "new\n")
	write(t, ignored, "only.local", "ignored\n")
	write(t, busy, "new.txt", "new\n")
	busyTip := tip(t, busy, "busy")
	release := hold(t, f, "busy")

	var l logs
	started := f.commits.Sweep(l.logf)
	if !slices.Equal(started, []string{"dirty"}) {
		t.Fatalf("started %v", started)
	}
	for _, j := range f.jobs.List() {
		if j.Operation == agentprotocol.OperationCommit {
			wait(t, mustGet(t, f, j.JobID))
		}
	}
	release()
	// A commit queued for the busy workspace would start as soon as its job
	// ended; give it the time to show.
	time.Sleep(100 * time.Millisecond)
	f.jobs.Wait()

	// The busy workspace was skipped, not queued, and its check changed
	// nothing.
	for _, j := range f.jobs.List() {
		if j.Workspace == "busy" && j.Operation == agentprotocol.OperationCommit {
			t.Fatalf("a commit was queued for the busy workspace: %+v", j)
		}
	}
	if tip(t, busy, "busy") != busyTip {
		t.Fatal("the busy workspace's branch moved")
	}
	repo, _ := git.PlainOpen(busy)
	w, _ := repo.Worktree()
	status, _ := w.Status()
	if s := status.File("new.txt"); s.Staging != git.Untracked {
		t.Fatalf("the check staged a file: %+v", s)
	}
	if len(l.lines) != 0 {
		t.Fatalf("logs %v", l.lines)
	}
}

func mustGet(t *testing.T, f *fixture, id string) *jobs.Job {
	t.Helper()
	job, ok := f.jobs.Get(id)
	if !ok {
		t.Fatalf("job %s missing", id)
	}
	return job
}

func TestASweepLogsAnUnreadableWorkspaceWithoutItsError(t *testing.T) {
	f := newFixture(t)
	folder, _ := f.root.FolderPath("plain")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	var l logs
	if started := f.commits.Sweep(l.logf); len(started) != 0 {
		t.Fatalf("started %v", started)
	}
	if len(l.lines) != 1 || l.lines[0] != "menagerie: automatic commit: workspace plain: its changes could not be read" {
		t.Fatalf("logs %q", l.lines)
	}
}

func TestScheduleSweepsOnEachTickOnly(t *testing.T) {
	f := newFixture(t)
	folder := f.workspace(t, "alpha")
	write(t, folder, "new.txt", "new\n")
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.commits.Schedule(ctx, ticks, (&logs{}).logf)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	if n := len(f.jobs.List()); n != 0 {
		t.Fatalf("%d jobs before the first tick", n)
	}
	ticks <- time.Now()
	ticks <- time.Now() // the second tick waits for the first sweep
	cancel()
	<-done
	list := f.jobs.List()
	if len(list) != 1 || list[0].Operation != agentprotocol.OperationCommit {
		t.Fatalf("jobs %+v", list)
	}
	snap := wait(t, mustGet(t, f, list[0].JobID))
	if snap.State != jobs.Succeeded {
		t.Fatalf("job %+v", snap)
	}
	repo, _ := git.PlainOpen(folder)
	head, _ := repo.Head()
	c, _ := repo.CommitObject(head.Hash())
	if _, err := c.File("new.txt"); c.Message != AutomaticMessage || err != nil {
		t.Fatalf("commit %q: %v", c.Message, err)
	}
}

// TestABackupThatHangsEndsAtItsTimeLimit has a Git host that accepts the connection of a backup and
// says nothing. The job ends as its time limit says.
func TestABackupThatHangsEndsAtItsTimeLimit(t *testing.T) {
	f, host := newFixture(t), backuptest.New(t)
	write(t, f.workspace(t, "alpha"), "new.txt", "new\n")
	relay := host.Relay(t)
	relay.Hangs(backuptest.FromHost, 0)
	manager := jobs.NewManager(t.Context(), jobs.Options{Limits: jobs.Limits{Phases: map[string]time.Duration{"backup": 200 * time.Millisecond}}})
	options := f.options(manager)
	options.Remote = func(agentprotocol.Assignment) Remote {
		return &backup.Remote{URL: relay.URL("backups.git"), Auth: backup.AgentAuth(host.AgentPath, relay.KnownHosts)}
	}
	job, _, err := New(options).Start("alpha", AutomaticMessage)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.Done():
	case <-time.After(10 * time.Second):
		t.Error("the job goes on after its time limit")
		relay.Goes()
		<-job.Done()
	}
	if snap := job.Snapshot(); snap.State != jobs.Failed || snap.Error.Kind != jobs.KindTimedOut || snap.Phase != "backup" {
		t.Errorf("the job is %+v, %+v", snap, snap.Error)
	}
}

func TestTheCommitOperationAndItsKindsAreDocumented(t *testing.T) {
	data, err := os.ReadFile("../../../docs/specifications/workspace-api.openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Enum     []string `yaml:"enum"`
					Examples []string `yaml:"examples"`
				} `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if ops := doc.Components.Schemas["JobRequest"].Properties["operation"].Enum; !slices.Contains(ops, agentprotocol.OperationCommit) {
		t.Errorf("operation %s undocumented: %v", agentprotocol.OperationCommit, ops)
	}
	kinds := doc.Components.Schemas["JobError"].Properties["kind"].Examples
	for _, kind := range []string{KindCommitFailed, KindBackupFailed} {
		if !slices.Contains(kinds, kind) {
			t.Errorf("kind %s undocumented", kind)
		}
	}
}

// TestAJobStartedAsMenagerieShutsDownWritesNothing starts a commit job on
// a manager whose context has already ended, as when shutdown begins while
// a request is being admitted.
func TestAJobStartedAsMenagerieShutsDownWritesNothing(t *testing.T) {
	f := newFixture(t)
	folder := f.workspace(t, "alpha")
	before := tip(t, folder, "alpha")
	write(t, folder, "new.txt", "new\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	manager := jobs.NewManager(ctx, jobs.Options{})
	t.Cleanup(manager.Wait)
	c := New(f.options(manager))
	job, outcome, err := c.Start("alpha", "chore: too late")
	if err != nil {
		t.Fatal(err)
	}
	snap := wait(t, job)
	if snap.State != jobs.Failed || snap.Error.Kind != KindCommitFailed || snap.Phase == "commit" {
		t.Fatalf("job %+v", snap)
	}
	if commit, changed, _ := outcome.Result(); commit != "" || changed || tip(t, folder, "alpha") != before || f.remote.count() != 0 {
		t.Fatalf("outcome %s %t, tip %s, pushes %v", commit, changed, tip(t, folder, "alpha"), f.remote.pushes)
	}
}

// TestAWorkspaceWithoutAKnownRepositoryIsNotCommitted starts no commit of a folder that no
// controller assigned to this host, nor of one whose repository is being recorded. A job
// that finds so once it has the slot writes nothing.
func TestAWorkspaceWithoutAKnownRepositoryIsNotCommitted(t *testing.T) {
	f := newFixture(t)
	unknown := errors.New("the controller has not assigned it")
	for _, name := range []string{"alpha", "taken"} {
		write(t, f.workspace(t, name), "new.txt", "new\n")
	}
	f.unassigned["taken"] = unknown
	taken := filepath.Join(f.root.Path(), "taken")
	before := tip(t, taken, "taken")
	if _, _, err := f.commits.Start("taken", "a commit"); !errors.Is(err, ErrNotBackedUp) || !errors.Is(err, unknown) {
		t.Errorf("a commit of it: %v", err)
	}
	var logged []string
	if started := f.commits.Sweep(func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }); !slices.Equal(started, []string{"alpha"}) || len(logged) != 0 {
		t.Errorf("a sweep commits %v and says %q", started, logged)
	}
	f.jobs.Wait()
	delete(f.unassigned, "taken")
	release := make(chan struct{})
	options := f.options(f.jobs)
	looks := 0
	options.Assigned = func(context.Context, string) (agentprotocol.Assignment, error) {
		if looks++; looks == 1 {
			return agentprotocol.Assignment{BackupRepository: &agentprotocol.BackupRepository{ID: "own"}}, nil
		}
		<-release
		return agentprotocol.Assignment{}, unknown
	}
	job, _, err := New(options).Start("taken", "a commit")
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	if snap := wait(t, job); snap.State != jobs.Failed || snap.Error.Kind != KindCommitFailed {
		t.Errorf("the job is %+v %+v", snap, snap.Error)
	}
	if got := tip(t, taken, "taken"); got != before || f.remote.count() != 1 {
		t.Errorf("the branch moved from %s to %s, and %d backups were made", before, got, f.remote.count())
	}
}
