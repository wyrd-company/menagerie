package main

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// TestTheLocalSessionOpensWithoutWaitingForSSHKeys starts with an SSH agent that takes the
// connection and never answers. The controller asks for the keys as the session opens, and
// nobody waits for them.
func TestTheLocalSessionOpensWithoutWaitingForSSHKeys(t *testing.T) {
	dir := t.TempDir()
	root, err := workspace.NewRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "agent.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	asked := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			defer conn.Close()
			close(asked)
			<-t.Context().Done()
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan bool, 1)
	done := make(chan struct{})
	cfg, data, held := &config.Config{}, testData(t), controllertest.AgentData(t)
	if _, err := data.NameOwnHost(ctx, "sample-host"); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(done)
		hosts, disconnect, err := connectAgent(ctx, "sample-host", controllerOptions(cfg, data, nil), agent.Options{Data: held,
			Host: func() agentprotocol.Host { return host(cfg, root) }, Jobs: jobs.NewManager(ctx, jobs.Options{}),
			HostRequests: hostRequests(cfg, root, devcontainer.New(nil, devcontainer.Options{}), provisioning.Clients{}, &gitcreds.Source{Socket: socket}),
		})
		if err != nil {
			t.Error(err)
			return
		}
		defer disconnect()
		ready <- len(hosts.Hosts()) == 1
		<-ctx.Done()
	}()
	defer func() { cancel(); <-done }()
	select {
	case connected := <-ready:
		if !connected {
			t.Fatal("the local host was not connected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the local session waited for SSH keys")
	}
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the SSH agent was not asked, so this shows nothing")
	}
}

// hostname is Docker Engine, which names the host or does not answer.
type hostname struct {
	name string
	err  error
}

func (h hostname) HostName(context.Context) (string, error) { return h.name, h.err }

// TestAHostIsNamedAsDockerNamesIt starts the service again and again, with what Docker Engine
// says each time. The host keeps its workspaces whatever its name is.
func TestAHostIsNamedAsDockerNamesIt(t *testing.T) {
	away := errors.New("Docker Engine does not answer")
	for name, starts := range map[string][]struct {
		docker hostname
		taken  string
		want   string
	}{
		"never named":   {{hostname{err: away}, "", "local"}, {hostname{name: "not a host's name"}, "", "local"}},
		"named later":   {{hostname{err: away}, "", "local"}, {hostname{name: "crane"}, "", "crane"}},
		"away later":    {{hostname{name: "crane"}, "", "crane"}, {hostname{err: away}, "", "crane"}, {hostname{name: ""}, "", "crane"}},
		"renamed":       {{hostname{name: "crane"}, "", "crane"}, {hostname{name: "heron"}, "", "heron"}, {hostname{err: away}, "", "heron"}},
		"never its own": {{hostname{name: "heron"}, "heron", "local"}, {hostname{name: "crane"}, "", "crane"}},
		"name is taken": {{hostname{name: "crane"}, "", "crane"}, {hostname{name: "heron"}, "heron", "crane"}, {hostname{err: away}, "", "crane"}},
	} {
		t.Run(name, func(t *testing.T) {
			held, decided, ctx := controllertest.AgentData(t), testData(t), t.Context()
			for i, start := range starts {
				if start.taken != "" {
					if err := decided.AddHost(ctx, start.taken); err != nil {
						t.Fatal(err)
					}
				}
				got, err := ownHost(ctx, held, decided, start.docker)
				if err != nil || got != start.want {
					t.Fatalf("start %d: the host is %q, %v, not %q", i, got, err, start.want)
				}
				// A later start knows by it whose agent this process was.
				if kept, err := held.Name(ctx); err != nil || kept != got {
					t.Errorf("start %d: the agent's data name the host %q, %v, not %q", i, kept, err, got)
				}
				if i == 0 {
					if err := decided.Update(ctx, func(tx *store.Tx) error { return tx.AddWorkspace("alpha", got) }); err != nil {
						t.Fatal(err)
					}
				}
				if on, err := decided.Host(ctx, "alpha"); err != nil || on != got {
					t.Errorf("start %d: the workspace is on %q, %v, not %q", i, on, err, got)
				}
			}
		})
	}
}

