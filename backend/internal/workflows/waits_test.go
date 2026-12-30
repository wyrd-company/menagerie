package workflows

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/wyrd-company/wyrwood/operator"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/commits"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
	"github.com/wyrd-company/menagerie/backend/internal/wyrwood"
	"github.com/wyrd-company/menagerie/backend/internal/xolotl"
)

// These tests have the workspace root go away while a job waits: for a person, for Docker, for
// the template service, for Git, for Wyrwood or for Xolotl. Each of those is a double that does
// at the path of the workspace what the real one does, whatever is at that path by then, and
// that says when it begins and when it is done. The jobs are composed as the service composes
// them.

func TestMain(m *testing.M) {
	agentstore.WatchEvery = time.Millisecond
	os.Exit(m.Run())
}

// waits are the waits of the jobs, in their order.
type waits struct {
	mu    sync.Mutex
	names []string
	// at is called at each, nil for none.
	at func(i int, name string)
}

func (w *waits) pass(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.names = append(w.names, name)
	if w.at != nil {
		w.at(len(w.names)-1, name)
	}
}

// watch forgets the waits so far, and has at called at each from here on.
func (w *waits) watch(at func(i int, name string)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.names, w.at = nil, at
}

func (w *waits) all() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.names)
}

// waiting is a host whose jobs wait where a test can see it.
type waiting struct {
	*world
	*waits
	t *testing.T
	// declares says that the template's definition declares a name and a key.
	declares bool
	docker   *sampleDocker
	// place is that of the last job.
	place jobs.Place
	// asked are the jobs that were asked for with ask.
	asked map[string]bool
}

// block is the declaration of a workspace that has one.
const block = `{"wyrwood":{"accessGroup":1000}}`

func newWaiting(t *testing.T, declares bool) *waiting {
	t.Helper()
	w := &waiting{waits: &waits{}, t: t, declares: declares, asked: map[string]bool{}}
	w.docker = &sampleDocker{waits: w.waits, containers: map[string]*sampleContainer{}}
	w.world = newComposed(t, jobs.Options{}, func(on *world, root *workspace.Root, opts *jobs.Options, flows *Options) agent.Operations {
		places := opts.Place
		opts.Place = func(ctx context.Context, name, operation string) (jobs.Place, error) {
			w.pass("its turn")
			place, err := places(ctx, name, operation)
			if err == nil {
				w.waits.mu.Lock()
				defer w.waits.mu.Unlock()
				w.place = place
			}
			return place, err
		}
		wyrwood := &sampleWyrwood{waits: w.waits, docker: w.docker, bound: map[string]operator.Binding{}}
		steps := provisioning.New(provisioning.Options{
			Clients: provisioning.Clients{Bindings: wyrwood, Agent: "sample-host", Keys: sampleXolotl{w.waits}, KeyPolicy: "host-sample", Wait: 5 * time.Second},
			Runtime: w.docker, Data: on.own, Poll: time.Millisecond,
		})
		on.backups.Auth = func(context.Context, string) (transport.AuthMethod, func(), error) {
			w.pass(repository)
			return nil, func() {}, nil
		}
		flows.Runtime = func(a agentprotocol.Assignment) Runtime { return steps.For(a) }
		flows.Templates = waitingTemplates{on.tmpl, w.waits}
		record := flows.Record
		flows.Record = func(ctx context.Context, job string, of agentprotocol.Assignment, to agentprotocol.BackupRepository) error {
			w.pass("the controller's record")
			return record(ctx, job, of, to)
		}
		operations := agent.ContainerOperations(root, func(a agentprotocol.Assignment) agent.ContainerRuntime { return steps.For(a) })
		operations[agentprotocol.OperationApplyPolicies] = func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
			folder, err := agent.ExistingFolder(root, command.Assignment.Workspace)
			if err != nil {
				return nil, err
			}
			return func(ctx context.Context, run *jobs.Run) error {
				return steps.For(command.Assignment).ApplyPolicies(ctx, folder, run)
			}, nil
		}
		operations[agentprotocol.OperationCommit] = commitsOf(on, root).Operation()
		return operations
	})
	w.tmpl.generate = func(s templates.Selector) (*templates.Applied, error) {
		if err := ready(s.Target); err != nil {
			return nil, err
		}
		w.defines(s.Target, "1")
		writeFile(t, s.Target, ".toha.json", appliedRecord(s))
		return appliedReply(templates.Written, []templates.File{{Path: definitionFile, Action: "create"}}, nil), nil
	}
	w.tmpl.applyUpgrade = func(s templates.Selector) (*templates.Applied, error) {
		if err := ready(s.Target); err != nil {
			return nil, err
		}
		w.defines(s.Target, "2")
		writeFile(t, s.Target, ".toha.json", appliedRecord(s))
		return appliedReply(templates.Written, []templates.File{{Path: definitionFile, Action: "update"}}, nil), nil
	}
	return w
}

// commits are those of the host, which it also starts itself.
func commitsOf(w *world, root *workspace.Root) *commits.Commits {
	return commits.New(commits.Options{Root: root, Assigned: w.own.BackedUp, Jobs: w.manager,
		Remote: func(agentprotocol.Assignment) commits.Remote { return w.backups }})
}

