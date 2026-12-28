package agent_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// rig is an agent and a controller's side that does nothing by itself: a test
// asks, and reads the events and reports that came.
type rig struct {
	*testing.T
	agent      *agent.Agent
	jobs       *jobs.Manager
	data       *agentstore.Store
	records    *agent.Records
	root       *workspace.Root
	controller *agentsession.Controller
	interviews *interviews

	credentials gitcreds.ChoiceSource
	// release ends the jobs that wait. steps, run and cancelled are what a test
	// makes of them. Each is made in the bubble, which could not wait on another.
	release   chan struct{}
	steps     chan string
	steps2    chan struct{}
	run       chan *jobs.Run
	cancelled chan struct{}
	// containers is told of a container that changed, as Docker Engine tells it.
	containers chan string

	// handOver is what the agent hands over to its controller, nil for nothing, and logged are
	// its lines.
	handOver *agent.HandOver
	logged   []string
	// welcoming is called once a hello arrived, before its session begins.
	welcoming func()
	// answer answers a request of the agent.
	answer func(ctx context.Context, s *agentsession.Session, p agentprotocol.Params) (agentprotocol.Result, error)

	mu     sync.Mutex
	events []agentprotocol.JobEvent
	// all are the reports and events in the order they came.
	all    []agentprotocol.Report
	hellos []agentprotocol.Hello
	// states are those of the containers, no-container for one that is not here, and away
	// says that Docker Engine does not answer.
	states map[string]string
	away   bool
	// answers has Docker Engine answer once it is closed, nil for at once.
	answers chan struct{}
	// bindings are what the workspaces' bindings hold. unread says that Wyrwood does not
	// answer.
	bindings map[string]agentprotocol.Binding
	unread   bool
	revision int64
}

func (r *rig) Status(_ context.Context, folder string) (devcontainer.Status, error) {
	r.mu.Lock()
	answers := r.answers
	r.mu.Unlock()
	if answers != nil {
		<-answers
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.away {
		return devcontainer.Status{}, errors.New("Docker Engine does not answer")
	}
	state, ok := r.states[filepath.Base(folder)]
	if !ok {
		return devcontainer.Status{State: devcontainer.StateNoContainer}, nil
	}
	return devcontainer.Status{State: state, ContainerID: "of-" + filepath.Base(folder)}, nil
}

func (r *rig) binding(_ context.Context, name string) (agentprotocol.Binding, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unread {
		return agentprotocol.Binding{}, errors.New("Wyrwood does not answer")
	}
	return r.bindings[name], nil
}

// with changes what the host is.
func (r *rig) with(change func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change()
}

// inBubble runs a test on an agent whose host is given by prepare before it starts.
func inBubble(t *testing.T, operations func(r *rig) agent.Operations, test func(r *rig), prepare ...func(r *rig)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		process, end := context.WithCancel(context.Background())
		r := &rig{T: t, interviews: &interviews{release: make(chan struct{})},
			release: make(chan struct{}), steps: make(chan string, 1), steps2: make(chan struct{}), run: make(chan *jobs.Run, 1), cancelled: make(chan struct{}), containers: make(chan string),
			records: agent.NewRecords(), states: map[string]string{}, bindings: map[string]agentprotocol.Binding{}}
		dir := t.TempDir()
		var err error
		if r.data, err = agentstore.Open(filepath.Join(dir, "state", "agent.db")); err != nil {
			t.Fatal(err)
		}
		// As the start of a process with both roles leaves it, which knows that the host has
		// no workspace.
		if err := r.data.Update(t.Context(), func(tx *agentstore.Tx) error { return tx.HasFolders(nil, "") }); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "workspaces"), 0o755); err != nil {
			t.Fatal(err)
		}
		if r.root, err = workspace.NewRoot(filepath.Join(dir, "workspaces")); err != nil {
			t.Fatal(err)
		}
		r.jobs = jobs.NewManager(process, jobs.Options{Place: agent.Places(r.data, r.root)})
		for _, p := range prepare {
			p(r)
		}
		r.controller = agentsession.NewController(process, agentsession.ControllerOptions{Version: "1.0.0", Handler: agentsession.Handler{
			Starting: func(s *agentsession.Session) {
				if r.welcoming != nil {
					r.welcoming()
				}
				r.mu.Lock()
				defer r.mu.Unlock()
				r.hellos = append(r.hellos, s.Hello())
			},
			Received: func(_ context.Context, _ *agentsession.Session, report agentprotocol.Report) {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.all = append(r.all, report)
				if event, ok := report.(agentprotocol.JobEvent); ok {
					r.events = append(r.events, event)
				}
			},
			Answer: func(ctx context.Context, s *agentsession.Session, p agentprotocol.Params) (agentprotocol.Result, error) {
				return r.answer(ctx, s, p)
			},
		}})
		r.agent = agent.New(process, agent.Options{
			Host: func() agentprotocol.Host {
				return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}
			},
			HostRequests: agent.HostRequests{Root: r.root, Status: r, Credentials: r.credentials}, Data: r.data, Records: r.records, Binding: r.binding,
			Containers: func(ctx context.Context, changed func(string)) {
				for {
					select {
					case name := <-r.containers:
						if name != "" {
							name = r.folder(name)
						}
						changed(name)
					case <-ctx.Done():
						return
					}
				}
			},
			Jobs: r.jobs, Operations: operations(r), Interviews: r.interviews, HandOver: r.handOver,
			Logf: func(format string, args ...any) {
				t.Logf(format, args...)
				r.mu.Lock()
				defer r.mu.Unlock()
				r.logged = append(r.logged, fmt.Sprintf(format, args...))
			},
		})
		ended := make(chan struct{})
		go func() { defer close(ended); r.agent.Run(process, r.controller.Pipe("host-a")) }()
		defer func() {
			end()
			<-ended
			r.controller.Wait()
			r.jobs.Wait()
			synctest.Wait()
			_ = r.data.Close()
		}()
		synctest.Wait()
		test(r)
	})
}

