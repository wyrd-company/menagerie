package main

import (
	"context"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/api"
	"github.com/wyrd-company/menagerie/backend/internal/backups"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// composition is what a test composes the service from, as run does. The host
// has no provisioning services.
type composition struct {
	cfg     *config.Config
	root    *workspace.Root
	data    *store.Store
	runtime *devcontainer.Runtime
	jobs    *jobs.Manager
	hooks   *throwaway.HookRunner
	images  *throwaway.Images
	webhook *alerts.Webhook
}

// compose returns the workspace API with the agent of this process, which are
// connected until the test ends.
func compose(t *testing.T, c composition) (*api.Server, *controller.Controller) {
	t.Helper()
	credentials := gitCredentials(c.cfg, nil)
	steps := provisioning.New(provisioning.Options{Runtime: provisioning.Adapt(c.runtime), Data: c.data})
	commitJobs := newCommits(c.root, &backups.Repositories{Credentials: credentials, Assigned: func(ctx context.Context, workspace string) (agentprotocol.Assignment, error) {
		return controller.Assignment(ctx, c.data, workspace)
	}}, c.jobs)
	operations, interviews := hostOperations(c.cfg, c.root, c.data, credentials, steps, commitJobs, c.hooks, c.images)
	hosts, disconnect, err := connectAgent(context.Background(), controllerOptions(c.cfg, c.data, c.webhook), agent.Options{
		Host: func() agentprotocol.Host { return host(c.cfg, c.root) }, HostRequests: hostRequests(c.cfg, c.root, c.runtime, provisioning.Clients{}, credentials),
		Jobs: c.jobs, Operations: operations, Interviews: interviews, Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(disconnect)
	versions := &registry.Registry{Data: c.data, Hosts: hosts, Root: c.root}
	return newServer(c.cfg, c.root, c.data, c.runtime, steps, hosts, versions), hosts
}

// composeServer is compose's API alone.
func composeServer(t *testing.T, c composition) *api.Server {
	t.Helper()
	server, _ := compose(t, c)
	return server
}
