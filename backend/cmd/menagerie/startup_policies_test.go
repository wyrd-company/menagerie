package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
	"github.com/wyrd-company/wyrwood/operator"
)

type unavailableImport struct {
	provisioning.PolicyBindings
	entered chan string
}

func (b unavailableImport) Read(ctx context.Context, name string) (operator.Binding, bool, error) {
	select {
	case b.entered <- name:
	default:
	}
	<-ctx.Done() // An unreachable controller which doesn't answer, rather than refusing.
	return operator.Binding{}, false, ctx.Err()
}

// TestServiceListensWhilePolicyImportCannotReachWyrwood starts the service with workspaces
// whose policies only their bindings have, and a Wyrwood that never answers.
func TestServiceListensWhilePolicyImportCannotReachWyrwood(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir, data, held := t.TempDir(), testData(t), controllertest.AgentData(t)
	root, err := workspace.NewRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha", "beta", "gamma"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := held.HoldName(ctx, name, "container-"+name, "host", true); err != nil {
			t.Fatal(err)
		}
	}
	blocked := unavailableImport{entered: make(chan string, 1)}
	cfg := &config.Config{WorkspaceRoot: dir, TemplateService: config.TemplateService{Socket: filepath.Join(dir, "absent.sock")}}
	manager := jobs.NewManager(ctx, jobs.Options{})
	defer manager.Wait()
	defer cancel()
	began := time.Now()
	handler, _ := compose(t, composition{cfg: cfg, root: root, data: data, held: held, runtime: devcontainer.New(nil, devcontainer.Options{}), jobs: manager,
		clients: provisioning.Clients{Bindings: blocked, Agent: "host"}})
	if waited := time.Since(began); waited > 8*time.Second {
		t.Errorf("the start waited %s for Wyrwood", waited)
	}
	reservation, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := reservation.Addr().String()
	_ = reservation.Close()
	server := &http.Server{Addr: address, Handler: handler}
	finished := make(chan error, 1)
	go func() { finished <- serveWorkspace(ctx, server, nil, nil) }()
	defer func() {
		cancel()
		select {
		case err := <-finished:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("the server did not stop")
		}
	}()
	select {
	case <-blocked.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("import did not reach unavailable controller")
	}
	// Own the test's connections. The default transport may leave a spare
	// connection in StateNew, which Shutdown gives five seconds to send a
	// request. That is independent of the startup-availability assertion.
	transport := &http.Transport{DisableKeepAlives: true}
	client := &http.Client{Timeout: time.Second, Transport: transport}
	defer client.CloseIdleConnections()
	for _, path := range []string{"/healthz", "/api/jobs"} {
		response, err := client.Get("http://" + address + path)
		for deadline := time.Now().Add(2 * time.Second); err != nil && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			response, err = client.Get("http://" + address + path)
		}
		if err != nil {
			t.Fatalf("service unavailable while first import is blocked: %v", err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", path, response.StatusCode)
		}
	}
	for _, name := range []string{"alpha", "beta", "gamma"} {
		selection, err := data.Selection(ctx, name)
		if err != nil || selection.Imported {
			t.Fatalf("%s lost pending state: %+v %v", name, selection, err)
		}
	}
}
