//go:build docker

// What a delete removes, on a real Docker Engine.
package devcontainer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	dockerclient "github.com/docker/docker/client"

	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
)

// A file only root can remove, a repository, and a link out of the folder: the
// removal takes them all and leaves the link's target.
func TestRemoveFolderRemovesWhatTheServicesUserCannot(t *testing.T) {
	h := newHarness(t)
	folder := h.workspace("removed-space", map[string]string{
		".devcontainer/devcontainer.json": `{"image": "` + baseImage + `"}`,
		".git/HEAD":                       "ref: refs/heads/removed-space\n",
		"kept/file":                       "content\n",
		// The name a removal gives the repository, held by the workspace.
		".menagerie-removing": "the workspace's own\n",
	})
	outside := filepath.Join(h.root, "outside-file")
	if err := os.WriteFile(outside, []byte("stays\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(folder, "link")); err != nil {
		t.Fatal(err)
	}
	h.mustRun(h.rt.Start, folder)
	status := h.status(folder)
	var inside string
	for _, m := range h.inspect(status.ContainerID).Mounts {
		if m.Source == folder {
			inside = m.Destination
		}
	}
	if inside == "" {
		t.Fatal("the container does not mount the folder")
	}
	h.exec(status.ContainerID, "sh", "-c", "mkdir -p "+inside+"/kept/root && touch "+inside+"/kept/root/file && chown -R 0:0 "+inside+"/kept/root && chmod 700 "+inside+"/kept/root")

	var removeSocket []string
	emptied := 0
	rt := devcontainer.New(h.client, h.options(devcontainer.Options{RemoveWorkspaceSocket: func(f string) error {
		removeSocket = append(removeSocket, f)
		return nil
	}}))
	if err := rt.RemoveContainers(h.ctx, folder, &logProgress{t: t}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.ContainerInspect(h.ctx, status.ContainerID); !dockerclient.IsErrNotFound(err) {
		t.Fatalf("container stays: %v", err)
	}
	if err := rt.RemoveFolder(h.ctx, folder, &logProgress{t: t}, func() error { emptied++; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(folder); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("folder stays: %v", err)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "stays\n" {
		t.Errorf("link's target: %q %v", data, err)
	}
	if !slices.Equal(removeSocket, []string{folder}) {
		t.Errorf("socket removals %v", removeSocket)
	}
	if emptied != 1 {
		t.Errorf("emptied ran %d times", emptied)
	}
	// What is already gone is done.
	if err := rt.RemoveFolder(h.ctx, folder, &logProgress{t: t}, func() error { emptied++; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := rt.RemoveContainers(h.ctx, folder, &logProgress{t: t}); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveContainersTakesEveryServiceAndKeepsNamedVolumes(t *testing.T) {
	h := newHarness(t)
	folder := h.workspace("compose-removed", map[string]string{
		".devcontainer/compose.yml":       composeFile,
		".devcontainer/devcontainer.json": `{"dockerComposeFile": "compose.yml", "service": "app", "workspaceFolder": "/data"}`,
	})
	h.mustRun(h.rt.Start, folder)
	primary := h.status(folder).ContainerID
	project := h.inspect(primary).Config.Labels["com.docker.compose.project"]
	sidecar := h.service(project, "sidecar")
	var named string
	for _, m := range h.inspect(primary).Mounts {
		if m.Type == mount.TypeVolume {
			named = m.Name
		}
	}
	if err := h.rt.Stop(h.ctx, folder, &logProgress{t: t}); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.RemoveContainers(h.ctx, folder, &logProgress{t: t}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{primary, sidecar} {
		if _, err := h.client.ContainerInspect(h.ctx, id); !dockerclient.IsErrNotFound(err) {
			t.Errorf("container %s stays: %v", id, err)
		}
	}
	if _, err := h.client.VolumeInspect(h.ctx, named); err != nil {
		t.Errorf("named volume %q: %v", named, err)
	}
}

func TestNamedVolumesAreThoseOfTheWholeProjectWithoutItsAnonymousOnes(t *testing.T) {
	h := newHarness(t)
	folder := h.workspace("compose-volumes", map[string]string{
		".devcontainer/compose.yml": `services:
  app:
    image: ` + baseImage + `
    command: ["sleep", "infinity"]
    volumes: ["data:/data", "/scratch"]
  sidecar:
    image: ` + baseImage + `
    command: ["sleep", "infinity"]
    volumes: ["data:/data", "cache:/cache"]
volumes:
  cache: {}
  data: {}
`,
		".devcontainer/devcontainer.json": `{"dockerComposeFile": "compose.yml", "service": "app", "workspaceFolder": "/data"}`,
	})
	h.mustRun(h.rt.Start, folder)
	primary := h.inspect(h.status(folder).ContainerID)
	if !slices.ContainsFunc(primary.Mounts, func(m container.MountPoint) bool { return m.Destination == "/scratch" && m.Type == mount.TypeVolume }) {
		t.Fatalf("the container has no anonymous volume: %+v", primary.Mounts)
	}
	project := primary.Config.Labels["com.docker.compose.project"]
	want := []string{project + "_cache", project + "_data"}
	if got, err := h.rt.NamedVolumes(h.ctx, folder, &logProgress{t: t}); err != nil || !slices.Equal(got, want) {
		t.Errorf("named volumes %v, want %v: %v", got, want, err)
	}
	if err := h.rt.Stop(h.ctx, folder, &logProgress{t: t}); err != nil {
		t.Fatal(err)
	}
	if got, err := h.rt.NamedVolumes(h.ctx, folder, &logProgress{t: t}); err != nil || !slices.Equal(got, want) {
		t.Errorf("named volumes of the stopped project %v, want %v: %v", got, want, err)
	}
}

func TestDeleteWithAnExternalBindMount(t *testing.T) {
	for _, name := range []string{"read-only-root", "writable-subfolder"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			folder := h.workspace("mounted-space", map[string]string{
				"mounted/file": "contents\n",
			})
			source, options := "/", ",readonly"
			if name == "writable-subfolder" {
				source, options = filepath.Join(folder, "mounted"), ""
			}
			other := h.workspace("mounting-space", map[string]string{
				".devcontainer/devcontainer.json": `{"image": "` + baseImage + `", "mounts": ["type=bind,source=` + source + `,target=/elsewhere` + options + `"]}`,
			})
			h.mustRun(h.rt.Start, other)
			id := h.status(other).ContainerID
			var writers []string
			if name == "writable-subfolder" {
				writers = []string{id[:12]}
			}
			if got, err := h.rt.Mounting(h.ctx, folder); err != nil || !slices.Equal(got, writers) {
				t.Fatalf("mounting %v, want %v: %v", got, writers, err)
			}

			steps := provisioning.New(provisioning.Options{Runtime: provisioning.Adapt(h.rt), Data: controllertest.AgentData(t)}).For(assigned(filepath.Base(folder)))
			if err := steps.Delete(h.ctx, folder, &logProgress{t: t}, func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(folder); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("folder stays: %v", err)
			}
			if !h.inspect(id).State.Running {
				t.Errorf("container with the external mount stopped")
			}
		})
	}
}