// folder is the path of a workspace's folder.
func (r *rig) folder(name string) string { return filepath.Join(r.root.Path(), name) }

func (r *rig) makes(names ...string) {
	r.Helper()
	for _, name := range names {
		git := filepath.Join(r.folder(name), ".git")
		r.ok(os.MkdirAll(git, 0o755), os.WriteFile(filepath.Join(git, "HEAD"), nil, 0o644))
	}
}

// applies has the applied record of a workspace's folder say this.
func (r *rig) applies(name, source, ref, commit string) {
	r.Helper()
	r.makes(name)
	record := `{"applications":[{"target":".","template":"` + source + `@` + ref + `","source":"` + source + `","commit":"` + commit + `"}]}`
	if err := os.WriteFile(filepath.Join(r.folder(name), applied.FileName), []byte(record), 0o644); err != nil {
		r.Fatal(err)
	}
}

// ok fails the test for an error.
func (r *rig) ok(errs ...error) {
	r.Helper()
	if err := errors.Join(errs...); err != nil {
		r.Fatal(err)
	}
}

// assigned stores assignments as the controller's next ones, without a session.
func (r *rig) assigned(assignments ...agentprotocol.Assignment) {
	r.Helper()
	r.revision++
	_, _, err := r.data.Assign(r.Context(), r.revision, assignments, "an earlier process")
	r.ok(err)
}

// there has the folder of each workspace be there with its assignment.
func (r *rig) there(assignments ...agentprotocol.Assignment) {
	r.Helper()
	for _, a := range assignments {
		r.makes(a.Workspace)
	}
	r.assigned(assignments...)
}

// assign sends assignments as the controller does.
func (r *rig) assign(assignments ...agentprotocol.Assignment) {
	r.Helper()
	r.revision++
	if got, err := ask(r, r.session(), agentprotocol.Assign{Revision: r.revision, Assignments: assignments}); err != nil {
		r.Fatalf("%s, %v", got, err)
	}
}

// idOf is the workspace that the controller first gives a name.
func idOf(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:16])
}

func assignment(name string) agentprotocol.Assignment {
	return agentprotocol.Assignment{Workspace: name, WorkspaceID: idOf(name), Role: agentprotocol.RoleActive, SelectionImported: true, SelectionRevision: 1, Policies: []string{}, Values: map[string]string{}}
}

func (r *rig) got() []agentprotocol.JobEvent {
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// reports are what came since the last call, in its order.
func (r *rig) reports() []agentprotocol.Report {
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	all := r.all
	r.all = nil
	return all
}

// locked has another process hold the agent's data, so that every look at it fails, until
// release is called. It begins once nobody has them.
func (r *rig) locked() (release func()) {
	r.Helper()
	synctest.Wait()
	db, err := sql.Open("sqlite", "file:"+r.data.Path()+"?_txlock=immediate")
	if err != nil {
		r.Fatal(err)
	}
	tx, err := db.Begin()
	r.ok(err)
	return sync.OnceFunc(func() { r.ok(tx.Rollback(), db.Close()) })
}

// busy has the agent's data held by someone else until release is called.
func (r *rig) busy() (release func()) {
	held, let := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.data.Update(context.Background(), func(*agentstore.Tx) error { close(held); <-let; return nil })
	}()
	<-held
	return sync.OnceFunc(func() { close(let); <-done })
}
