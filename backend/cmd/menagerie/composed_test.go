package main

import (
	"context"
	"sync"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/api"
	"github.com/wyrd-company/menagerie/backend/internal/backups"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// composition is what a test composes the service from, as run does.
type composition struct {
	cfg  *config.Config
	root *workspace.Root
	// data is the controller's, and held the agent's, nil for an empty one.
	data    *store.Store
	held    *agentstore.Store
	clients provisioning.Clients
	runtime *devcontainer.Runtime
	// ctx is that of jobs, nil for one that does not end.
	ctx     context.Context
	jobs    *jobs.Manager
	hooks   *throwaway.HookRunner
	images  *throwaway.Images
	webhook *alerts.Webhook
}

// noContainers is a host without Docker Engine, whose workspaces have no container.
type noContainers struct{}

func (noContainers) Status(context.Context, string) (devcontainer.Status, error) {
	return devcontainer.Status{State: devcontainer.StateNoContainer}, nil
}

// compose returns the workspace API with the agent of this process, which are
// connected until the test ends.
func compose(t *testing.T, c composition) (*api.Server, *controller.Controller) {
	t.Helper()
	if c.ctx == nil {
		c.ctx = context.Background()
	}
	if c.held == nil {
		c.held = controllertest.AgentData(t)
	}
	name, err := c.data.NameOwnHost(t.Context(), "sample-host")
	if err != nil {
		t.Fatal(err)
	}
	credentials, records := gitCredentials(c.cfg, nil), agent.NewRecords()
	steps := provisioning.New(provisioning.Options{Clients: c.clients, Runtime: provisioning.Adapt(c.runtime), Data: c.held})
	commitJobs := newCommits(c.root, c.held, &backups.Repositories{Credentials: credentials}, c.jobs)
	operations, interviews := hostOperations(c.cfg, c.root, c.held, records, credentials, steps, commitJobs, c.hooks, c.images)
	requests := hostRequests(c.cfg, c.root, c.runtime, c.clients, credentials)
	if c.runtime.Docker() == nil {
		requests.Status = noContainers{}
	}
	// A look at a workspace can outlive the test, and go test ends all of them when one logs that
	// is over.
	var logging sync.Mutex
	over := false
	t.Cleanup(func() { logging.Lock(); defer logging.Unlock(); over = true })
	logf := func(format string, args ...any) {
		logging.Lock()
		defer logging.Unlock()
		if !over {
			t.Logf(format, args...)
		}
	}
	process, exit := context.WithCancel(c.ctx)
	hosts, disconnect, err := connectAgent(process, name, controllerOptions(c.cfg, c.data, c.webhook), agent.Options{
		Host: func() agentprotocol.Host { return host(c.cfg, c.root) }, HostRequests: requests,
		Data: c.held, Records: records, Binding: steps.Binding,
		Jobs: c.jobs, Operations: operations, Interviews: interviews, Logf: logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Its process ends too, so that no look of it goes on for ever.
	t.Cleanup(func() { disconnect(); exit() })
	versions := &registry.Registry{Data: c.data, Hosts: hosts}
	return newServer(c.cfg, c.data, hosts, versions), hosts
}

// composeServer is compose's API alone.
func composeServer(t *testing.T, c composition) *api.Server {
	t.Helper()
	server, _ := compose(t, c)
	return server
}
