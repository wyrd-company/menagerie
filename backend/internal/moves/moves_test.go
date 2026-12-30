// ---
// relationships:
//   validates: [workspace-moves, moved-workspace-runs-on-two-hosts]
// ---

package moves

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	git "github.com/go-git/go-git/v5"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

const (
	moveID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	otherM = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	oldID  = "cccccccccccccccccccccccccccccccc"
	newID  = "dddddddddddddddddddddddddddddddd"
	sample = "sample"
)

// menagerieCopy is the program that the containers run, built once.
var menagerieCopy = sync.OnceValues(func() (string, error) {
	folder, err := os.MkdirTemp("", "menagerie-copy-test-")
	if err != nil {
		return "", err
	}
	path := filepath.Join(folder, "menagerie-copy")
	out, err := exec.Command("go", "build", "-o", path, "../../cmd/menagerie-copy").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, out)
	}
	return path, nil
})

func TestMain(m *testing.M) {
	code := m.Run()
	if path, err := menagerieCopy(); err == nil {
		_ = os.RemoveAll(filepath.Dir(path))
	}
	os.Exit(code)
}

// two are the hosts of a move, which share nothing but the copies that the controller joins.
type two struct {
	*testing.T
	source, destination *host
	// move is the one whose steps begin sends, and chosen are its volumes.
	move   string
	chosen []string
	// repository is that of the workspace's backups, nil for none.
	repository *agentprotocol.BackupRepository

	mu      sync.Mutex
	waiting map[string]agentsession.Stream
	// slow has no byte of a copy pass, and opened are the streams that cuts closes.
	slow   bool
	opened []agentsession.Stream
}

// host is a host with a Docker Engine that a test looks into.
type host struct {
	t    *two
	name string
	*Moves
	root *workspace.Root
	data *agentstore.Store
	jobs *jobs.Manager
	// stops ends the host's process.
	stops  func()
	engine *engine
}

// engine stands for Docker and for the provisioning of a host.
type engine struct {
	h *host

	mu         sync.Mutex
	containers map[string]*devcontainer.Container
	made       int
	volumes    map[string]string
	folders    map[string]string // of each volume
	users      []devcontainer.Other
	volumeUser map[string][]devcontainer.Other
	needs      devcontainer.Needs
	lacks      []agentprotocol.Error
	// fails is asked before each change, by the change's name.
	fails func(what string) error
	did   []string
	// during runs while a container copies.
	during func()
}

func (e *engine) does(what string) error {
	e.mu.Lock()
	e.did = append(e.did, what)
	fails := e.fails
	e.mu.Unlock()
	if fails != nil {
		return fails(what)
	}
	return nil
}

func (e *engine) runs() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.containers {
		if c.Running {
			return true
		}
	}
	return false
}

// reboot is a restart of the host: Docker starts what its restart policy says.
func (e *engine) reboot() {
	e.mu.Lock()
	for _, c := range e.containers {
		c.Running = !c.Restart.IsNone()
	}
	e.mu.Unlock()
	e.h.t.once()
}

// once fails when both hosts run the workspace.
func (t *two) once() {
	t.Helper()
	if t.source.engine.runs() && t.destination.engine.runs() {
		t.Error("both hosts run the workspace")
	}
}

func (e *engine) make(running bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.made++
	id := fmt.Sprintf("%s-%d", e.h.name, e.made)
	e.containers[id] = &devcontainer.Container{ID: id, Name: sample, Running: running, Restart: container.RestartPolicy{Name: "unless-stopped"}}
}

