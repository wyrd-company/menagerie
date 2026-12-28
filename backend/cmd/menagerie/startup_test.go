package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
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
	hosts, disconnect, err := connectAgent(ctx, "sample-host", controllerOptions(cfg, data, nil), of)
	if err != nil {
		t.Fatal(err)
	}
	defer disconnect()
	versions := &registry.Registry{Data: data, Hosts: hosts}
	stop := checkVersions(ctx, &config.Config{}, versions)
	defer stop()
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
}
