package main

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/api"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

func newTestServer(t *testing.T, cfg *config.Config, root *workspace.Root, data *store.Store, credentials *gitcreds.Source, runtime *devcontainer.Runtime, clients provisioning.Clients, manager *jobs.Manager, hooks *throwaway.HookRunner, images *throwaway.Images) *api.Server {
	t.Helper()
	hosts, disconnect := connectHostRequests(t.Context(), cfg, root, runtime, clients, credentials)
	t.Cleanup(disconnect)
	return newServer(cfg, root, data, credentials, runtime, clients, manager, hooks, images, &registry.Registry{Data: data, Hosts: hosts, Root: root}, hosts)
}

func newTestHandler(t *testing.T, cfg *config.Config, root *workspace.Root, data *store.Store, credentials *gitcreds.Source, runtime *devcontainer.Runtime, clients provisioning.Clients, manager *jobs.Manager, hooks *throwaway.HookRunner, images *throwaway.Images) (http.Handler, error) {
	t.Helper()
	return signedIn(newTestServer(t, cfg, root, data, credentials, runtime, clients, manager, hooks, images), cfg.OIDC)
}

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
	go func() {
		defer close(done)
		hosts, disconnect := connectHostRequests(ctx, &config.Config{}, root, devcontainer.New(nil, devcontainer.Options{}), provisioning.Clients{}, &gitcreds.Source{Socket: socket})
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