func (e *engine) Containers(context.Context, string, devcontainer.Progress) (out []devcontainer.Container, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.containers {
		out = append(out, *c)
	}
	slices.SortFunc(out, func(a, b devcontainer.Container) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (e *engine) SetRestart(_ context.Context, containers []devcontainer.Container, never bool) error {
	if err := e.does("restart"); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range containers {
		if now := e.containers[c.ID]; now != nil {
			if now.Restart = c.Restart; never {
				now.Restart = container.RestartPolicy{Name: "no"}
			}
		}
	}
	return nil
}

func (e *engine) StartContainers(_ context.Context, containers []devcontainer.Container, _ devcontainer.Progress) (bool, error) {
	if err := e.does("start"); err != nil {
		return false, err
	}
	all := true
	e.mu.Lock()
	for _, c := range containers {
		if now := e.containers[c.ID]; c.Running && now == nil {
			all = false
		} else if c.Running {
			now.Running = true
		}
	}
	e.mu.Unlock()
	e.h.t.once()
	return all, nil
}

func (e *engine) RemoveContainers(context.Context, string, devcontainer.Progress) error {
	if err := e.does("remove"); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	clear(e.containers)
	return nil
}

func (e *engine) Stop(context.Context, string, devcontainer.Progress) error {
	if err := e.does("stop"); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.containers {
		c.Running = false
	}
	return nil
}

func (e *engine) Status(context.Context, string) (devcontainer.Status, error) {
	if e.runs() {
		return devcontainer.Status{State: devcontainer.StateRunning}, nil
	}
	return devcontainer.Status{State: devcontainer.StateStopped}, nil
}

func (e *engine) BuildImage(context.Context, string, devcontainer.Progress) error {
	return e.does("build")
}

func (e *engine) Needs(context.Context, string, devcontainer.Progress) (devcontainer.Needs, error) {
	return e.needs, nil
}

func (e *engine) Missing(_ context.Context, sources, networks []string, _ devcontainer.Progress) (noSources, noNetworks []string, err error) {
	for _, s := range sources {
		if strings.Contains(s, "missing") {
			noSources = append(noSources, s)
		}
	}
	for _, n := range networks {
		if strings.Contains(n, "missing") {
			noNetworks = append(noNetworks, n)
		}
	}
	return noSources, noNetworks, nil
}

func (e *engine) ContainerHolder(_ context.Context, name string) (string, bool, error) {
	return "/elsewhere", name == "taken", nil
}

func (e *engine) FolderUsers(context.Context, string, devcontainer.Progress) ([]devcontainer.Other, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.users, nil
}

func (e *engine) VolumeUsers(_ context.Context, _, name string, _ devcontainer.Progress) ([]devcontainer.Other, error) {
	return e.volumeUser[name], nil
}

func (e *engine) Volume(_ context.Context, name string) (*devcontainer.Volume, error) {
	of, there := e.volumes[name]
	if !there {
		return nil, nil
	}
	return &devcontainer.Volume{Made: "of " + e.folders[name], Of: of}, nil
}

func (e *engine) MakeVolume(_ context.Context, name, of string) error {
	if _, there := e.volumes[name]; !there {
		e.volumes[name] = of
	}
	if e.folders[name] == "" {
		e.folders[name] = e.h.t.TempDir()
	}
	return nil
}

func (e *engine) Start(_ context.Context, _ string, _ devcontainer.Progress) error {
	if err := e.does("start anew"); err != nil {
		return err
	}
	e.mu.Lock()
	had := len(e.containers) > 0
	for _, c := range e.containers {
		c.Running = true
	}
	e.mu.Unlock()
	if !had {
		e.make(true)
	}
	e.h.t.once()
	return nil
}

func (e *engine) StartMoved(ctx context.Context, folder string, p devcontainer.Progress, created func(context.Context) error) error {
	e.make(false)
	if err := e.does("create"); err != nil {
		return err
	}
	if err := created(ctx); err != nil {
		return err
	}
	if err := e.Start(ctx, folder, p); err != nil {
		return err
	}
	e.make(true) // A service that Compose made late.
	return e.does("lifecycle")
}

func (e *engine) LetGo(ctx context.Context, folder string, p devcontainer.Progress) error {
	if err := e.RemoveContainers(ctx, folder, p); err != nil {
		return err
	}
	return e.does("unbind")
}

func (e *engine) Lacks(context.Context, agentprotocol.CredentialsResult) ([]agentprotocol.Error, error) {
	return e.lacks, nil
}

// Run runs menagerie-copy as a process, with the mounts' folders in place of where a container has
// them.
func (e *engine) Run(ctx context.Context, c throwaway.Command) (int, error) {
	path, err := menagerieCopy()
	if err != nil {
		return -1, err
	}
	if err := e.does("copy"); err != nil {
		return -1, err
	}
	args := slices.Clone(c.Argv[1:])
	// A container has the socket at a short path, whatever that of the workspace root is.
	short, err := os.MkdirTemp("/tmp", "mc-")
	if err != nil {
		return -1, err
	}
	defer os.RemoveAll(short)
	for i, m := range c.Mounts {
		from := m.Source
		if m.Target == joint {
			from = filepath.Join(short, strconv.Itoa(i))
			if err := os.Symlink(m.Source, from); err != nil {
				return -1, err
			}
		}
		if m.Type == "volume" {
			from = e.folders[m.Source]
		}
		for i := range args {
			if args[i] == m.Target {
				args[i] = from
			} else if rest, ok := strings.CutPrefix(args[i], m.Target+"/"); ok {
				args[i] = filepath.Join(from, rest)
			}
		}
	}
	if e.during != nil {
		e.during()
	}
	command := exec.CommandContext(ctx, path, args...)
	command.Stdout, command.Stderr = c.Stdout, c.Stderr
	err = command.Run()
	var code *exec.ExitError
	if errors.As(err, &code) {
		return max(code.ExitCode(), 1), nil
	}
	return 0, err
}

func newTwo(t *testing.T) *two {
	t.Helper()
	if _, err := exec.LookPath("rsync"); err != nil && os.Getenv("CI") == "" {
		t.Skip("rsync is not installed")
	}
	tt := &two{T: t, move: moveID, waiting: map[string]agentsession.Stream{}}
	tt.source, tt.destination = tt.host("source"), tt.host("destination")
	tt.source.assign(1, oldID)
	tt.destination.assign(1, "")
	folder := filepath.Join(tt.source.root.Path(), sample)
	for name, text := range map[string]string{".git/HEAD": "ref: refs/heads/sample", "tracked": "one", "ignored/state.db": "rows", "ignored/repository/.git/HEAD": "ref"} {
		path := filepath.Join(folder, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	tt.source.see()
	tt.source.engine.make(true)
	return tt
}

func (t *two) host(name string) *host {
	t.Helper()
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := workspace.NewRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := agentstore.Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	h := &host{t: t, name: name, root: root, data: data}
	h.engine = &engine{h: h, containers: map[string]*devcontainer.Container{}, volumes: map[string]string{}, folders: map[string]string{}, volumeUser: map[string][]devcontainer.Other{}}
	h.Moves = New(Options{
		Root: root, Data: data, Runtime: h.engine, Steps: func(agentprotocol.Assignment) Steps { return h.engine },
		Containers: h.engine, Image: func(context.Context) (string, error) { return "menagerie", nil },
		OpenCopy: t.join, Remotes: t,
	})
	ctx, stop := context.WithCancel(context.Background())
	h.stops = stop
	h.jobs = jobs.NewManager(ctx, jobs.Options{Place: agent.Places(data, root)})
	t.Cleanup(func() { stop(); h.jobs.Wait(); _ = data.Close() })
	return h
}

// cuts closes the streams of a copy once both sides have one, or after a while.
func (t *two) cuts() {
	for range 200 {
		time.Sleep(10 * time.Millisecond)
		t.mu.Lock()
		opened := t.opened
		t.mu.Unlock()
		if len(opened) == 2 {
			for _, s := range opened {
				_ = s.Close()
			}
			return
		}
	}
}

// stuck is a stream that carries nothing until it is closed.
type stuck struct {
	agentsession.Stream
	closed chan struct{}
	once   *sync.Once
}

func (s stuck) Read([]byte) (int, error)    { <-s.closed; return 0, io.EOF }
func (s stuck) Write(p []byte) (int, error) { <-s.closed; return 0, io.ErrClosedPipe }
func (s stuck) Close() error                { s.once.Do(func() { close(s.closed) }); return s.Stream.Close() }

// Remote is the backup repository, in a folder.
func (t *two) Remote(repo agentprotocol.BackupRepository) *backup.Remote {
	return &backup.Remote{URL: repo.URL}
}

// join stands for the controller.
func (t *two) join(ctx context.Context, id string) (agentsession.Stream, error) {
	s, err := t.joined(ctx, id)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.slow && err == nil {
		s = stuck{s, make(chan struct{}), &sync.Once{}}
		t.opened = append(t.opened, s)
	}
	return s, err
}

func (t *two) joined(_ context.Context, id string) (agentsession.Stream, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := t.waiting[id]; s != nil {
		delete(t.waiting, id)
		return s, nil
	}
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	t.waiting[id] = stream{br, bw}
	return stream{ar, aw}, nil
}

type stream struct {
	*io.PipeReader
	*io.PipeWriter
}

func (s stream) CloseWrite() error { return s.PipeWriter.Close() }
func (s stream) Close() error      { return errors.Join(s.PipeReader.Close(), s.PipeWriter.Close()) }

// assign gives a host its assignments: the sample workspace with this ID, "" for none.
func (h *host) assign(revision int64, id string) {
	h.t.Helper()
	var all []agentprotocol.Assignment
	if id != "" {
		all = append(all, assignment(id))
	}
	if _, _, err := h.data.Assign(context.Background(), revision, all, "process"); err != nil {
		h.t.Fatal(err)
	}
}

func assignment(id string) agentprotocol.Assignment {
	return agentprotocol.Assignment{Workspace: sample, WorkspaceID: id, Role: agentprotocol.RoleActive}
}

// sees is the identity of the root.
func (h *host) sees() string {
	h.t.Helper()
	seen, err := h.data.See(context.Background(), h.root)
	if err != nil {
		h.t.Fatal(err)
	}
	return seen.Identity
}

// see has the data know what is in the root.
func (h *host) see() {
	h.t.Helper()
	ctx := context.Background()
	seen, err := h.data.See(ctx, h.root)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, name := range seen.Names {
		if _, err := h.data.Found(ctx, name, seen.Identity); err != nil {
			h.t.Fatal(err)
		}
	}
}

// begin starts a step, which end ends.
func (h *host) begin(operation string, with agentprotocol.Parameters) *jobs.Job {
	h.t.Helper()
	of := assignment(oldID)
	of.BackupRepository = h.t.repository
	runner, err := h.Operations()[operation](context.Background(), agentprotocol.StartJob{
		JobID: agentprotocol.NewID(), MoveID: h.t.move, Operation: operation, Assignment: of, Parameters: with})
	if err != nil {
		h.t.Fatalf("%s: %v", operation, err)
	}
	job, err := h.jobs.Start(sample, operation, runner)
	if err != nil {
		h.t.Fatalf("%s: %v", operation, err)
	}
	return job
}

func end(job *jobs.Job) error {
	<-job.Done()
	if snap := job.Snapshot(); snap.State == jobs.Ended {
		return errors.New("ended: it was cancelled")
	} else if snap.Error != nil {
		return fmt.Errorf("%s: %s", snap.Error.Kind, snap.Error.Message)
	}
	return nil
}

func (h *host) does(operation string) error {
	h.t.Helper()
	return end(h.begin(operation, agentprotocol.MoveParameters{Side: h.name, Volumes: h.t.chosen, Bytes: 1000}))
}

func (h *host) must(operation string) {
	h.t.Helper()
	if err := h.does(operation); err != nil {
		h.t.Fatalf("%s on the %s: %v", operation, h.name, err)
	}
}

// copy copies the folder, or the volume when there is one, and returns how each side ended.
func (t *two) copy(volume *string, checksum bool) (sent, received error) {
	t.Helper()
	with := agentprotocol.MoveCopyParameters{Side: "source", CopyID: agentprotocol.NewID(), Volume: volume, Bytes: 1000, Volumes: []string{"data"}, Checksum: checksum}
	a := t.source.begin(agentprotocol.OperationMoveCopy, with)
	with.Side = "destination"
	b := t.destination.begin(agentprotocol.OperationMoveCopy, with)
	// The controller ends the other side of one that fails.
	for {
		select {
		case <-a.Done():
			if a.Snapshot().State != jobs.Succeeded {
				t.destination.jobs.Stop(sample, agentprotocol.OperationMoveCopy, jobs.Error{Kind: "other-side", Message: "the other side failed"})
			}
			return end(a), end(b)
		case <-b.Done():
			if b.Snapshot().State != jobs.Succeeded {
				t.source.jobs.Stop(sample, agentprotocol.OperationMoveCopy, jobs.Error{Kind: "other-side", Message: "the other side failed"})
			}
			return end(a), end(b)
		}
	}
}

func (t *two) copied(volume *string, checksum bool) {
	t.Helper()
	if sent, received := t.copy(volume, checksum); sent != nil || received != nil {
		t.Fatalf("the copy: %v and %v", sent, received)
	}
}

func (h *host) read(name string) string {
	raw, err := os.ReadFile(filepath.Join(h.root.Path(), sample, name))
	if err != nil {
		return err.Error()
	}
	return string(raw)
}

func (h *host) copyState() string {
	h.t.Helper()
	c, err := h.data.Copy(context.Background(), sample)
	if err != nil {
		h.t.Fatal(err)
	}
	if c == nil {
		return ""
	}
	return c.State
}

func (h *host) moving() bool {
	return errors.Is(h.data.Moving(context.Background(), sample), agentstore.ErrMoving)
}

func TestAWorkspaceMoves(t *testing.T) {
	m := newTwo(t)
	data := "data"
	m.chosen = []string{data}
	m.source.engine.volumes[data], m.source.engine.folders[data] = "", m.TempDir()
	if err := os.WriteFile(filepath.Join(m.source.engine.folders[data], "row"), []byte("in the volume"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.source.must(agentprotocol.OperationMoveStop)
	if m.source.engine.runs() || !m.source.moving() {
		t.Error("the source does not hold the workspace")
	}
	m.source.engine.reboot()
	if m.source.engine.runs() {
		t.Error("Docker started the workspace that the source holds")
	}
	m.copied(nil, false)
	m.copied(&data, false)
	if got := m.destination.read("ignored/repository/.git/HEAD"); got != "ref" {
		t.Errorf("the copy has %q", got)
	}
	if raw, err := os.ReadFile(filepath.Join(m.destination.engine.folders[data], "row")); err != nil || string(raw) != "in the volume" {
		t.Errorf("the copy of the volume has %q, %v", raw, err)
	}
	if m.destination.copyState() != "incomplete" || !m.destination.moving() {
		t.Error("the destination takes the copy for a workspace")
	}
	m.destination.must(agentprotocol.OperationMoveStart)
	m.destination.engine.reboot()
	if m.destination.engine.runs() {
		t.Error("Docker started the workspace on the destination before it was the workspace's host")
	}
	if err := m.destination.does(agentprotocol.OperationMoveRelease); err == nil {
		t.Error("the destination was released without the workspace")
	}
	if err := m.source.does(agentprotocol.OperationMoveRelease); err == nil {
		t.Error("the source let go of a workspace that is still its own")
	}
	// The switch.
	m.destination.assign(2, newID)
	m.source.assign(2, "")
	if m.destination.moving() || m.destination.copyState() != "" {
		t.Error("the destination does not take the copy for the workspace")
	}
	for range 2 { // A step that is sent again finds it done.
		m.destination.must(agentprotocol.OperationMoveRelease)
		m.source.must(agentprotocol.OperationMoveRelease)
	}
	m.destination.engine.reboot()
	if !m.destination.engine.runs() {
		t.Error("the workspace does not start with its new host")
	}
	defer func() {
		// Somebody removes the old copy by hand, and the controller had not heard of the release.
		if err := os.RemoveAll(filepath.Join(m.source.root.Path(), sample)); err != nil {
			t.Fatal(err)
		}
		if _, err := m.source.data.Gone(t.Context(), sample, agentstore.Folder{There: true, ID: oldID}, m.source.sees()); err != nil {
			t.Fatal(err)
		}
		m.source.must(agentprotocol.OperationMoveRelease)
	}()
	if len(m.source.engine.containers) > 0 || m.source.copyState() != "old" || m.source.read("tracked") != "one" {
		t.Error("the source has more or less than an old copy")
	}
	if err := m.destination.does(agentprotocol.OperationMoveUndo); err == nil {
		t.Error("a move was undone after the switch")
	}
}

// TestAMoveBack reads every file, so that one with the same size and time is found.
func TestAMoveBack(t *testing.T) {
	m := newTwo(t)
	m.source.must(agentprotocol.OperationMoveStop)
	m.copied(nil, false)
	m.source.must(agentprotocol.OperationMoveUndo)
	file := filepath.Join(m.source.root.Path(), sample, "tracked")
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(file, []byte("two"), 0o600), os.Chtimes(file, info.ModTime(), info.ModTime()), os.Remove(filepath.Join(m.source.root.Path(), sample, "ignored/state.db"))); err != nil {
		t.Fatal(err)
	}
	m.move = otherM
	m.source.must(agentprotocol.OperationMoveStop)
	m.copied(nil, true)
	if got := m.destination.read("tracked"); got != "two" {
		t.Errorf("the copy has %q", got)
	}
	if got := m.destination.read("ignored/state.db"); !strings.Contains(got, "no such file") {
		t.Errorf("the copy still has what was deleted: %q", got)
	}
}

func TestAnUndoneMoveLeavesTheWorkspaceAsItWas(t *testing.T) {
	m := newTwo(t)
	before, _ := m.source.engine.Containers(t.Context(), "", nil)
	m.source.must(agentprotocol.OperationMoveStop)
	m.copied(nil, false)
	m.destination.engine.fails = func(what string) error {
		if what == "lifecycle" {
			return errors.New("a lifecycle command failed")
		}
		return nil
	}
	if err := m.destination.does(agentprotocol.OperationMoveStart); err == nil {
		t.Fatal("the start succeeded")
	}
	for range 2 {
		m.destination.must(agentprotocol.OperationMoveUndo)
	}
	if len(m.destination.engine.containers) > 0 || m.destination.copyState() != "incomplete" {
		t.Error("the destination has more or less than the copy")
	}
	for range 2 {
		m.source.must(agentprotocol.OperationMoveUndo)
	}
	after, _ := m.source.engine.Containers(t.Context(), "", nil)
	if fmt.Sprint(after) != fmt.Sprint(before) || m.source.moving() {
		t.Errorf("the source has %v, not %v", after, before)
	}
}

// TestTheHoldOutlivesAFailedUndo stops the undo of the source at each of its changes.
func TestTheHoldOutlivesAFailedUndo(t *testing.T) {
	for _, at := range []string{"restart", "start"} {
		t.Run(at, func(t *testing.T) {
			m := newTwo(t)
			m.source.must(agentprotocol.OperationMoveStop)
			m.source.engine.fails = func(what string) error {
				if what == at {
					return errors.New("Docker does not answer")
				}
				return nil
			}
			if err := m.source.does(agentprotocol.OperationMoveUndo); err == nil || !m.source.moving() {
				t.Fatalf("the source let go of the workspace: %v", err)
			}
			m.source.engine.fails = nil
			m.source.must(agentprotocol.OperationMoveUndo)
			if !m.source.engine.runs() || m.source.moving() {
				t.Error("the workspace does not run again")
			}
		})
	}
}

// TestAStopThatFailedIsDoneAgain keeps what the first one recorded: it had changed the policies.
func TestAStopThatFailedIsDoneAgain(t *testing.T) {
	m := newTwo(t)
	m.source.engine.fails = func(what string) error {
		if what == "stop" {
			return errors.New("Docker does not answer")
		}
		return nil
	}
	if err := m.source.does(agentprotocol.OperationMoveStop); err == nil {
		t.Fatal("the stop succeeded")
	}
	m.source.engine.fails = nil
	m.source.must(agentprotocol.OperationMoveStop)
	m.source.must(agentprotocol.OperationMoveUndo)
	for _, c := range m.source.engine.containers {
		if c.Restart.Name != "unless-stopped" || !c.Running {
			t.Errorf("the container is %+v", c)
		}
	}
}

func TestAStoppedWorkspaceIsStoppedAgain(t *testing.T) {
	m := newTwo(t)
	_ = m.source.engine.Stop(t.Context(), "", nil)
	m.source.must(agentprotocol.OperationMoveStop)
	m.copied(nil, false)
	with := agentprotocol.MoveParameters{Side: "destination", Stopped: true}
	if err := end(m.destination.begin(agentprotocol.OperationMoveStart, with)); err != nil {
		t.Fatal(err)
	}
	m.destination.assign(2, newID)
	if err := end(m.destination.begin(agentprotocol.OperationMoveRelease, with)); err != nil {
		t.Fatal(err)
	}
	if m.destination.engine.runs() {
		t.Error("the workspace runs, and it was stopped")
	}
}

// TestAStartIsBegunAnew removes what the one before made.
func TestAStartIsBegunAnew(t *testing.T) {
	m := newTwo(t)
	m.source.must(agentprotocol.OperationMoveStop)
	m.copied(nil, false)
	m.destination.must(agentprotocol.OperationMoveStart)
	m.destination.must(agentprotocol.OperationMoveStart)
	if n := len(m.destination.engine.containers); n != 2 {
		t.Errorf("the destination has %d containers, not those of one start", n)
	}
	for _, c := range m.destination.engine.containers {
		if !c.Restart.IsNone() {
			t.Errorf("container %s starts by itself", c.ID)
		}
	}
}

func TestNothingElseWritesDuringACopy(t *testing.T) {
	writer := []devcontainer.Other{{Name: "writer", Running: true}}
	for name, prepare := range map[string]func(*two){
		"a container mounts the folder before": func(m *two) { m.source.engine.users = writer },
		"one begins during the copy": func(m *two) {
			m.source.engine.during = func() { m.source.engine.mu.Lock(); m.source.engine.users = writer; m.source.engine.mu.Unlock() }
		},
		"the workspace was started by hand": func(m *two) { m.source.engine.make(true) },
	} {
		t.Run(name, func(t *testing.T) {
			m := newTwo(t)
			m.source.must(agentprotocol.OperationMoveStop)
			prepare(m)
			if sent, _ := m.copy(nil, false); sent == nil || !strings.HasPrefix(sent.Error(), KindInUse) {
				t.Errorf("the copy ended with %v", sent)
			}
		})
	}
}

// TestAStepOfAnotherMove is of what a host refuses whatever the controller sends.
func TestAStepThatDoesNotFitIsRefused(t *testing.T) {
	t.Run("a copy of what is not held", func(t *testing.T) {
		m := newTwo(t)
		if sent, _ := m.copy(nil, false); sent == nil {
			t.Error("a workspace that runs was copied")
		}
	})
	t.Run("a start of what is no copy", func(t *testing.T) {
		m := newTwo(t)
		if err := m.source.data.Hold(t.Context(), "x", agentstore.Move{ID: moveID, Side: "source", Containers: json.RawMessage(`[]`)}); err != nil {
			t.Fatal(err)
		}
		if err := end(m.source.begin(agentprotocol.OperationMoveStart, agentprotocol.MoveParameters{Side: "destination"})); err == nil {
			t.Error("a workspace was started as a copy")
		}
	})
	t.Run("a folder that is no copy", func(t *testing.T) {
		m := newTwo(t)
		file := filepath.Join(m.destination.root.Path(), sample, "own")
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, nil, 0o644)); err != nil {
			t.Fatal(err)
		}
		m.source.must(agentprotocol.OperationMoveStop)
		if _, received := m.copy(nil, false); received == nil || m.destination.read("own") != "" {
			t.Errorf("a folder that no move made was replaced: %v", received)
		}
	})
	t.Run("the volume of someone else", func(t *testing.T) {
		m := newTwo(t)
		data := "data"
		m.source.engine.volumes[data], m.source.engine.folders[data] = "", m.TempDir()
		m.destination.engine.volumes[data], m.destination.engine.folders[data] = "", m.TempDir()
		m.source.must(agentprotocol.OperationMoveStop)
		m.copied(nil, false)
		if _, received := m.copy(&data, false); received == nil || !strings.HasPrefix(received.Error(), KindVolumeTaken) {
			t.Errorf("the copy ended with %v", received)
		}
	})
	t.Run("a step of another move", func(t *testing.T) {
		m := newTwo(t)
		if err := m.source.data.Hold(t.Context(), sample, agentstore.Move{ID: otherM, Side: "source", Containers: json.RawMessage(`[]`)}); err != nil {
			t.Fatal(err)
		}
		for _, operation := range []string{agentprotocol.OperationMoveStop, agentprotocol.OperationMoveUndo, agentprotocol.OperationMoveRelease} {
			if err := m.source.does(operation); err == nil {
				t.Errorf("%s of another move was done", operation)
			}
		}
	})
}

// TestAMoveThatEndedStartsNothing sends each step again, late, once a move is undone, and once it has
// gone to the other host.
func TestAMoveThatEndedStartsNothing(t *testing.T) {
	late := func(m *two, h *host, operations ...string) {
		m.Helper()
		before := h.engine.runs()
		for _, operation := range operations {
			_ = h.does(operation)
			m.once()
			if h.engine.runs() != before {
				m.Errorf("a late %s on the %s changed whether the workspace runs there", operation, h.name)
			}
		}
	}
	all := []string{agentprotocol.OperationMoveStop, agentprotocol.OperationMoveStart, agentprotocol.OperationMoveRelease, agentprotocol.OperationMoveUndo}
	t.Run("undone", func(t *testing.T) {
		m := newTwo(t)
		m.source.must(agentprotocol.OperationMoveStop)
		m.copied(nil, false)
		m.destination.must(agentprotocol.OperationMoveUndo) // It had started nothing.
		m.source.must(agentprotocol.OperationMoveUndo)
		_, received := m.copy(nil, false)
		if received == nil {
			t.Error("a late copy was made")
		}
		for _, h := range []*host{m.destination, m.source} {
			for _, operation := range all {
				if operation == agentprotocol.OperationMoveStop && h == m.destination || operation == agentprotocol.OperationMoveStart && h == m.source {
					continue
				}
				late(m, h, operation)
			}
		}
		if m.source.moving() {
			t.Error("the source holds the workspace again")
		}
		for _, h := range []*host{m.source, m.destination} {
			if err := h.does(agentprotocol.OperationMoveRelease); err == nil {
				t.Errorf("the %s says that it was released from a move that was undone", h.name)
			}
			if err := h.does(agentprotocol.OperationMoveBuild); err == nil {
				t.Errorf("the %s builds for a move that was undone", h.name)
			}
		}
	})
	t.Run("gone to the other host", func(t *testing.T) {
		m := newTwo(t)
		m.source.must(agentprotocol.OperationMoveStop)
		m.copied(nil, false)
		m.destination.must(agentprotocol.OperationMoveStart)
		m.destination.assign(2, newID)
		m.source.assign(2, "")
		if err := m.source.does(agentprotocol.OperationMoveUndo); err == nil || m.source.engine.runs() {
			t.Errorf("the source started a workspace that is the other host's: %v", err)
		}
		m.destination.must(agentprotocol.OperationMoveRelease)
		m.source.must(agentprotocol.OperationMoveRelease)
		late(m, m.source, agentprotocol.OperationMoveStop, agentprotocol.OperationMoveUndo)
		late(m, m.destination, agentprotocol.OperationMoveStart, agentprotocol.OperationMoveUndo)
		for _, h := range []*host{m.source, m.destination} {
			if err := h.does(agentprotocol.OperationMoveUndo); err == nil {
				t.Errorf("the %s says that it undid a move that has gone through", h.name)
			}
		}
		if !m.destination.engine.runs() || m.source.copyState() != "old" {
			t.Error("a late step changed what the move came to")
		}
	})
}

// TestOnlyTheHostOfAWorkspaceBacksItUp is of a push that would replace what the new host has backed
// up since.
func TestOnlyTheHostOfAWorkspaceBacksItUp(t *testing.T) {
	m := newTwo(t)
	repository := filepath.Join(t.TempDir(), "backups.git")
	if _, err := git.PlainInit(repository, true); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(m.source.root.Path(), sample)
	if err := errors.Join(os.RemoveAll(filepath.Join(folder, ".git")), os.RemoveAll(filepath.Join(folder, "ignored"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(folder, folder+"-files"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Mkdir(folder, 0o755), backup.Init(folder, sample), os.Rename(folder+"-files/tracked", filepath.Join(folder, "tracked")), os.RemoveAll(folder+"-files"),
		os.WriteFile(filepath.Join(folder, backup.RecordName), []byte("{}\n"), 0o644)); err != nil {
		t.Fatal(err)
	}
	m.source.see()
	if _, err := backup.CommitRoot(folder, sample, backup.Output{Reported: []string{"tracked"}, Record: backup.RecordName}, "Create", io.Discard); err != nil {
		t.Fatal(err)
	}
	m.repository = &agentprotocol.BackupRepository{ID: "sample", Name: "Sample", URL: repository}
	is := func() string {
		t.Helper()
		repo, err := git.PlainOpen(repository)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := repo.Reference("refs/heads/"+sample, false)
		if err != nil {
			t.Fatal(err)
		}
		return ref.Hash().String()
	}
	m.source.must(agentprotocol.OperationMoveBuild)
	first := is()
	m.destination.must(agentprotocol.OperationMoveBuild)
	if !slices.Contains(m.destination.engine.did, "build") {
		t.Error("the destination built nothing")
	}
	m.source.must(agentprotocol.OperationMoveStop)
	if err := m.source.does(agentprotocol.OperationMoveBuild); err == nil {
		t.Error("a workspace that is held was backed up")
	}
	m.copied(nil, false)
	m.destination.must(agentprotocol.OperationMoveStart)
	m.destination.assign(2, newID)
	m.source.assign(2, "")
	m.destination.must(agentprotocol.OperationMoveRelease)
	m.source.must(agentprotocol.OperationMoveRelease)
	// The old copy gets a change, which the branch must never have.
	if err := os.WriteFile(filepath.Join(folder, "tracked"), []byte("of the old copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.source.does(agentprotocol.OperationMoveBuild); err == nil || is() != first {
		t.Errorf("the old copy was backed up over the workspace: %v", err)
	}
}

// TestAnOldCopyHasEveryVolume is of one that was not copied: a move back uses it, and it goes with
// the copy.
func TestAnOldCopyHasEveryVolume(t *testing.T) {
	m := newTwo(t)
	for _, v := range []string{"cache", "shared"} {
		m.source.engine.volumes[v], m.source.engine.folders[v] = "", t.TempDir()
	}
	m.source.engine.needs = devcontainer.Needs{Volumes: []string{"cache", "shared"}}
	m.source.engine.volumeUser["shared"] = []devcontainer.Other{{Name: "of another", Folder: "/root/another"}}
	m.source.must(agentprotocol.OperationMoveStop)
	m.copied(nil, false)
	m.destination.must(agentprotocol.OperationMoveStart)
	m.destination.assign(2, newID)
	m.source.assign(2, "")
	m.source.must(agentprotocol.OperationMoveRelease)
	c, err := m.source.data.Copy(t.Context(), sample)
	if err != nil || c == nil || !slices.Equal(c.Volumes, []string{"cache"}) {
		t.Fatalf("the old copy is %+v, %v", c, err)
	}
	if r, err := m.source.volumeTaken(t.Context(), sample, "", "cache", quiet{}); err != nil || r != nil {
		t.Errorf("a move back does not get the volume: %+v, %v", r, err)
	}
}

// TestAnotherVolumeOfTheNameStays is of a volume that somebody made after an old copy's was removed.
func TestAnotherVolumeOfTheNameStays(t *testing.T) {
	m := newTwo(t)
	data := "data"
	for _, h := range []*host{m.source, m.destination} {
		h.engine.volumes[data], h.engine.folders[data] = "", t.TempDir()
	}
	// The destination has an old copy of the workspace with this volume.
	if err := os.MkdirAll(filepath.Join(m.destination.root.Path(), sample, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.destination.see()
	was, _ := m.destination.engine.Volume(t.Context(), data)
	if err := m.destination.data.Leave(t.Context(), sample, agentstore.Copy{MoveID: otherM, Made: map[string]string{data: was.Made}, Copy: agentprotocol.Copy{State: "old"}}); err != nil {
		t.Fatal(err)
	}
	taken := func() *agentprotocol.Error {
		t.Helper()
		out, err := m.destination.volumeTaken(t.Context(), sample, "", data, quiet{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if r := taken(); r != nil {
		t.Errorf("the old copy's own volume is refused: %+v", r)
	}
	m.destination.engine.folders[data] = t.TempDir()
	kept := filepath.Join(m.destination.engine.folders[data], "kept")
	if err := os.WriteFile(kept, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := taken(); r == nil || r.Kind != KindVolumeTaken {
		t.Errorf("the plan takes another volume of the name for the copy's: %+v", r)
	}
	m.source.must(agentprotocol.OperationMoveStop)
	m.copied(nil, true)
	if _, received := m.copy(&data, true); received == nil {
		t.Error("another volume of the name was replaced")
	}
	if _, err := os.Stat(kept); err != nil {
		t.Error(err)
	}
}

func TestACopyThatIsStoppedGoesOnLater(t *testing.T) {
	m := newTwo(t)
	m.chosen = []string{"data"}
	m.source.must(agentprotocol.OperationMoveStop)
	m.destination.engine.fails = func(what string) error {
		if what == "copy" {
			return errors.New("no container")
		}
		return nil
	}
	if sent, received := m.copy(nil, false); sent == nil || received == nil {
		t.Fatalf("the copy ended with %v and %v", sent, received)
	}
	m.destination.engine.fails = nil
	if err := m.destination.does(agentprotocol.OperationMoveStart); err == nil || m.destination.engine.runs() {
		t.Errorf("a copy that is not whole was started: %v", err)
	}
	m.copied(nil, true)
	if err := m.destination.does(agentprotocol.OperationMoveStart); err == nil {
		t.Error("a workspace was started without the volume that was chosen")
	}
	if err := func() error { m.chosen = nil; return m.destination.does(agentprotocol.OperationMoveStart) }(); err != nil {
		t.Errorf("a copy that is whole was not started: %v", err)
	}
	if got := m.destination.read("ignored/state.db"); got != "rows" {
		t.Errorf("the copy has %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(m.destination.root.Path(), ".menagerie-*")); len(left) > 0 {
		t.Errorf("the copy left %v", left)
	}
}

// TestWhyACopyEnded is what the controller tells a loss from a failure by.
func TestWhyACopyEnded(t *testing.T) {
	for name, c := range map[string]struct {
		during func(m *two)
		want   string
	}{
		"its process stops":  {func(m *two) { m.destination.stops() }, agentprotocol.KindAgentRestarted},
		"the stream is lost": {func(m *two) { go m.cuts() }, agentprotocol.KindCopyEnded},
		"it is cancelled": {func(m *two) {
			job, _ := m.destination.jobs.Active(sample)
			go m.destination.jobs.Cancel(job.ID(), "sample")
		}, "ended"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newTwo(t)
			// Large enough that it does not end by itself before.
			if err := os.WriteFile(filepath.Join(m.source.root.Path(), sample, "large"), make([]byte, 64<<20), 0o644); err != nil {
				t.Fatal(err)
			}
			m.source.must(agentprotocol.OperationMoveStop)
			m.slow = true
			m.destination.engine.during = func() { c.during(m) }
			if _, received := m.copy(nil, false); received == nil || !strings.HasPrefix(received.Error(), c.want+":") {
				t.Errorf("the copy ended with %v, not %s", received, c.want)
			}
		})
	}
}

// TestWhichSideOfACopyEndedFirst ends one while both send all they can, and while neither does.
func TestWhichSideOfACopyEndedFirst(t *testing.T) {
	for name, c := range map[string]struct{ streamEnds, busy bool }{
		"the container, while bytes flow": {false, true}, "the stream, while bytes flow": {true, true},
		"the container, in silence": {false, false}, "the stream, in silence": {true, false},
	} {
		t.Run(name, func(t *testing.T) {
			for range 50 {
				m := &two{waiting: map[string]agentsession.Stream{}}
				folder := t.TempDir()
				socket, err := listen(folder)
				if err != nil {
					t.Fatal(err)
				}
				short, err := os.MkdirTemp("/tmp", "mc-")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(folder, filepath.Join(short, "f")); err != nil {
					t.Fatal(err)
				}
				peer, _ := m.join(t.Context(), "copy")
				cut := make(chan bool, 1)
				go func() {
					is, _ := (&Moves{opts: Options{OpenCopy: m.join}}).join(t.Context(), socket, "copy")
					cut <- is
				}()
				container, err := net.Dial("unix", filepath.Join(short, "f/s"))
				if err != nil {
					t.Fatal(err)
				}
				// Each has heard the other, so both ends are joined.
				go func() { _, _ = container.Write([]byte{1}) }()
				if _, err := io.ReadFull(peer, make([]byte, 1)); err != nil {
					t.Fatal(err)
				}
				// The program ends when it hears no more, as rsync does.
				go func() { _, _ = io.Copy(io.Discard, container); _ = container.Close() }()
				if c.busy {
					for _, end := range []io.ReadWriter{peer, container} {
						go func() {
							for {
								if _, err := end.Write(make([]byte, 64<<10)); err != nil {
									return
								}
							}
						}()
					}
				}
				if c.streamEnds {
					_ = peer.Close()
				} else {
					_ = container.Close()
				}
				if is := <-cut; is != c.streamEnds {
					t.Fatalf("the stream ended first: %t", is)
				}
				_, _, _ = container.Close(), peer.Close(), os.RemoveAll(short)
			}
		})
	}
}

func TestAPlanNamesEveryReason(t *testing.T) {
	kinds := func(r agentprotocol.PlanMoveResult) (out []string) {
		for _, e := range r.Refusals {
			out = append(out, e.Kind)
		}
		return out
	}
	m := newTwo(t)
	m.source.engine.needs = devcontainer.Needs{Volumes: []string{"data", "shared", "never-made"}, ExternalVolumes: []string{"external"}, BindSources: []string{"/srv/missing"}, Networks: []string{"missing"}}
	for _, v := range []string{"data", "shared"} {
		m.source.engine.volumes[v], m.source.engine.folders[v] = "", m.TempDir()
	}
	m.source.engine.volumeUser["shared"] = []devcontainer.Other{{Name: "of another", Folder: "/root/another"}}
	m.source.engine.volumeUser["data"] = []devcontainer.Other{{Name: "stopped"}, {Name: "writer", Running: true}}
	source, err := m.source.Plan(t.Context(), agentprotocol.PlanMove{MoveID: moveID, Side: "source", Assignment: assignment(oldID)})
	if err != nil || source.Needs == nil {
		t.Fatalf("%+v, %v", source, err)
	}
	n := source.Needs
	if !n.Running || n.Files < 8 || n.Bytes == 0 || len(n.Volumes) != 1 || n.Volumes[0].Name != "data" || !slices.Equal(n.Volumes[0].UsedBy, []string{"writer"}) || len(source.Refusals) > 0 || !slices.Equal(n.ExternalVolumes, []string{"external", "shared"}) {
		t.Errorf("the workspace needs %+v", n)
	}
	n.ContainerNames, n.Bytes = []string{"taken"}, 1<<60
	m.destination.engine.volumes["data"] = ""
	m.destination.engine.lacks = []agentprotocol.Error{{Kind: "policy-outside-grant", Message: "sample"}}
	if err := os.MkdirAll(filepath.Join(m.destination.root.Path(), sample, "own"), 0o755); err != nil {
		t.Fatal(err)
	}
	destination, err := m.destination.Plan(t.Context(), agentprotocol.PlanMove{MoveID: moveID, Side: "destination", Assignment: assignment(oldID), Needs: n, Copies: []string{"data"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{KindFolderThere, KindNoSpace, KindSourceMissing, KindNoNetwork, KindNameTaken, KindVolumeTaken, "policy-outside-grant"}
	if got := kinds(destination); !slices.Equal(got, want) {
		t.Errorf("the destination refuses for %v, not %v", got, want)
	}
	m.source.engine.users = []devcontainer.Other{{Name: "writer", Running: true}}
	m.source.engine.needs.Refused = []string{"/srv:/srv:z"}
	if source, err = m.source.Plan(t.Context(), agentprotocol.PlanMove{MoveID: moveID, Side: "source", Assignment: assignment(oldID)}); err != nil {
		t.Fatal(err)
	}
	if got, want := kinds(source), []string{KindInUse, KindMountRefused}; !slices.Contains(got, want[0]) || !slices.Contains(got, want[1]) {
		t.Errorf("the source refuses for %v, not %v", got, want)
	}
}

func TestProgress(t *testing.T) {
	for line, want := range map[string]agentprotocol.Progress{
		"  1,048,576  50%  10.00MB/s    0:00:01 (xfr#1, to-chk=7/9)":     {Bytes: 1048576, Percent: 50},
		"  1,048,576 100%  10.00MB/s    0:00:01 (xfr#9, to-chk=0/9)":     {Bytes: 1048576, Percent: 99},
		"  1,048,576  99%  10.00MB/s    0:00:01 (xfr#1, ir-chk=1000/99)": {Bytes: 1048576, Percent: 10},
		"  1,048,576  99%  10.00MB/s    0:00:01":                         {Bytes: 1048576, Percent: 10},
	} {
		if got, ok := progress(line, 10485760); !ok || got != want {
			t.Errorf("%q: %+v, %t", line, got, ok)
		}
	}
	if _, ok := progress("sending incremental file list", 1); ok {
		t.Error("a line of another kind is progress")
	}
}