// definitionFile is what the double of Docker reads instead of a devcontainer definition.
const definitionFile = ".devcontainer/definition.json"

type sampleDefinition struct {
	Version string          `json:"version"`
	Name    string          `json:"name,omitempty"`
	Block   json.RawMessage `json:"block,omitempty"`
}

func (w *waiting) defines(folder, version string) {
	d := sampleDefinition{Version: version}
	if w.declares {
		d.Name, d.Block = "container-"+filepath.Base(folder), json.RawMessage(block)
	}
	raw, _ := json.Marshal(d)
	writeFile(w.t, folder, definitionFile, string(raw)+"\n")
}

// ready is the template service's refusal of a target that is no repository.
func ready(target string) error {
	if _, err := os.Stat(filepath.Join(target, ".git", "HEAD")); err != nil {
		return &templates.Error{Status: 409, Kind: "target-not-new", Message: "workspace folder " + target + " is not ready"}
	}
	return nil
}

// waitingTemplates is the template service of a world with its waits.
type waitingTemplates struct {
	*fakeTemplates
	waits *waits
}

func (f waitingTemplates) CheckSince(ctx context.Context, address, ref, since string, credential *templates.Credential) (*templates.Checked, error) {
	f.waits.pass("the template service compares versions")
	return f.fakeTemplates.CheckSince(ctx, address, ref, since, credential)
}
func (f waitingTemplates) StartInterview(ctx context.Context, s templates.Selector) (*templates.Reply, error) {
	f.waits.pass("the template service begins the interview")
	return f.fakeTemplates.StartInterview(ctx, s)
}
func (f waitingTemplates) AnswerInterview(ctx context.Context, s templates.Selector, session, submission json.RawMessage) (*templates.Reply, error) {
	f.waits.pass("the template service takes the answer")
	return f.fakeTemplates.AnswerInterview(ctx, s, session, submission)
}
func (f waitingTemplates) StartUpgrade(ctx context.Context, s templates.Selector, reanswer bool) (*templates.Reply, error) {
	f.waits.pass("the template service begins the interview")
	return f.fakeTemplates.StartUpgrade(ctx, s, reanswer)
}
func (f waitingTemplates) AnswerUpgrade(ctx context.Context, s templates.Selector, session, submission json.RawMessage) (*templates.Reply, error) {
	f.waits.pass("the template service takes the answer")
	return f.fakeTemplates.AnswerUpgrade(ctx, s, session, submission)
}
func (f waitingTemplates) Generate(ctx context.Context, s templates.Selector, session json.RawMessage, token string) (*templates.Applied, error) {
	f.waits.pass("the template service begins to write")
	defer f.waits.pass("the template service has written")
	return f.fakeTemplates.Generate(ctx, s, session, token)
}
func (f waitingTemplates) ApplyUpgrade(ctx context.Context, s templates.Selector, session json.RawMessage, token string) (*templates.Applied, error) {
	f.waits.pass("the template service begins to write")
	defer f.waits.pass("the template service has written")
	return f.fakeTemplates.ApplyUpgrade(ctx, s, session, token)
}

// sampleContainer is a workspace's container.
type sampleContainer struct {
	id, name, state string
	// folder is what Docker mounted.
	folder fs.FileInfo
}

// sampleDocker is the runtime of devcontainers. It works in the workspace folder by its path,
// as Docker and what runs in containers do, and asks about the place where the real runtime
// does.
type sampleDocker struct {
	waits *waits
	mu    sync.Mutex
	made  int
	// containers are the workspaces' by the path of their folder.
	containers map[string]*sampleContainer
}

func (d *sampleDocker) container(folder string) *sampleContainer {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.containers[folder]
}

func (d *sampleDocker) Status(_ context.Context, folder string) (devcontainer.Status, error) {
	d.waits.pass("Docker shows the container")
	if c := d.container(folder); c != nil {
		return devcontainer.Status{State: c.state, ContainerID: c.id}, nil
	}
	return devcontainer.Status{State: devcontainer.StateNoContainer}, nil
}
func (d *sampleDocker) Mounting(context.Context, string) ([]string, error) {
	d.waits.pass("Docker lists the containers")
	return nil, nil
}
func (d *sampleDocker) ContainerHolder(_ context.Context, name string) (string, bool, error) {
	d.waits.pass("Docker shows the container")
	d.mu.Lock()
	defer d.mu.Unlock()
	for folder, c := range d.containers {
		if c.name == name {
			return folder, true, nil
		}
	}
	return "", false, nil
}
func (d *sampleDocker) Definition(folder string) (out devcontainer.Definition, err error) {
	raw, err := os.ReadFile(filepath.Join(folder, definitionFile))
	if err != nil {
		return out, err
	}
	var is sampleDefinition
	err = json.Unmarshal(raw, &is)
	return devcontainer.Definition{Block: is.Block, ContainerName: is.Name}, err
}
func (d *sampleDocker) CheckHostPrerequisites(_ context.Context, _ string, p devcontainer.Progress) error {
	if err := p.Phase("host-prerequisites"); err != nil {
		return err
	}
	d.waits.pass("Docker checks the host")
	return nil
}

