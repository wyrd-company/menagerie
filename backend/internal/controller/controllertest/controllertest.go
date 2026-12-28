// ---
// relationships:
//   implements: controller-and-agents
// ---

// Package controllertest connects a controller and an agent in a test, as the
// process that has both roles does.
package controllertest

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Host is the host of the agent.
const Host = "host-a"

// agents are those of the controllers that Connect made.
var agents sync.Map

type connected struct {
	agent *agent.Agent
	data  *store.Store
	own   *agentstore.Store
}

// Connect returns a controller on data whose one host has an agent that runs
// opts, connected until the test ends. The agent's jobs run in ctx. What opts lacks
// of a host is that of an empty one.
func Connect(t testing.TB, ctx context.Context, data *store.Store, opts agent.Options) *controller.Controller {
	t.Helper()
	return ConnectOver(t, ctx, &Network{}, data, opts)
}

// ConnectOver is Connect over a network that the test can cut.
func ConnectOver(t testing.TB, ctx context.Context, network *Network, data *store.Store, opts agent.Options) *controller.Controller {
	t.Helper()
	if err := data.AddHost(t.Context(), Host); err != nil {
		t.Fatal(err)
	}
	ends, end := context.WithCancel(context.Background())
	c, err := controller.New(ends, controller.Options{Version: "1.0.0", Data: data, Logf: t.Logf})
	if err != nil {
		end()
		t.Fatal(err)
	}
	Complete(t, &opts)
	process, exit := context.WithCancel(ctx)
	a := agent.New(process, opts)
	agents.Store(c, connected{a, data, opts.Data})
	var running sync.WaitGroup
	network.Reach(c)
	running.Go(func() { a.Run(ends, network.Dial) })
	t.Cleanup(func() {
		end()
		running.Wait()
		// Its process ends too, so that nothing of it uses the data that are closed next.
		exit()
		a.Wait()
		c.Wait()
		agents.Delete(c)
	})
	opened, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	if err := c.AwaitInventory(opened, Host); err != nil {
		t.Fatalf("the agent did not connect: %v", err)
	}
	return c
}

// Complete gives an agent's options what they lack of an empty host.
func Complete(t testing.TB, opts *agent.Options) {
	t.Helper()
	if opts.Host == nil {
		opts.Host = func() agentprotocol.Host {
			return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}
		}
	}
	if opts.Data == nil {
		opts.Data = AgentData(t)
	}
	if opts.HostRequests.Root == nil {
		root, err := workspace.NewRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		opts.HostRequests.Root = root
	}
	if opts.HostRequests.Status == nil {
		opts.HostRequests.Status = noContainers{}
	}
}

// AgentData opens an agent's empty database until the test ends, as the start of a process
// with both roles leaves it, which knows that the host has no workspace.
func AgentData(t testing.TB) *agentstore.Store {
	t.Helper()
	data, err := agentstore.Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := data.Update(t.Context(), func(tx *agentstore.Tx) error { return tx.HasFolders(nil, "") }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	return data
}

type noContainers struct{}

func (noContainers) Status(context.Context, string) (devcontainer.Status, error) {
	return devcontainer.Status{State: devcontainer.StateNoContainer}, nil
}

// Look has the agent look at its whole host now, and waits until the controller has
// recorded what it found.
func Look(t testing.TB, c *controller.Controller) {
	t.Helper()
	v, _ := agents.Load(c)
	of := v.(connected)
	Recorded(t, of.data, Host, of.agent, of.own)
}

// Recorded has an agent look at its whole host, and waits until the controller has
// recorded what it finds and the agent has the assignments that follow from that.
func Recorded(t testing.TB, data *store.Store, host string, a *agent.Agent, own *agentstore.Store) {
	t.Helper()
	var got []store.HostReport
	var lacks []string
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		assigned := lacks == nil
		a.Look()
		if err := data.Update(t.Context(), func(tx *store.Tx) (err error) { got, err = tx.ReportsBy(host); return err }); err != nil {
			t.Fatal(err)
		}
		want := a.Workspaces()
		if lacks = unassigned(t, data, host, own); lacks == nil && assigned && slices.EqualFunc(got, want, same) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("host %s lacks the assignments of %q; the controller has %+v of it, which has %+v", host, lacks, got, want)
		}
	}
}

// unassigned are the workspaces of a host whose present assignment its agent lacks.
func unassigned(t testing.TB, data *store.Store, host string, own *agentstore.Store) (lacks []string) {
	t.Helper()
	var names []string
	if err := data.Update(t.Context(), func(tx *store.Tx) (err error) { names, err = tx.WorkspacesOf(host); return err }); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		present, err := controller.Assignment(t.Context(), data, name)
		if errors.Is(err, workspace.ErrNotFound) {
			lacks = append(lacks, name) // It has gone since.
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if holding, err := own.Holding(t.Context(), name); err != nil {
			t.Fatal(err)
		} else if !holding.Folder.There {
			continue // An assignment gives nothing without the folder.
		}
		if stored, err := own.Assignment(t.Context(), name); err != nil || document(stored) != document(present) {
			lacks = append(lacks, name)
		}
	}
	return lacks
}

// document is an assignment as a session carries it.
func document(a agentprotocol.Assignment) string {
	line, err := agentprotocol.Encode(agentprotocol.Controller, agentprotocol.Request{ID: strings.Repeat("0", 32), Params: agentprotocol.Assign{Revision: 1, Assignments: []agentprotocol.Assignment{a}}})
	if err != nil {
		return err.Error()
	}
	return string(line)
}

// same says that a stored report is that of the agent.
func same(got store.HostReport, want agentprotocol.ReportedWorkspace) bool {
	if got.Workspace != want.Workspace || got.Silent != (want.State == agentprotocol.StateUnknown) || !got.Silent && got.State != want.State {
		return false
	}
	if (got.Record == nil) != (want.AppliedRecord == nil) || got.Record != nil && (got.Record.Source != want.AppliedRecord.Source || got.Record.Commit != want.AppliedRecord.Commit || got.Record.Ref != text(want.AppliedRecord.Ref)) {
		return false
	}
	return (got.Silent || got.ContainerID == text(want.ContainerID)) && slices.Equal(got.BoundNames, want.BoundNames) && got.XolotlKey == text(want.XolotlKey) &&
		maps.Equal(got.Values, want.Values) && reflect.DeepEqual(got.AppliedRevision, want.AppliedRevision) && reflect.DeepEqual(got.FailedRevision, want.FailedRevision)
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Settle waits until every job of the agent has ended and the controller has
// each of their events.
func Settle(t testing.TB, c *controller.Controller, agents *jobs.Manager) {
	t.Helper()
	agents.Wait()
	for _, job := range agents.All() {
		want := job.Snapshot().LastEventID
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			if copied, ok := c.Get(job.ID()); ok && copied.Snapshot().LastEventID == want {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the controller does not have the %d events of job %s", want, job.ID())
			}
		}
	}
}