// TestAnAgentAloneIsNamed starts an agent alone again and again. The configuration's name comes
// before the one that Docker Engine gives, and without either the host keeps the one it had.
func TestAnAgentAloneIsNamed(t *testing.T) {
	away := errors.New("Docker Engine does not answer")
	type start struct {
		configured string
		docker     hostname
		want       string
	}
	for name, starts := range map[string][]start{
		"configured":              {{"crane", hostname{err: away}, "crane"}, {"crane", hostname{name: "heron"}, "crane"}},
		"named by Docker Engine":  {{"", hostname{name: "crane"}, "crane"}, {"", hostname{err: away}, "crane"}, {"", hostname{name: "not a host's name"}, "crane"}},
		"renamed":                 {{"", hostname{name: "crane"}, "crane"}, {"", hostname{name: "heron"}, "heron"}, {"stork", hostname{name: "heron"}, "stork"}, {"", hostname{err: away}, "stork"}},
		"never named":             {{"", hostname{err: away}, ""}, {"", hostname{name: "not a host's name"}, ""}, {"", hostname{}, ""}, {"", hostname{name: "crane"}, "crane"}},
		"no longer in both roles": {{"", hostname{err: away}, "local"}},
	} {
		t.Run(name, func(t *testing.T) {
			held, ctx := controllertest.AgentData(t), t.Context()
			if name == "no longer in both roles" {
				if _, err := ownHost(ctx, held, testData(t), hostname{err: away}); err != nil {
					t.Fatal(err)
				}
			}
			for i, s := range starts {
				got, err := hostName(ctx, held, s.docker, s.configured)
				if got != s.want || (err == nil) != (s.want != "") || err != nil && !strings.Contains(err.Error(), "controller.name") {
					t.Fatalf("start %d: the host is %q, %v, not %q", i, got, err, s.want)
				}
				if kept, err := held.Name(ctx); err != nil || kept != s.want {
					t.Errorf("start %d: the data name the host %q, %v, not %q", i, kept, err, s.want)
				}
			}
		})
	}
}

// TestAgentsOfOtherHostsConnectWhereTheConfigurationSays starts the service with and without
// agents.listen. With it an agent that dials is listed for the managers, and the listener is
// closed when the service has stopped.
func TestAgentsOfOtherHostsConnectWhereTheConfigurationSays(t *testing.T) {
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	dir := t.TempDir()
	root, err := workspace.NewRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, data, held := &config.Config{}, testData(t), controllertest.AgentData(t)
	if _, err := data.NameOwnHost(t.Context(), "sample-host"); err != nil {
		t.Fatal(err)
	}
	opts := controllerOptions(cfg, data, nil)
	if opts.HostKey, _, err = agentsession.LoadOrCreateKey(filepath.Join(dir, "controller-key")); err != nil {
		t.Fatal(err)
	}
	hosts, disconnect, err := connectAgent(t.Context(), "sample-host", opts, agent.Options{Data: held,
		Host: func() agentprotocol.Host { return host(cfg, root) }, Jobs: jobs.NewManager(t.Context(), jobs.Options{}),
		HostRequests: hostRequests(cfg, root, devcontainer.New(nil, devcontainer.Options{}), provisioning.Clients{}, &gitcreds.Source{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer disconnect()
	if failed, err := serveAgents(hosts, nil); failed != nil || err != nil {
		t.Errorf("without agents.listen: %v, %v", failed, err)
	}
	if _, err := serveAgents(hosts, &config.Agents{Listen: address}); err == nil || !strings.Contains(err.Error(), "agents.listen") {
		t.Errorf("an address that is in use: %v", err)
	}
	if err := free.Close(); err != nil {
		t.Fatal(err)
	}
	failed, err := serveAgents(hosts, &config.Agents{Listen: address})
	if err != nil {
		t.Fatal(err)
	}
	dial, err := agentsession.Enroll(agentsession.SSH{Address: address, HostKey: hosts.HostKey(), Name: "another-host"}, filepath.Join(dir, "agent-key"), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dial.Dial(t.Context()); !errors.Is(err, agentsession.ErrNotApproved) {
		t.Errorf("the agent gets %v", err)
	}
	if _, pending, err := hosts.Enrolled(t.Context()); err != nil || len(pending) != 1 || pending[0].Name != "another-host" || pending[0].Replaces {
		t.Errorf("pending are %+v, %v", pending, err)
	}
	disconnect()
	if _, err := dial.Dial(t.Context()); err == nil || errors.Is(err, agentsession.ErrNotApproved) {
		t.Errorf("after the stop an agent gets %v", err)
	}
	select {
	case err := <-failed:
		t.Errorf("a stop is a failure: %v", err)
	default:
	}
}
