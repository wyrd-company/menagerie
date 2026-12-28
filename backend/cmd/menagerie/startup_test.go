package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templatecheck"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

const (
	startSource = "https://git.example.invalid/example-org/kit"
	startCommit = "a100000000000000000000000000000000000001"
)

// listed lists the kit at version 1.0.0, its tag at startCommit, and
// checks every ref at that commit.
type listed struct{}

func (*listed) ReadAddress(context.Context, string) (*templates.Address, error) {
	return &templates.Address{Source: startSource, Base: startSource}, nil
}

func (*listed) ListVersions(context.Context, string, *templates.Credential) (*templates.Versions, error) {
	return &templates.Versions{Source: startSource, Versions: []templates.Version{{Version: "1.0.0", Tag: "1.0.0", Commit: startCommit}}}, nil
}
func (*listed) Check(context.Context, string, string, *templates.Credential) (*templates.Checked, error) {
	return &templates.Checked{Source: startSource, Commit: startCommit, Definition: true}, nil
}

func (l *listed) CheckSince(ctx context.Context, address, ref, _ string, credential *templates.Credential) (*templates.Checked, error) {
	return l.Check(ctx, address, ref, credential)
}

func TestStartupRefusesTheRemovedTemplatesKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	cfg := strings.Replace(printConfig, "/srv/sample/workspaces/", filepath.Join(dir, "absent"), 1)
	for _, tc := range []struct{ name, field string }{
		{"entries", "templates: [{id: kit, name: Kit, address: 'https://git.example.invalid/kit@1.0.0'}]\n"},
		{"empty", "templates: []\n"},
		{"null", "templates: null\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(cfg+tc.field), 0o600); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("configuration %s: line 8: remove the templates key because templates are now registered in the web interface", path)
			if err := run(path); err == nil || err.Error() != want {
				t.Fatalf("startup returned %v, want %q", err, want)
			}
		})
	}
}

// A start checks every registered template for new versions at once, with
// no request, and records the check.
func TestAStartChecksTheTemplatesWithNoRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, err := workspace.NewRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		data := testData(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if _, err := data.RegisterTemplate(ctx, store.Template{ID: "kit", Name: "Kit", Address: startSource, Source: startSource,
			CurrentVersion: "1.0.0", CurrentTag: "1.0.0", CurrentCommit: startCommit}); err != nil {
			t.Fatal(err)
		}
		if _, err := data.NameOwnHost(ctx, "sample-host"); err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{}
		of := agent.Options{
			Host: func() agentprotocol.Host { return host(cfg, root) }, Jobs: jobs.NewManager(ctx, jobs.Options{}),
			HostRequests: agent.HostRequests{Root: root, Templates: templatecheck.Checks{Templates: &listed{}}},
		}
		controllertest.Complete(t, &of)
		hosts, err := controller.New(ctx, controllerOptions(cfg, data, nil))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { cancel(); hosts.Wait() }()
		versions := &registry.Registry{Data: data, Hosts: hosts}
		stop := checkVersions(ctx, &config.Config{}, versions, hosts)
		defer stop()
		// The controller has started its schedule before it can see any agent.
		synctest.Wait()
		before, err := data.Template(ctx, "kit")
		if err != nil || !before.CheckedAt.IsZero() {
			t.Fatalf("check before a host connected: %+v, %v", before, err)
		}
		disconnect := dialController(ctx, of, hosts.Pipe("sample-host"))
		defer disconnect()
		const within = 10 * time.Second
		for deadline := time.Now().Add(within); ; time.Sleep(20 * time.Millisecond) {
			tpl, err := data.Template(ctx, "kit")
			if err != nil {
				t.Fatal(err)
			}
			if !tpl.CheckedAt.IsZero() {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("a start recorded no version check of the kit within %s, with no request", within)
			}
		}
	})
}

// TestAPartThatDoesNotStartClosesThoseBefore has each part of the agent's start fail in turn. The
// error is that of the part, and the sockets that were opened before it are closed again.
func TestAPartThatDoesNotStartClosesThoseBefore(t *testing.T) {
	// The image has the client of the workspace sockets beside the service.
	client, err := clientPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(client, []byte("sample client"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(client) })
	for name, c := range map[string]struct {
		change func(t *testing.T, cfg *config.Config)
		says   string
	}{
		"the workspace sockets": {func(t *testing.T, cfg *config.Config) {
			cfg.WorkspaceSocket.Folder = filepath.Join(cfg.WorkspaceSocket.Folder, "absent")
		}, "workspace-socket.folder"},
		"the hook runner socket": {func(t *testing.T, cfg *config.Config) {
			if err := os.WriteFile(cfg.TemplateService.HookRunnerSocket, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, "hook runner socket"},
		"what provisions": {func(_ *testing.T, cfg *config.Config) {
			cfg.Provisioning = &config.Provisioning{Wyrwood: &config.Wyrwood{Controller: "no address"}}
		}, "ssh://"},
	} {
		t.Run(name, func(t *testing.T) {
			// A socket's path is short.
			short, err := os.MkdirTemp("", "ws")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(short) })
			root, sockets := filepath.Join(short, "root"), filepath.Join(short, "sockets")
			if err := errors.Join(os.MkdirAll(filepath.Join(root, "alpha"), 0o755), os.Mkdir(sockets, 0o700)); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{WorkspaceRoot: root, WyrwoodDirectory: short, WorkspaceSocket: &config.WorkspaceSocket{Folder: sockets},
				TemplateService: config.TemplateService{HookRunnerSocket: filepath.Join(short, "hooks.sock")}}
			c.change(t, cfg)
			on, err := openHost(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer on.docker.Close()
			own, err := startAgent(t.Context(), cfg, on, controllertest.AgentData(t))
			if err == nil {
				own.close()
			}
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("the start came to %v, without %q", err, c.says)
			}
			for _, socket := range []string{filepath.Join(sockets, "alpha", devcontainer.WorkspaceSocketName), filepath.Join(short, "hooks.sock")} {
				if conn, err := net.Dial("unix", socket); err == nil {
					conn.Close()
					t.Errorf("%s still answers", socket)
				}
			}
		})
	}
}
