// ---
// relationships:
//   implements: controller-and-agents
// ---

// Package controllertest connects a controller and an agent in a test, as the
// process that has both roles does.
package controllertest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// Host is the host of the agent.
const Host = "host-a"

// Connect returns a controller on data whose one host has an agent that runs
// opts, connected until the test ends. The agent's jobs run in ctx.
func Connect(t testing.TB, ctx context.Context, data *store.Store, opts agent.Options) *controller.Controller {
	t.Helper()
	return ConnectOver(t, ctx, &Network{}, data, opts)
}

// ConnectOver is Connect over a network that the test can cut.
func ConnectOver(t testing.TB, ctx context.Context, network *Network, data *store.Store, opts agent.Options) *controller.Controller {
	t.Helper()
	connected, end := context.WithCancel(context.Background())
	c, err := controller.New(connected, controller.Options{Version: "1.0.0", WorkspaceHost: func(context.Context, string) (string, error) { return Host, nil }, Data: data, Logf: t.Logf})
	if err != nil {
		end()
		t.Fatal(err)
	}
	if opts.Host == nil {
		opts.Host = func() agentprotocol.Host {
			return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}
		}
	}
	opts.Assigned = Assigned(data)
	var running sync.WaitGroup
	network.Reach(c)
	running.Go(func() { agent.New(ctx, opts).Run(connected, network.Dial) })
	t.Cleanup(func() {
		end()
		running.Wait()
		c.Wait()
	})
	opened, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if err := c.AwaitHost(opened, Host); err != nil {
		t.Fatalf("the agent did not connect: %v", err)
	}
	return c
}

// Assigned is that of an agent whose data is the controller's, as in the process
// that has both roles.
func Assigned(data *store.Store) func(context.Context, string) (agentprotocol.Assignment, error) {
	return func(ctx context.Context, workspace string) (agentprotocol.Assignment, error) {
		return controller.Assignment(ctx, data, workspace)
	}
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
