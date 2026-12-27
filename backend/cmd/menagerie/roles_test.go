package main

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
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
	cfg, data := &config.Config{}, testData(t)
	go func() {
		defer close(done)
		hosts, disconnect, err := connectAgent(ctx, controllerOptions(cfg, data, nil), agent.Options{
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
