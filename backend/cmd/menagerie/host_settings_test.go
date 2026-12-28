//go:build pocketid && browser && image && acceptance

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"

	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

func TestHostsSettings(t *testing.T) {
	s := openRig(t)
	s.ready()
	readSettings := func() store.PolicySettings {
		var policies struct{ Settings store.PolicySettings }
		if err := json.Unmarshal([]byte(s.ask(http.MethodGet, "/api/policies", "", http.StatusOK)), &policies); err != nil {
			t.Fatal(err)
		}
		return policies.Settings
	}
	save := func(settings store.PolicySettings) {
		raw, err := json.Marshal(settings)
		if err != nil {
			t.Fatal(err)
		}
		s.ask(http.MethodPut, "/api/policies/settings", string(raw), http.StatusOK)
	}
	before := readSettings()
	next := before
	next.Required = append(slices.Clone(before.Required), provisionedPolicy)
	save(next)

	type row struct {
		Name, State string
		Policies    []string
		Host        struct {
			Name       string
			Connected  bool
			ReportedAt time.Time
		}
	}
	readWorkspace := func(name string) row {
		var list struct{ Workspaces []row }
		if err := json.Unmarshal([]byte(s.ask(http.MethodGet, "/api/workspaces", "", http.StatusOK)), &list); err != nil {
			t.Fatal(err)
		}
		for _, w := range list.Workspaces {
			if w.Name == name {
				return w
			}
		}
		return row{}
	}
	nameOf := func(h rigHost) string { return "settings-" + h.Name }
	for _, h := range s.Hosts {
		name := nameOf(h)
		request := fmt.Sprintf(`{"operation":"create","workspace":%q,"templateId":"workspace-kit","host":%q}`, name, h.Name)
		snap := runInterview(t, s.browser, s.Site, request, map[string]any{"label": "Shared settings", "size": "small", "verbose": false, "tags": []string{"alpha"}})
		if snap.State != jobs.Succeeded {
			t.Fatalf("the create of %s ended %+v", name, snap)
		}
		s.shows(name, "running")
		workspace := readWorkspace(name)
		if workspace.Host.Name != h.Name || !workspace.Host.Connected || workspace.Host.ReportedAt.IsZero() ||
			!slices.Contains(workspace.Policies, provisionedPolicy) || !s.bound(h, name) {
			t.Fatalf("the registered template and required policy on %s produced %+v", h.Name, workspace)
		}
		if _, contents := s.backedUp(name, "result.txt"); !strings.Contains(contents, "Shared settings") {
			t.Fatalf("the shared repository's branch for %s has %q", name, contents)
		}
	}

	away, ready := s.Hosts[0], s.Hosts[1]
	name := nameOf(away)
	latest := readWorkspace(name)
	engine := s.engines[away.Name]
	if err := engine.ContainerStop(context.Background(), away.Agent, container.StopOptions{}); err != nil {
		t.Fatal(err)
	}
	restart := func() {
		startContainer(t, engine, away.Agent)
		s.connected(away)
	}
	t.Cleanup(func() {
		if !s.agent(away).inspect().State.Running {
			restart()
		}
	})
	within(t, seenLimit, "the disconnected host's workspace is listed offline", func() bool {
		workspace := readWorkspace(name)
		return workspace.Name == name && !workspace.Host.Connected
	})
	stale := readWorkspace(name)
	if stale.State != latest.State || stale.Host.Name != away.Name || stale.Host.ReportedAt.Before(latest.Host.ReportedAt) {
		t.Fatalf("workspace last reported as %+v, now %+v", latest, stale)
	}
	for _, request := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/jobs", fmt.Sprintf(`{"operation":"stop","workspace":%q}`, name)},
		{http.MethodPut, "/api/workspaces/" + name + "/policies", `{"policies":[],"revision":1}`},
	} {
		if got := s.ask(request.method, request.path, request.body, http.StatusServiceUnavailable); !strings.Contains(got, `"kind":"host-offline"`) {
			t.Fatalf("%s %s: %s", request.method, request.path, got)
		}
	}
	duplicate := fmt.Sprintf(`{"operation":"create","workspace":%q,"templateId":"workspace-kit","host":%q}`, name, ready.Name)
	if got := s.ask(http.MethodPost, "/api/jobs", duplicate, http.StatusConflict); !strings.Contains(got, `"kind":"workspace-exists"`) {
		t.Fatalf("a name held by an offline host: %s", got)
	}
	s.runs("stop", nameOf(ready))
	s.shows(nameOf(ready), "stopped")
	if still := readWorkspace(name); !still.Host.ReportedAt.Equal(stale.Host.ReportedAt) || still.State != stale.State {
		t.Fatalf("offline report changed while the other host worked: %+v to %+v", stale, still)
	}
	restart()
	for _, h := range s.Hosts {
		s.removes(h, nameOf(h))
	}
	before.Revision = readSettings().Revision
	save(before)
}