func (d *sampleDocker) begin(folder string, p devcontainer.Progress, rebuild bool) (*sampleBringUp, error) {
	if err := p.Phase("read-definition"); err != nil {
		return nil, err
	}
	def, err := d.Definition(folder)
	if err != nil {
		return nil, err
	}
	return &sampleBringUp{d: d, folder: folder, name: def.ContainerName, p: p, rebuild: rebuild}, p.Here()
}
func (d *sampleDocker) BeginStart(folder string, p devcontainer.Progress) (provisioning.BringUp, error) {
	return d.begin(folder, p, false)
}
func (d *sampleDocker) BeginRebuild(folder string, p devcontainer.Progress) (provisioning.BringUp, error) {
	return d.begin(folder, p, true)
}
func (d *sampleDocker) bringUp(ctx context.Context, folder string, p devcontainer.Progress, rebuild bool) error {
	b, err := d.begin(folder, p, rebuild)
	if err != nil {
		return err
	}
	if err := b.Build(ctx); err != nil {
		return err
	}
	return b.Up(ctx)
}
func (d *sampleDocker) Start(ctx context.Context, folder string, p devcontainer.Progress) error {
	return d.bringUp(ctx, folder, p, false)
}
func (d *sampleDocker) Rebuild(ctx context.Context, folder string, p devcontainer.Progress) error {
	return d.bringUp(ctx, folder, p, true)
}
func (d *sampleDocker) Stop(_ context.Context, folder string, p devcontainer.Progress) error {
	if err := p.Phase("stop"); err != nil {
		return err
	}
	d.waits.pass("Docker stops the container")
	d.mu.Lock()
	defer d.mu.Unlock()
	if c := d.containers[folder]; c != nil {
		c.state = devcontainer.StateStopped
	}
	return nil
}
func (d *sampleDocker) NamedVolumes(context.Context, string, devcontainer.Progress) ([]string, error) {
	d.waits.pass("Docker lists the containers")
	return []string{"sample-data"}, nil
}
func (d *sampleDocker) RemoveContainers(_ context.Context, folder string, p devcontainer.Progress) error {
	if err := p.Phase("remove-container"); err != nil {
		return err
	}
	d.waits.pass("Docker removes the container")
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.containers, folder)
	return nil
}

// RemoveFolder empties the folder in a container, for which Docker mounts it strictly.
func (d *sampleDocker) RemoveFolder(_ context.Context, folder string, p devcontainer.Progress, emptied func() error) error {
	if err := p.Phase("remove-folder"); err != nil {
		return err
	}
	if _, err := os.Lstat(folder); errors.Is(err, fs.ErrNotExist) {
		return emptied()
	}
	d.waits.pass("a container begins to empty the folder")
	entries, err := os.ReadDir(folder)
	if err != nil {
		return errors.New("the throwaway container could not be created")
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(folder, e.Name())); err != nil {
			return err
		}
	}
	d.waits.pass("a container has emptied the folder")
	if err := p.Here(); err != nil {
		return err
	}
	if err := emptied(); err != nil {
		return err
	}
	if err := p.Here(); err != nil {
		return err
	}
	return os.Remove(folder)
}

type sampleBringUp struct {
	d            *sampleDocker
	folder, name string
	p            devcontainer.Progress
	rebuild      bool
}

// Build runs a command of the definition in a container, for which Docker mounts the folder
// strictly.
func (b *sampleBringUp) Build(context.Context) error {
	if err := b.p.Here(); err != nil {
		return err
	}
	if err := b.p.Phase("build"); err != nil {
		return err
	}
	b.d.waits.pass("Docker begins to build")
	if _, err := os.Lstat(b.folder); err != nil {
		return errors.New("the throwaway container could not be created")
	}
	if err := os.WriteFile(filepath.Join(b.folder, ".initialized"), nil, 0o644); err != nil {
		return err
	}
	b.d.waits.pass("Docker has built")
	return b.p.Here()
}

// Create mounts the folder strictly.
func (b *sampleBringUp) Create(context.Context) (string, error) {
	if err := b.p.Here(); err != nil {
		return "", err
	}
	if err := b.p.Phase("create-container"); err != nil {
		return "", err
	}
	b.d.waits.pass("Docker creates the container")
	folder, err := os.Lstat(b.folder)
	if err != nil {
		return "", errors.New("bind source path does not exist")
	}
	b.d.mu.Lock()
	defer b.d.mu.Unlock()
	c := b.d.containers[b.folder]
	if c == nil || b.rebuild {
		b.d.made++
		c = &sampleContainer{id: fmt.Sprintf("container-%d", b.d.made), name: b.name, state: devcontainer.StateStopped, folder: folder}
		b.d.containers[b.folder], b.rebuild = c, false
	}
	return c.id, b.p.Here()
}

