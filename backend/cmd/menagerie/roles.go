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
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// localHost is the name of the host of the agent in this process.
const localHost = "local"

// connectAgent starts the controller and the agent of this process and connects
// them over a pipe in memory. disconnect ends their session and returns when its
// last call has, before anything the calls use is closed.
func connectAgent(ctx context.Context, opts agent.Options) (c *controller.Controller, disconnect func()) {
	ctx, cancel := context.WithCancel(ctx)
	ready := make(chan struct{})
	var first sync.Once
	c = controller.New(ctx, controller.Options{
		Version: version(), Logf: log.Printf,
		WorkspaceHost: func(context.Context, string) (string, error) { return localHost, nil },
		Started:       func(context.Context, *agentsession.Session) { first.Do(func() { close(ready) }) },
	})
	var running sync.WaitGroup
	running.Go(func() { agent.New(opts).Run(ctx, c.Pipe(localHost)) })
	select {
	case <-ready:
	case <-ctx.Done():
	}
	return c, func() {
		cancel()
		running.Wait()
		c.Wait()
	}
}

// host is what this process's host is.
func host(ctx context.Context, cfg *config.Config, root *workspace.Root, credentials *gitcreds.Source) agentprotocol.Host {
	out := agentprotocol.Host{MenagerieVersion: version(), Architecture: runtime.GOARCH, WorkspaceRoot: root.Path()}
	choices := gitcreds.Choices(ctx, credentials)
	for _, a := range choices.GitHubApps {
		out.Credentials = append(out.Credentials, agentprotocol.Credential{GitHubApp: a.Name})
	}
	for _, k := range choices.SSHKeys {
		out.Credentials = append(out.Credentials, agentprotocol.Credential{SSHKey: k.PublicKey})
	}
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
