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
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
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

// startState gives alpha a registered template and an applied record for
// startCommit, as an earlier release left them.
func startState(t *testing.T) (*workspace.Root, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	record := `{"applications":[{"target":".","template":"` + startSource + `@1.0.0","source":"` + startSource + `","commit":"` + startCommit + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "alpha", applied.FileName), []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := workspace.NewRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	data, ctx := testData(t), context.Background()
	if _, err := data.Discover(ctx, []string{"alpha"}); err != nil {
		t.Fatal(err)
	}
	if _, err := data.RegisterTemplate(ctx, store.Template{ID: "kit", Name: "Kit", Address: startSource, Source: startSource,
		CurrentVersion: "1.0.0", CurrentTag: "1.0.0", CurrentCommit: startCommit},
		map[string]store.AppliedVersion{"alpha": {}}); err != nil {
		t.Fatal(err)
	}
	return root, data
}

// The first start of this release takes each workspace's applied version
// over from its applied record.
func TestAFirstStartImportsTheAppliedVersions(t *testing.T) {
	root, data := startState(t)
	ctx := context.Background()
	if err := prepareData(ctx, &config.Config{}, root, data, undeclared{}, provisioning.Records{Folder: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	applied, err := data.AppliedVersion(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if applied.Commit != startCommit {
		t.Fatalf("a first start did not import alpha's applied record: alpha's applied version is %+v, want commit %s", applied, startCommit)
	}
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
	root, data := startState(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{}
	hosts, disconnect, err := connectAgent(ctx, controllerOptions(cfg, data, nil), agent.Options{
		Host: func() agentprotocol.Host { return host(cfg, root) }, Jobs: jobs.NewManager(ctx, jobs.Options{}),
		HostRequests: agent.HostRequests{Templates: templatecheck.Checks{Templates: &listed{}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer disconnect()
	versions := &registry.Registry{Data: data, Hosts: hosts, Root: root}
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

// The first start of this release gives the configured repository to every
// workspace, a folder restored since an earlier release's first start, with
// no data yet, included; that folder also joins its template as the list
// would join it.
func TestAFirstStartGivesEveryWorkspaceTheConfiguredRepository(t *testing.T) {
	root, data := startState(t)
	ctx := context.Background()
	record := `{"applications":[{"target":".","template":"` + startSource + `@1.0.0","source":"` + startSource + `","commit":"` + startCommit + `"}]}`
	restored := filepath.Join(root.Path(), "restored")
	if err := os.Mkdir(restored, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(restored, applied.FileName), []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{WorkspaceRepository: "ssh://git@git.example.invalid/example-org/workspace-backups.git"}
	if err := importBackupRepository(ctx, cfg, root, data); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha", "restored"} {
		r, ok, err := data.WorkspaceBackupRepository(ctx, name)
		if err != nil || !ok || r.URL != cfg.WorkspaceRepository {
			t.Errorf("%s: %+v %v %v", name, r, ok, err)
		}
	}
	if id, err := data.WorkspaceTemplate(ctx, "restored"); err != nil || id != "kit" {
		t.Fatalf("the restored folder's template is %q, %v", id, err)
	}
}

// A later start lists no folders, so a workspace whose folder is away
// during it keeps its data, its backup repository included.
func TestALaterStartKeepsAnAbsentWorkspacesData(t *testing.T) {
	root, data := startState(t)
	ctx := context.Background()
	cfg := &config.Config{WorkspaceRepository: "ssh://git@git.example.invalid/example-org/workspace-backups.git"}
	if err := importBackupRepository(ctx, cfg, root, data); err != nil {
		t.Fatal(err)
	}
	alpha := filepath.Join(root.Path(), "alpha")
	if err := os.Rename(alpha, alpha+".away"); err != nil {
		t.Fatal(err)
	}
	if err := importBackupRepository(ctx, cfg, root, data); err != nil {
		t.Fatal(err)
	}
	if r, ok, err := data.WorkspaceBackupRepository(ctx, "alpha"); err != nil || !ok || r.URL != cfg.WorkspaceRepository {
		t.Fatalf("%+v %v %v", r, ok, err)
	}
}

// The first start keeps the data of a workspace whose folder is away
// during it, and gives it the configured repository with the rest.
func TestAFirstStartKeepsAnAbsentWorkspace(t *testing.T) {
	root, data := startState(t)
	ctx := context.Background()
	alpha := filepath.Join(root.Path(), "alpha")
	if err := os.Rename(alpha, filepath.Join(filepath.Dir(root.Path()), "alpha-away")); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{WorkspaceRepository: "ssh://git@git.example.invalid/example-org/workspace-backups.git"}
	if err := importBackupRepository(ctx, cfg, root, data); err != nil {
		t.Fatal(err)
	}
	if r, ok, err := data.WorkspaceBackupRepository(ctx, "alpha"); err != nil || !ok || r.URL != cfg.WorkspaceRepository {
		t.Fatalf("%+v %v %v", r, ok, err)
	}
}