// Up makes a container that does not exist as Compose has Docker do it, which makes the source
// of a mount that is missing.
func (b *sampleBringUp) Up(context.Context) error {
	if err := b.p.Here(); err != nil {
		return err
	}
	if err := b.p.Phase("up"); err != nil {
		return err
	}
	b.d.waits.pass("Docker begins to start the container")
	if err := os.MkdirAll(b.folder, 0o755); err != nil {
		return err
	}
	folder, err := os.Lstat(b.folder)
	if err != nil {
		return err
	}
	b.d.mu.Lock()
	c := b.d.containers[b.folder]
	if c == nil || b.rebuild {
		b.d.made++
		c = &sampleContainer{id: fmt.Sprintf("container-%d", b.d.made), name: b.name}
		b.d.containers[b.folder] = c
	}
	c.state, c.folder = devcontainer.StateRunning, folder
	b.d.mu.Unlock()
	if err := os.WriteFile(filepath.Join(b.folder, ".started"), nil, 0o644); err != nil {
		return err
	}
	b.d.waits.pass("Docker has started the container")
	if err := b.p.Here(); err != nil {
		b.d.mu.Lock()
		defer b.d.mu.Unlock()
		c.state = devcontainer.StateStopped
		return fmt.Errorf("%w; the container was stopped again", err)
	}
	return nil
}

// sampleWyrwood has the bindings of the sample host.
type sampleWyrwood struct {
	waits  *waits
	docker *sampleDocker
	mu     sync.Mutex
	bound  map[string]operator.Binding
}

func (s *sampleWyrwood) Policies(context.Context) (operator.Grant, []operator.Policy, error) {
	s.waits.pass("Wyrwood shows its policies")
	return operator.Grant{}, []operator.Policy{{Name: "workspace"}}, nil
}
func (s *sampleWyrwood) Read(_ context.Context, name string) (operator.Binding, bool, error) {
	s.waits.pass("Wyrwood shows the binding")
	s.mu.Lock()
	defer s.mu.Unlock()
	b, found := s.bound[name]
	if !found {
		return b, false, nil
	}
	s.docker.mu.Lock()
	defer s.docker.mu.Unlock()
	group := uint32(1000)
	b.Status = operator.BindingStatus{AgentConnected: true, Readiness: operator.ReadinessReady,
		Consumers: []operator.ConsumerStatus{{Directory: "/run/wyrwood/containers/" + name, AccessGroup: &group, Sockets: []string{"vault.sock", "ssh-agent.sock"}}}}
	for _, c := range s.docker.containers {
		if c.name == name {
			state := "created"
			if c.state == devcontainer.StateRunning {
				state = "running"
			}
			b.Status.Containers = []operator.BindingContainer{{ID: c.id, Name: name, State: state}}
			b.Status.Consumers[0].ContainerID = c.id
		}
	}
	return b, true, nil
}
func (s *sampleWyrwood) Get(ctx context.Context, id string) (operator.Binding, error) {
	b, found, err := s.Read(ctx, id)
	if err == nil && !found {
		err = operator.ErrNotFound
	}
	return b, err
}
func (s *sampleWyrwood) Bind(ctx context.Context, name string, selection wyrwood.Selection) (operator.Binding, error) {
	return s.Change(ctx, operator.Binding{ID: name, Agent: "sample-host", Key: operator.Key{Kind: operator.KeyName, Value: name}}, selection)
}
func (s *sampleWyrwood) Change(_ context.Context, b operator.Binding, selection wyrwood.Selection) (operator.Binding, error) {
	s.waits.pass("Wyrwood binds the name")
	s.mu.Lock()
	defer s.mu.Unlock()
	b.Applied, b.Policies, b.Settings = true, selection.Policies, operator.Settings{AccessGroup: selection.AccessGroup, Values: selection.Values}
	b.Revision++
	s.bound[b.Key.Value] = b
	return b, nil
}
func (s *sampleWyrwood) Unbind(_ context.Context, _, name string) (operator.UnbindResult, error) {
	s.waits.pass("Wyrwood removes the binding")
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.bound, name)
	return operator.UnbindResult{Removed: true}, nil
}

type sampleXolotl struct{ waits *waits }

func (x sampleXolotl) Issue(context.Context, string, string) (xolotl.Issued, error) {
	x.waits.pass("Xolotl issues the key")
	return xolotl.Issued{Created: true}, nil
}
func (x sampleXolotl) Revoke(context.Context, string, string) (xolotl.Revocation, error) {
	x.waits.pass("Xolotl revokes the key")
	return xolotl.Revoked, nil
}

// away is the path of the workspace root while another folder is in its place.
func (w *waiting) away() string { return w.root + ".away" }

// goes puts another folder in the place of the workspace root, as a mount that is missing
// leaves it once Docker has made the source of a bind mount there, and comes brings the root
// back. What was in the other folder is at other then.
func (w *waiting) goes() {
	w.t.Helper()
	if err := errors.Join(os.Rename(w.root, w.away()), os.MkdirAll(filepath.Join(w.root, "beta"), 0o755)); err != nil {
		w.t.Error(err)
	}
}
func (w *waiting) comes() {
	w.t.Helper()
	// The path is looked at meanwhile, which can take longer on a busy machine than a test has.
	if w.place != nil {
		_ = w.place.Here()
	}
	if err := errors.Join(os.Rename(w.root, w.other()), os.Rename(w.away(), w.root)); err != nil {
		w.t.Error(err)
	}
}
func (w *waiting) other() string { return w.root + ".other" }

