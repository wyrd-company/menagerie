//go:build docker

// ---
// relationships:
//   validates: workspace-moves
// ---

package devcontainer_test

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"

	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
)

// TestAHeldWorkspaceIsAsBeforeWhenItIsLetGo is of a single container and of a Compose project,
// each of whose services Docker would start by itself.
func TestAHeldWorkspaceIsAsBeforeWhenItIsLetGo(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"held-single": {".devcontainer/devcontainer.json": `{"image": "` + baseImage + `", "runArgs": ["--restart=unless-stopped"]}`},
		"held-compose": {
			".devcontainer/compose.yml":       strings.ReplaceAll(composeFile, "    volumes:\n      - data", "    restart: always\n    volumes:\n      - data"),
			".devcontainer/devcontainer.json": `{"dockerComposeFile": "compose.yml", "service": "app", "workspaceFolder": "/data"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			folder := h.workspace(name, files)
			p := &logProgress{t: t}
			h.mustRun(h.rt.Start, folder)
			before, err := h.rt.Containers(h.ctx, folder, p)
			if err != nil {
				t.Fatal(err)
			}
			if want := map[string]int{"held-single": 1, "held-compose": 2}[name]; len(before) != want {
				t.Fatalf("the workspace has %+v", before)
			}
			for _, c := range before {
				if !c.Running || c.Restart.IsNone() {
					t.Fatalf("before: %+v", c)
				}
			}
			if err := h.rt.SetRestart(h.ctx, before, true); err != nil {
				t.Fatal(err)
			}
			h.mustRun(h.rt.Stop, folder)
			held, err := h.rt.Containers(h.ctx, folder, p)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range held {
				if c.Running || !c.Restart.IsNone() {
					t.Errorf("held: %+v", c)
				}
			}
			if err := h.rt.SetRestart(h.ctx, before, false); err != nil {
				t.Fatal(err)
			}
			if all, err := h.rt.StartContainers(h.ctx, before, p); err != nil || !all {
				t.Fatalf("started all: %t, %v", all, err)
			}
			after, err := h.rt.Containers(h.ctx, folder, p)
			if err != nil || !slices.Equal(after, before) {
				t.Errorf("after: %+v, not %+v, %v", after, before, err)
			}
			if err := h.rt.RemoveContainers(h.ctx, folder, p); err != nil {
				t.Fatal(err)
			}
			if all, err := h.rt.StartContainers(h.ctx, before, p); err != nil || all {
				t.Errorf("containers that are gone were started: %t, %v", all, err)
			}
			if err := h.rt.SetRestart(h.ctx, before, true); err != nil {
				t.Errorf("containers that are gone: %v", err)
			}
		})
	}
}

// TestWhatAWorkspaceNeedsOfAHost reads a definition that names one of each, and who else uses it.
func TestWhatAWorkspaceNeedsOfAHost(t *testing.T) {
	h := newHarness(t)
	folder := h.workspace("needs", map[string]string{".devcontainer/devcontainer.json": `{
  "image": "` + baseImage + `",
  "mounts": ["type=volume,source=needs-mounted,target=/one", "type=bind,source=${localWorkspaceFolder}/inside,target=/two", {"type": "bind", "source": "/srv/shared", "target": "/three"}],
  "runArgs": ["--network", "needs-network", "-v", "needs-argument:/four", "-v", "/srv/labelled:/five:ro,z", "--volume=/srv/plain:/six"]
}`})
	p := &logProgress{t: t}
	needs, err := h.rt.Needs(h.ctx, folder, p)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(needs.Volumes, []string{"needs-argument", "needs-mounted"}) || !slices.Equal(needs.Networks, []string{"needs-network"}) ||
		!slices.Equal(needs.BindSources, []string{"/srv/labelled", "/srv/plain", "/srv/shared"}) || !slices.Equal(needs.Refused, []string{"/srv/labelled:/five:ro,z"}) {
		t.Errorf("the workspace needs %+v", needs)
	}
	compose := h.workspace("needs-compose", map[string]string{
		".devcontainer/compose.yml":       strings.Replace(composeFile, "  data: {}", "  data: {}\n  shared:\n    external: true\n    name: needs-shared\nnetworks:\n  out:\n    external: true\n    name: needs-out", 1),
		".devcontainer/devcontainer.json": `{"dockerComposeFile": "compose.yml", "service": "app", "workspaceFolder": "/data"}`,
	})
	if needs, err = h.rt.Needs(h.ctx, compose, p); err != nil || len(needs.Volumes) != 1 || !strings.HasSuffix(needs.Volumes[0], "_data") ||
		!slices.Equal(needs.ExternalVolumes, []string{"needs-shared"}) || !slices.Equal(needs.Networks, []string{"needs-out"}) {
		t.Errorf("the project needs %+v, %v", needs, err)
	}
	checked, _ := checkRuntime(h)
	sources, networks, err := checked.Missing(h.ctx, []string{h.root, "/srv/none"}, []string{"bridge", "needs-network"}, p)
	if err != nil || !slices.Equal(sources, []string{"/srv/none"}) || !slices.Equal(networks, []string{"needs-network"}) {
		t.Errorf("the host lacks %v and %v, %v", sources, networks, err)
	}
	volume := "moved-" + strings.ToLower(h.runID)
	if is, err := h.rt.Volume(h.ctx, volume); err != nil || is != nil {
		t.Fatalf("the volume is there: %+v, %v", is, err)
	}
	if err := h.rt.MakeVolume(h.ctx, volume, "needs"); err != nil {
		t.Fatal(err)
	}
	is, err := h.rt.Volume(h.ctx, volume)
	if err != nil || is == nil || is.Of != "needs" || is.Made == "" {
		t.Fatalf("the volume is %+v, %v", is, err)
	}
	created, err := h.client.ContainerCreate(h.ctx,
		&container.Config{Image: baseImage, Cmd: []string{"sleep", "infinity"}, Labels: map[string]string{"menagerie.test.run": h.runID}},
		&container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: volume, Target: "/mnt"}, {Type: mount.TypeBind, Source: h.root, Target: "/root-of-all"}}}, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if users, err := h.rt.VolumeUsers(h.ctx, folder, volume, p); err != nil || len(users) != 1 || users[0].Running {
		t.Errorf("the volume is used by %+v, %v", users, err)
	}
	if users, err := h.rt.FolderUsers(h.ctx, folder, p); err != nil || len(users) != 0 {
		t.Errorf("a stopped container uses the folder: %+v, %v", users, err)
	}
	if err := h.client.ContainerStart(h.ctx, created.ID, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	if users, err := h.rt.FolderUsers(h.ctx, folder, p); err != nil || len(users) != 1 || !users[0].Running {
		t.Errorf("the folder is used by %+v, %v", users, err)
	}
	if again, err := h.rt.Volume(h.ctx, volume); err != nil || again.Made != is.Made {
		t.Errorf("a volume in use is another one: %+v, not %+v, %v", again, is, err)
	}
	for _, made := range []string{is.Made, "another time"} {
		if why, err := h.rt.RemoveVolume(h.ctx, volume, made); err != nil || why == "" {
			t.Errorf("a volume in use, or another one, was removed: %q, %v", why, err)
		}
	}
	if err := h.client.ContainerRemove(h.ctx, created.ID, container.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if why, err := h.rt.RemoveVolume(h.ctx, volume, is.Made); err != nil || why != "" {
			t.Errorf("the volume stays: %q, %v", why, err)
		}
	}
}

// TestTheProjectOfAnotherWorkspaceIsLeftAlone is of two definitions that name one Compose project.
func TestTheProjectOfAnotherWorkspaceIsLeftAlone(t *testing.T) {
	h := newHarness(t)
	files := map[string]string{
		".devcontainer/compose.yml":       "name: shared-" + strings.ToLower(strings.NewReplacer("/", "-", "_", "-").Replace(h.runID)) + "\n" + composeFile,
		".devcontainer/devcontainer.json": `{"dockerComposeFile": "compose.yml", "service": "app", "workspaceFolder": "/data"}`,
	}
	runs, moved := h.workspace("runs", files), h.workspace("moved", files)
	h.mustRun(h.rt.Start, runs)
	p := &logProgress{t: t}
	if own, err := h.rt.Containers(h.ctx, moved, p); err != nil || len(own) != 0 {
		t.Errorf("the containers of another workspace are taken for its own: %+v, %v", own, err)
	}
	if err := errors.Join(h.rt.Stop(h.ctx, moved, p), h.rt.RemoveContainers(h.ctx, moved, p)); err != nil {
		t.Fatal(err)
	}
	if own, err := h.rt.Containers(h.ctx, runs, p); err != nil || len(own) != 2 || !own[0].Running || !own[1].Running {
		t.Errorf("the other workspace has %+v, %v", own, err)
	}
}

// TestATestBuildLeavesNothingRunning builds, runs nothing of the definition, and leaves no image.
func TestATestBuildLeavesNothingRunning(t *testing.T) {
	h := newHarness(t)
	folder := h.workspace(".menagerie-move-build", map[string]string{
		".devcontainer/devcontainer.json": `{"build": {"dockerfile": "Dockerfile"}, "initializeCommand": "echo run >> init-count", "privileged": true}`,
		".devcontainer/Dockerfile":        "FROM " + baseImage + "\nRUN echo built > /built\n",
	})
	h.mustRun(h.rt.BuildImage, folder)
	if s := h.status(folder); s.State != devcontainer.StateNoContainer {
		t.Errorf("the test build left a container: %+v", s)
	}
	if _, err := os.Stat(folder + "/init-count"); err == nil {
		t.Error("initializeCommand ran")
	}
	if _, err := h.client.ImageInspect(h.ctx, devcontainer.ImageName(folder)); err == nil {
		t.Error("the test build left its image")
	}
	h.write(folder, map[string]string{".devcontainer/Dockerfile": "FROM " + baseImage + "\nCOPY ignored /ignored\n"})
	if err := h.rt.BuildImage(h.ctx, folder, &logProgress{t: t}); err == nil {
		t.Error("a build that needs a file that is not there succeeded")
	}
}
