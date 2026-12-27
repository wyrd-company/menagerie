// ---
// relationships:
//   implements: controller-and-agents
// ---

package main

import (
	"context"
	"log"
	"runtime"
	"runtime/debug"
	"sync"
	"syscall"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// localHost is the name of the host of the agent in this process.
const localHost = "local"

// controllerOptions compose the controller, whose alerts go to webhook, nil for
// none.
func controllerOptions(cfg *config.Config, data *store.Store, webhook *alerts.Webhook) controller.Options {
	opts := controller.Options{Version: version(), HostOf: func(string) string { return localHost },
		WorkspaceHost: func(context.Context, string) (string, error) { return localHost, nil }, Data: data, Logf: log.Printf}
	if webhook != nil {
		opts.Alerts, opts.LongRunning = webhook, cfg.Alerts.LongRunning.Value()
	}
	return opts
}

// connectAgent starts the controller and the agent of this process, whose jobs
// run in ctx, and returns once they are connected over a pipe in memory.
// disconnect ends their session and returns when its last call has, before
// anything the calls use is closed. The end of ctx does not end the session, so
// that the controller hears how the jobs it cancels end.
func connectAgent(ctx context.Context, ofController controller.Options, ofAgent agent.Options) (c *controller.Controller, disconnect func(), err error) {
	connected, end := context.WithCancel(context.WithoutCancel(ctx))
	if c, err = controller.New(connected, ofController); err != nil {
		end()
		return nil, nil, err
	}
	// Its jobs change the data that the controller's assignments come from.
	ofAgent.Assigned = func(ctx context.Context, workspace string) (agentprotocol.Assignment, error) {
		return controller.Assignment(ctx, ofController.Data, workspace)
	}
	var running sync.WaitGroup
	running.Go(func() { agent.New(ctx, ofAgent).Run(connected, c.Pipe(localHost)) })
	disconnect = func() {
		end()
		running.Wait()
		c.Wait()
	}
	if err := c.AwaitHost(ctx, localHost); err != nil {
		disconnect()
		return nil, nil, err
	}
	return c, disconnect, nil
}

// host is what this process's host is.
func host(cfg *config.Config, root *workspace.Root) agentprotocol.Host {
	out := agentprotocol.Host{MenagerieVersion: version(), Architecture: runtime.GOARCH, WorkspaceRoot: root.Path()}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(root.Path(), &stat); err != nil {
		log.Printf("menagerie: reading the free space of the workspace root: %v", err)
	} else {
		out.FreeBytes = int64(stat.Bavail) * int64(stat.Bsize)
	}
	if p := cfg.Provisioning; p != nil && p.Xolotl != nil && p.Xolotl.KeyPolicy != "" {
		out.XolotlKeyPolicy = &p.Xolotl.KeyPolicy
	}
	return out
}

// version is the version this executable was built from.
func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}