// entries are what is in the other folder and below, but for what Docker made there before.
func entries(t *testing.T, folder string) (names []string) {
	t.Helper()
	if err := filepath.WalkDir(folder, func(path string, _ fs.DirEntry, err error) error {
		if rel, _ := filepath.Rel(folder, path); rel != "." && rel != "beta" {
			names = append(names, rel)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return names
}

// openBelow are the files and folders in a workspace root, wherever that is by now, that this
// process keeps open. What a look opens for a moment is not among them.
func openBelow(t *testing.T, root string) (paths map[string]string) {
	t.Helper()
	for i := range 200 {
		descriptors, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		now := map[string]string{}
		for _, d := range descriptors {
			path, err := os.Readlink(filepath.Join("/proc/self/fd", d.Name()))
			if err == nil && strings.HasPrefix(path, root) && (i == 0 || paths[d.Name()] != "") {
				now[d.Name()] = path
			}
		}
		if paths = now; len(paths) == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	return paths
}

// everything is what the data of both sides have of a workspace that a job must not lose.
func (w *waiting) everything(name string) string {
	w.t.Helper()
	ctx := w.t.Context()
	var out []any
	if err := w.data.Update(ctx, func(tx *store.Tx) error {
		out = nil
		id, err := tx.WorkspaceID(name)
		if err != nil || id == "" {
			return err
		}
		repository, _, repositoryErr := tx.WorkspaceBackupRepository(name)
		selection, selectionErr := tx.Selection(name)
		template, templateErr := tx.WorkspaceTemplate(name)
		out = []any{id, repository.ID, template, selection.Policies, selection.Imported, selection.Key, selection.Values}
		return errors.Join(repositoryErr, selectionErr, templateErr)
	}); err != nil {
		w.t.Fatal(err)
	}
	holding, err := w.own.Holding(ctx, name)
	if err != nil {
		w.t.Fatal(err)
	}
	out = append(out, holding.Folder, holding.Ended, holding.Held.Names, holding.Held.Keys)
	raw, _ := json.Marshal(out)
	return string(raw)
}

// ask is a request that starts a job.
func (w *waiting) ask(request string) *controller.Job {
	w.t.Helper()
	status, body := w.do(w.t, http.MethodPost, "/api/jobs", request)
	if status != http.StatusAccepted {
		w.t.Fatalf("%s: %d %s", request, status, body)
	}
	var snap jobs.Snapshot
	_ = json.Unmarshal([]byte(body), &snap)
	job, ok := w.hosts.Get(snap.JobID)
	if !ok {
		w.t.Fatalf("job %s not found", snap.JobID)
	}
	w.asked[snap.JobID] = true
	return job
}

// unasked are the jobs with this operation that nobody asked for with ask.
func (w *waiting) unasked(operation string) (out []*controller.Job) {
	for _, snap := range w.hosts.List() {
		if job, ok := w.hosts.Get(snap.JobID); ok && snap.Operation == operation && !w.asked[snap.JobID] {
			out = append(out, job)
		}
	}
	return out
}

// applied waits for the job with which the controller applies the policies by itself once the root
// is back, as the job that was asked for failed because it went. It has the workspace until it
// ends, so the same request is busy meanwhile.
func (w *waiting) applied() {
	w.t.Helper()
	for deadline := time.Now().Add(time.Minute); len(w.unasked("apply-policies")) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			w.t.Fatal("the policies are not applied once the root is back")
		}
	}
	job := w.unasked("apply-policies")[0]
	if s := waitEnded(w.t, job); s.State != jobs.Succeeded {
		w.t.Errorf("applying the policies once the root is back comes to %+v\n%s", s.Error, logText(job))
	}
}

// interviewed is ask for a job whose interview a person answers after a while.
func (w *waiting) interviewed(request string) *controller.Job {
	w.t.Helper()
	job := w.ask(request)
	for !job.Snapshot().State.Terminal() && job.Snapshot().State != jobs.WaitingForAnswers {
		time.Sleep(time.Millisecond)
	}
	if job.Snapshot().State.Terminal() {
		return job
	}
	w.pass("a person answers")
	w.answer(w.t, job, sessionAsking)
	return job
}

// waitingJobs are the operations, each with what has to be there before and how it is asked
// for. repeats asks again once the root is back, and is nil for the same request. It gives none when
// nothing is left to do.
var waitingJobs = map[string]struct {
	plain bool
	// removes says that the operation ends names and keys of the workspace.
	removes bool
	before  func(w *waiting)
	run     func(w *waiting) *controller.Job
	repeats func(w *waiting) *controller.Job
}{
	"create": {
		run: func(w *waiting) *controller.Job {
			return w.interviewed(`{"operation":"create","workspace":"alpha","templateId":"sample"}`)
		},
		// A create that made its folder is finished by a start, or left to a person when its
		// template was not written.
		repeats: func(w *waiting) *controller.Job {
			w.look(w.t)
			if _, err := os.Lstat(filepath.Join(w.root, "alpha", ".toha.json")); err == nil {
				return w.ask(`{"operation":"start","workspace":"alpha"}`)
			}
			if err := os.RemoveAll(filepath.Join(w.root, "alpha")); err != nil {
				w.t.Fatal(err)
			}
			w.look(w.t)
			if held, err := w.own.Held(w.t.Context(), "alpha"); err != nil || !held.Empty() {
				w.t.Fatalf("the host holds %+v, %v", held, err)
			}
			return w.interviewed(`{"operation":"create","workspace":"alpha","templateId":"sample"}`)
		},
	},
	"start":          {before: (*waiting).stopped, run: asks("start")},
	"start, anew":    {before: func(w *waiting) { w.docker.containers = map[string]*sampleContainer{} }, run: asks("start")},
	"start, plain":   {plain: true, before: func(w *waiting) { w.docker.containers = map[string]*sampleContainer{} }, run: asks("start")},
	"stop":           {run: asks("stop")},
	"rebuild":        {run: asks("rebuild")},
	"rebuild, plain": {plain: true, run: asks("rebuild")},
	"apply-policies": {before: (*waiting).selects, run: asks("apply-policies"), repeats: func(w *waiting) *controller.Job {
		w.applied()
		job := w.ask(`{"operation":"apply-policies","workspace":"alpha"}`)
		waitEnded(w.t, job)
		if n := len(w.unasked("apply-policies")); n != 1 {
			w.t.Errorf("the controller applied them %d times by itself", n)
		}
		return job
	}},
	"commit": {before: (*waiting).changes, run: asks("commit")},
	"commit, by the host": {before: (*waiting).changes, run: func(w *waiting) *controller.Job {
		root, err := workspace.NewRoot(w.root)
		if err != nil {
			w.t.Fatal(err)
		}
		started, _, err := commitsOf(w.world, root).Start("alpha", commits.AutomaticMessage)
		if err != nil {
			w.t.Fatal(err)
		}
		for {
			if job, ok := w.hosts.Get(started.ID()); ok {
				return job
			}
			time.Sleep(time.Millisecond)
		}
	}},
	"delete": {removes: true, before: (*waiting).changes, run: asks("delete")},
	"delete, of a folder that is gone": {removes: true, before: func(w *waiting) {
		if err := os.RemoveAll(filepath.Join(w.root, "alpha")); err != nil {
			w.t.Fatal(err)
		}
	}, run: asks("delete"), repeats: func(w *waiting) *controller.Job {
		if held, err := w.own.Held(w.t.Context(), "alpha"); err != nil || held.Empty() {
			return nil // It was the last thing to do.
		}
		return w.ask(`{"operation":"delete","workspace":"alpha"}`)
	}},
	"start, no longer declared": {removes: true, before: func(w *waiting) {
		w.declares = false
		w.defines(filepath.Join(w.root, "alpha"), "1")
	}, run: asks("start")},
	"start, of an unfinished create": {before: func(w *waiting) {
		if err := backup.MarkCreate(filepath.Join(w.root, "alpha")); err != nil {
			w.t.Fatal(err)
		}
	}, run: asks("start")},
	"upgrade": {
		before: func(w *waiting) { w.changes(); w.newVersion(w.t) },
		run: func(w *waiting) *controller.Job {
			return w.interviewed(`{"operation":"upgrade","workspace":"alpha"}`)
		},
		// An upgrade that was written has only its container left to do.
		repeats: func(w *waiting) *controller.Job {
			var is store.AppliedVersion
			if err := w.data.Update(w.t.Context(), func(tx *store.Tx) (err error) { is, err = tx.AppliedVersion("alpha"); return err }); err != nil {
				w.t.Fatal(err)
			}
			if is.Version == "2.0.0" {
				return w.ask(`{"operation":"rebuild","workspace":"alpha"}`)
			}
			return w.interviewed(`{"operation":"upgrade","workspace":"alpha"}`)
		},
	},
	"upgrade, of an unknown version": {
		before: func(w *waiting) {
			w.newVersion(w.t)
			w.outdates("v2.0.0", "2000000000000000000000000000000000000002")
		},
		run: func(w *waiting) *controller.Job {
			return w.interviewed(`{"operation":"upgrade","workspace":"alpha"}`)
		},
		// An upgrade that was written has only its container left to do.
		repeats: func(w *waiting) *controller.Job {
			var is store.AppliedVersion
			if err := w.data.Update(w.t.Context(), func(tx *store.Tx) (err error) { is, err = tx.AppliedVersion("alpha"); return err }); err != nil {
				w.t.Fatal(err)
			}
			if is.Version == "2.0.0" {
				return w.ask(`{"operation":"rebuild","workspace":"alpha"}`)
			}
			return w.interviewed(`{"operation":"upgrade","workspace":"alpha"}`)
		},
	},
	"apply-branch": {before: (*waiting).branches, run: func(w *waiting) *controller.Job {
		return w.ask(`{"operation":"apply-branch","workspace":"alpha","branch":"review"}`)
	}},
	"apply-branch, of an unknown version": {before: func(w *waiting) {
		w.outdates("1.1.0", laterCommit)
		w.contributeRecord(w.t, "alpha", "review", toha(sampleTemplate.Source, "1.1.0", laterCommit))
	}, run: func(w *waiting) *controller.Job {
		return w.ask(`{"operation":"apply-branch","workspace":"alpha","branch":"review"}`)
	}},
	"remove-copy": {removes: true, before: func(w *waiting) {
		// Another host has a workspace of the name.
		if err := errors.Join(w.data.AddHost(w.t.Context(), "host-b"), w.data.Update(w.t.Context(), func(tx *store.Tx) error {
			return errors.Join(tx.RemoveWorkspace("alpha"), tx.AddWorkspace("alpha", "host-b"))
		})); err != nil {
			w.t.Fatal(err)
		}
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
			_, err := w.own.Assignment(w.t.Context(), "alpha")
			if errors.Is(err, agentstore.ErrNotAssigned) {
				break
			}
			if err != nil {
				w.t.Fatal(err)
			}
			if time.Now().After(deadline) {
				w.t.Fatal("the agent still has the assignment of alpha")
			}
		}
	}, run: func(w *waiting) *controller.Job {
		return w.ask(`{"operation":"remove-copy","workspace":"alpha","host":"` + controllertest.Host + `"}`)
	}},
	"move-backup": {before: (*waiting).registers, run: func(w *waiting) *controller.Job {
		return w.ask(`{"operation":"move-backup","workspace":"alpha","backupRepositoryId":"other"}`)
	}},
}

// outdates has the version applied to alpha be unknown, and the template service say that the
// version with this ref and commit comes after it.
func (w *waiting) outdates(ref, commit string) {
	w.unknown(w.t, "alpha")
	w.tmpl.checkSince = func(_, asked, _ string) (*templates.Checked, error) {
		if asked != ref {
			return nil, errors.New("asked for " + asked)
		}
		return &templates.Checked{Source: sampleTemplate.Source, Commit: commit, Definition: true, Descends: ptr(true)}, nil
	}
}

func asks(operation string) func(w *waiting) *controller.Job {
	return func(w *waiting) *controller.Job {
		return w.ask(`{"operation":"` + operation + `","workspace":"alpha"}`)
	}
}

func (w *waiting) stopped() {
	if s := waitEnded(w.t, w.ask(`{"operation":"stop","workspace":"alpha"}`)); s.State != jobs.Succeeded {
		w.t.Fatalf("%+v", s.Error)
	}
}
func (w *waiting) changes() { writeFile(w.t, w.root, "alpha/notes.txt", "mine\n") }
func (w *waiting) selects() {
	old, err := w.data.Selection(w.t.Context(), "alpha")
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.data.SaveSelection(w.t.Context(), "alpha", []string{"workspace"}, old.Revision, []string{"workspace"}); err != nil {
		w.t.Fatal(err)
	}
}
func (w *waiting) registers() {
	other := filepath.Join(w.t.TempDir(), "other.git")
	if _, err := git.PlainInit(other, true); err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.data.RegisterBackupRepository(w.t.Context(), store.BackupRepository{Name: "Other", URL: other}); err != nil {
		w.t.Fatal(err)
	}
}

// branches has the backup repository have a branch that goes on from the workspace's.
func (w *waiting) branches() {
	w.contribute(w.t, "alpha", "review", map[string]string{"reviewed.txt": "theirs\n"})
}

// repository is the wait in which one step can ask the backup repository more than once.
const repository = "the backup repository"

//go:embed README.md
var readme string

// readWaits reads README.md: which waits begin a change, and the waits of each operation.
func readWaits(t *testing.T) (changes map[string]bool, operations map[string][]string) {
	t.Helper()
	changes, operations = map[string]bool{}, map[string][]string{}
	for line := range strings.Lines(readme) {
		var cells []string
		for _, cell := range strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|") {
			cells = append(cells, strings.TrimSpace(cell))
		}
		switch {
		case !strings.HasPrefix(line, "|"), strings.HasPrefix(line, "| ---"), cells[0] == "Wait", cells[0] == "Operation":
		case len(cells) == 3:
			changes[cells[0]] = cells[1] == "yes"
		case len(cells) == 2:
			for _, wait := range strings.Split(cells[1], "; ") {
				if group, ok := operations[wait]; ok {
					operations[cells[0]] = append(operations[cells[0]], group...)
				} else if _, ok := changes[wait]; ok {
					operations[cells[0]] = append(operations[cells[0]], wait)
				} else {
					t.Fatalf("README.md does not say what %q is", wait)
				}
			}
		default:
			t.Fatalf("README.md has the line %s", line)
		}
	}
	for name := range operations {
		if strings.HasPrefix(name, "*") {
			delete(operations, name)
		}
	}
	return changes, operations
}

