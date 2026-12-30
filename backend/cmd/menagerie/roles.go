// ---
// relationships:
//   implements: controller-and-agents
// ---

package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net"
	"runtime"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// controllerOptions compose the controller, whose alerts go to webhook, nil for
// none.
func controllerOptions(cfg *config.Config, data *store.Store, webhook *alerts.Webhook) controller.Options {
	opts := controller.Options{Version: version(), Data: data, Logf: log.Printf}
	if webhook != nil {
		opts.Alerts, opts.LongRunning = webhook, cfg.Alerts.LongRunning.Value()
	}
	if cfg.JobLimits != nil {
		opts.MoveLimit = cfg.JobLimits.Operations.Move.Value()
	}
	return opts
}

// serveAgents lets the agents of other hosts connect, when the configuration says where. The
// listener closes when the controller stops. failed receives why it stopped before, and is nil
// without a listener.
func serveAgents(hosts *controller.Controller, agents *config.Agents) (failed <-chan error, err error) {
	if agents == nil {
		return nil, nil
	}
	listener, err := net.Listen("tcp", agents.Listen)
	if err != nil {
		return nil, fmt.Errorf("agents.listen: %w", err)
	}
	log.Printf("menagerie: agents of other hosts can connect to %s; the key that their configuration names is %s", listener.Addr(), hosts.HostKey())
	failures := make(chan error, 1)
	go func() {
		if err := hosts.Serve(listener); err != nil {
			failures <- fmt.Errorf("agents.listen: %w", err)
		}
	}()
	return failures, nil
}

// nameWait is how long Docker Engine may take to name the host.
const nameWait = 5 * time.Second

// inventoryWait is how long a start waits for the agent's first inventory, so that the
// workspace list is whole from the first request on.
const inventoryWait = 30 * time.Second

// named is Docker Engine.
type named interface {
	HostName(ctx context.Context) (string, error)
}

// ownHost names the host of this process, and returns the name that the controller has
// for it. It is the one Docker Engine gives, or the last one that it had while Docker Engine does
// not answer. A name that another host has is not taken. The agent's data keep the name that the
// host has at the controller: by it a later start knows whose agent this process was.
func ownHost(ctx context.Context, held *agentstore.Store, decided *store.Store, docker named) (string, error) {
	name, err := held.Name(ctx)
	if err != nil {
		return "", err
	}
	called := cmp.Or(name, store.LocalHost)
	asked, stop := context.WithTimeout(ctx, nameWait)
	defer stop()
	switch given, err := docker.HostName(asked); {
	case err != nil:
		log.Printf("menagerie: Docker Engine does not name this host: %v", err)
	case !agentprotocol.ValidName(given):
		log.Printf("menagerie: Docker Engine names this host %q, which is no name of a host here", given)
	default:
		called = given
	}
	has, err := decided.NameOwnHost(ctx, called)
	if err != nil {
		return "", err
	}
	if has != called {
		log.Printf("menagerie: another host has the name %s, so this one is still %s", called, has)
	}
	if has != name {
		err = held.SetName(ctx, has)
	}
	return has, err
}

// dialController starts the agent of this host, whose jobs run in ctx, and keeps its session
// with the controller that dial reaches. leave ends the session, and returns when its last call
// has. The end of ctx does not, so what a job reports until then still arrives. Nobody waits for
// the jobs that the end of ctx cancels: a process that ends takes them with it, and one whose end
// the controller had not got has failed as agent-restarted once the agent is back.
func dialController(ctx context.Context, options agent.Options, dial agentsession.Dial) (leave func()) {
	connected, end := context.WithCancel(context.WithoutCancel(ctx))
	var running sync.WaitGroup
	running.Go(func() { agent.New(ctx, options).Run(connected, dial) })
	return func() {
		end()
		running.Wait()
	}
}

// hostName names the host of an agent alone: as the configuration does, or else as Docker Engine
// does, or did last while it does not answer. The controller knows the host by this name.
func hostName(ctx context.Context, held *agentstore.Store, docker named, configured string) (string, error) {
	before, err := held.Name(ctx)
	if err != nil {
		return "", err
	}
	name := configured
	if name == "" {
		asked, stop := context.WithTimeout(ctx, nameWait)
		defer stop()
		given, err := docker.HostName(asked)
		if err == nil && !agentprotocol.ValidName(given) {
			err = fmt.Errorf("Docker Engine names this host %q, which is no name of a host here", given)
		}
		switch {
		case err == nil:
			name = given
		case before == "":
			return "", fmt.Errorf("this host has no name that a manager could approve its key for: set controller.name in the configuration, or have Docker Engine name the host: %w", err)
		default:
			name = before
			log.Printf("menagerie: this host is still called %s: %v", before, err)
		}
	}
	if name == before {
		return name, nil
	}
	if before != "" {
		log.Printf("menagerie: this host was called %s before. To the controller %s is another host, whose key a manager has to approve; set controller.name to keep a name", before, name)
	}
	return name, held.SetName(ctx, name)
}

// connectAgent starts the controller and the agent of this process on the host with this
// name, whose jobs run in ctx. It returns once they are connected over a pipe in memory
// and the controller has recorded what is on the host, or later than it should take.
// disconnect ends their session and returns when its last call has, before
// anything the calls use is closed. The end of ctx does not end the session; see dialController.
func connectAgent(ctx context.Context, name string, ofController controller.Options, ofAgent agent.Options) (c *controller.Controller, disconnect func(), err error) {
	connected, end := context.WithCancel(context.WithoutCancel(ctx))
	if c, err = controller.New(connected, ofController); err != nil {
		end()
		return nil, nil, err
	}
	leave := dialController(ctx, ofAgent, c.Pipe(name))
	disconnect = func() {
		// Both sides end at once: neither is to dial, or to be dialed, again.
		end()
		leave()
		c.Wait()
	}
	if err := c.AwaitHost(ctx, name); err != nil {
		disconnect()
		return nil, nil, err
	}
	waiting, stop := context.WithTimeout(ctx, inventoryWait)
	defer stop()
	if err := c.AwaitInventory(waiting, name); err != nil && ctx.Err() == nil {
		log.Printf("menagerie: the workspaces of this host are still being looked at; until then they are shown as last known")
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

// builtVersion is Menagerie's version, which the image's build gives.
var builtVersion string

// version is the version this executable was built from.
func version() string {
	if builtVersion != "" {
		return builtVersion
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}
