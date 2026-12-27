package main

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

func TestTheLocalSessionOpensWithoutListingSSHKeys(t *testing.T) {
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
	accepted := make(chan struct{}, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			defer conn.Close()
			accepted <- struct{}{}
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
	case <-accepted:
		t.Fatal("opening the session contacted the SSH agent")
	case connected := <-ready:
		if !connected {
			t.Fatal("the local host was not connected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the local session waited for SSH keys")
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