// TestTheRootCanGoAtEachWait has the workspace root go away at each wait of each operation, for
// good and until the next wait. Whatever the job was doing, nothing that the data have of a
// workspace goes, the job fails for the root or has nothing to do with it, what is left in the
// folder in its place is named, and the same job succeeds once the root is back.
func TestTheRootCanGoAtEachWait(t *testing.T) {
	changes, listed := readWaits(t)
	for name := range listed {
		if _, tested := waitingJobs[name]; !tested {
			t.Errorf("README.md has the operation %s, which has no test", name)
		}
	}
	for name, job := range waitingJobs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			begin := func(t *testing.T) *waiting {
				w := newWaiting(t, !job.plain)
				w.createWorkspace(t, "beta")
				if name != "create" {
					w.createWorkspace(t, "alpha")
				}
				if job.before != nil {
					job.before(w)
				}
				w.look(t)
				return w
			}
			w := begin(t)
			w.watch(nil)
			if s := waitEnded(t, job.run(w)); s.State != jobs.Succeeded {
				t.Fatalf("with its root it comes to %+v", s.Error)
			}
			every := listed[name]
			if waited := w.all(); !slices.Equal(waited, every) {
				t.Fatalf("it waits for\n%s\nand README.md has\n%s", strings.Join(waited, "; "), strings.Join(every, "; "))
			}
			for i, wait := range every {
				for _, stays := range []bool{true, false} {
					title := fmt.Sprintf("%d %s, for good", i, wait)
					if !stays {
						title = fmt.Sprintf("%d %s, until the next", i, wait)
					}
					t.Run(title, func(t *testing.T) {
						t.Parallel()
						w := begin(t)
						before := map[string]string{"alpha": w.everything("alpha"), "beta": w.everything("beta")}
						gone, back := false, false
						w.watch(func(at int, _ string) {
							switch {
							case at == i:
								w.goes()
								gone = true
							case at == i+1 && !stays:
								w.comes()
								back = true
							}
						})
						asked := job.run(w)
						s := waitEnded(t, asked)
						// With the root back, the controller applies policies by itself at once. That
						// job gets its turn only when this one has ended, and what follows is its own.
						waited := w.all()
						waited = waited[min(i+1, len(waited)):]
						if next := slices.Index(waited, "its turn"); next >= 0 {
							waited = waited[:next]
						}
						for _, further := range waited {
							if changes[further] && !(further == wait && wait == repository) {
								t.Errorf("after the root went, %s", further)
							}
						}
						w.watch(nil)
						if !gone {
							t.Fatal("the root did not go")
						}
						if !back {
							w.comes()
						}
						// Whatever ended the job, it leaves nothing open on the disk that went.
						if open := openBelow(t, w.root); len(open) != 0 {
							t.Errorf("the process still has %v open", open)
						}
						// The controller's record is the end of a move, and stands.
						recorded := wait == "the controller's record"
						if recorded && s.State != jobs.Succeeded || !recorded && (s.State != jobs.Failed || s.Error.Kind != workspace.KindUnusable) {
							t.Errorf("the job is %s, %+v\n%s", s.State, s.Error, logText(asked))
						}
						if left := entries(t, w.other()); len(left) > 0 {
							says := "the other folder has a folder alpha"
							if back {
								says = "the workspace root is back by now"
							}
							if s.Error == nil || !strings.Contains(s.Error.Message, says) {
								t.Errorf("the other folder has %v, and the job says %+v", left, s.Error)
							}
						}
						w.look(t)
						if after := w.everything("beta"); after != before["beta"] {
							t.Errorf("beta was %s and is %s", before["beta"], after)
						}
						if after := w.everything("alpha"); name != "create" && !job.removes && !recorded && after != before["alpha"] {
							t.Errorf("alpha was %s and is %s", before["alpha"], after)
						}
						again := job.repeats
						if again == nil {
							again = job.run
						}
						if recorded {
							return
						}
						repeated := again(w)
						if repeated == nil {
							return
						}
						if s := waitEnded(t, repeated); s.State != jobs.Succeeded {
							t.Errorf("with the root back it comes to %+v\n%s", s.Error, logText(repeated))
						}
						if c := w.docker.container(filepath.Join(w.root, "alpha")); c != nil && c.state == devcontainer.StateRunning {
							if is, err := os.Lstat(filepath.Join(w.root, "alpha")); err != nil || !os.SameFile(is, c.folder) {
								t.Errorf("the container runs on another folder, %v", err)
							}
						}
					})
				}
			}
		})
	}
}

// TestACreateWhoseRootWentWhileItWaitedEnds answers the interview of a create once the host has
// said that its workspace root is another folder. The answer is refused, and nothing is made
// there which would make that folder look like the root.
func TestACreateWhoseRootWentWhileItWaitedEnds(t *testing.T) {
	w := newWaiting(t, true)
	w.createWorkspace(t, "beta")
	before := w.everything("beta")
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	w.goes()
	lists := func(status int, says string) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			is, body := w.do(t, http.MethodGet, "/api/workspaces", "")
			if is == status && strings.Contains(body, says) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("the list is %d %s", is, body)
			}
		}
	}
	lists(http.StatusInternalServerError, workspace.KindUnusable)
	if status, body := w.answer(t, job, sessionAsking); status != http.StatusInternalServerError || !strings.Contains(body, workspace.KindUnusable) {
		t.Errorf("the answer: %d %s", status, body)
	}
	if s := waitEnded(t, job); s.State != jobs.Failed || s.Error.Kind != workspace.KindUnusable {
		t.Errorf("the job is %+v, %+v", s, s.Error)
	}
	time.Sleep(3 * time.Second) // The root is listed again.
	lists(http.StatusInternalServerError, workspace.KindUnusable)
	w.comes()
	if left := entries(t, w.other()); len(left) != 0 {
		t.Errorf("the other folder has %v", left)
	}
	lists(http.StatusOK, `"name":"beta"`)
	if after := w.everything("beta"); after != before {
		t.Errorf("beta was %s and is %s", before, after)
	}
	w.createWorkspace(t, "alpha")
}

func (d *sampleDocker) RemoveSocket(string) error { return nil }

func (d *sampleDocker) RemoveVolume(context.Context, string, string) (string, error) { return "", nil }
