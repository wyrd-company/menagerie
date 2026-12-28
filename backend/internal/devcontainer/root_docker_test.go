//go:build docker

// What a workspace root that is away does to containers, on a real Docker Engine.
package devcontainer_test

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"

	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// rootAway puts an empty folder at the place of the harness's root until back is called.
func (h *harness) rootAway() (back func()) {
	h.t.Helper()
	away := h.root + ".away"
	if err := errors.Join(os.Rename(h.root, away), os.Mkdir(h.root, 0o755)); err != nil {
		h.t.Fatal(err)
	}
	done := false
	back = func() {
		if done {
			return
		}
		done = true
		// The folders that Docker made are root's, and empty.
		if err := os.Rename(h.root, h.root+".other"); err != nil {
			h.t.Error(err)
		}
		if err := os.Rename(away, h.root); err != nil {
			h.t.Error(err)
		}
	}
	h.t.Cleanup(back)
	return back
}

// openedRoot is the harness's root as a job holds it.
func (h *harness) openedRoot() *workspace.Opened {
	h.t.Helper()
	root, err := workspace.NewRoot(h.root)
	if err != nil {
		h.t.Fatal(err)
	}
	opened, err := root.Open()
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = opened.Close() })
	return opened
}

// Docker decides itself what it does with a bind source that is missing when it starts a
// container, as also at its own start for one with a restart policy: a mount is refused, and
// for a bind Docker makes the folder. So a folder of a workspace's name, and one named .git in
// it, can come into any root without anybody's doing. A regular file cannot, and the root of a
// host is known by one.
func TestDockerMakesFoldersAndNoFilesInARootThatIsNotThere(t *testing.T) {
	h := newHarness(t)
	folder := h.workspace("sample", map[string]string{".git/HEAD": "ref: refs/heads/main\n", "file": "content\n"})
	created := func(host *container.HostConfig) string {
		c, err := h.client.ContainerCreate(h.ctx, &container.Config{Image: baseImage, Cmd: []string{"sleep", "60"}, Labels: map[string]string{"menagerie.test.run": h.runID}}, host, nil, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	mounted := created(&container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeBind, Source: folder, Target: "/work"}}})
	bound := created(&container.HostConfig{Binds: []string{folder + ":/work", filepath.Join(folder, ".git") + ":/repository"}})
	known := workspace.Known{Identity: h.openedRoot().Identity(), Folders: []string{"sample"}}

	h.rootAway()
	if err := h.client.ContainerStart(h.ctx, mounted, container.StartOptions{}); err == nil || !strings.Contains(err.Error(), "bind source path does not exist") {
		t.Errorf("start with a mount: %v", err)
	}
	if _, err := os.Lstat(folder); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a mount made the folder: %v", err)
	}
	if err := h.client.ContainerStart(h.ctx, bound, container.StartOptions{}); err != nil {
		t.Fatalf("start with a bind: %v", err)
	}
	var made []string
	if err := filepath.WalkDir(h.root, func(path string, e os.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			t.Errorf("Docker made %s, which is no folder", path)
		}
		made = append(made, strings.TrimPrefix(path, h.root))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(made, []string{"", "/sample", "/sample/.git"}) {
		t.Errorf("Docker made %q", made)
	}
	if known.Is(h.openedRoot()) {
		t.Error("the root is taken for the host's")
	}
}

// awayProgress is the progress of a job whose root goes when a line of the console says so.
type awayProgress struct {
	logProgress
	opened *workspace.Opened
	at     string
	away   func()
}

func (p *awayProgress) Phase(string) error { return p.Here() }
func (p *awayProgress) Here() error        { return p.opened.AtItsPath() }
func (p *awayProgress) Log(prefix string) io.Writer {
	return writerFunc(func(b []byte) (int, error) {
		p.t.Logf("%s%s", prefix, strings.TrimRight(string(b), "\n"))
		if p.away != nil && strings.HasPrefix(string(b), p.at) {
			p.away()
			p.away = nil
		}
		return len(b), nil
	})
}

// The container of a start can have what was at the workspace's path when Docker mounted it,
// and keeps that for as long as it runs. So a start whose root went leaves none running,
// whether its commands succeed, or fail as they do in an empty folder.
func TestAStartWhoseRootWentStopsItsContainer(t *testing.T) {
	const goes = "the root goes now"
	forms := map[string]map[string]string{
		"single": {".devcontainer/devcontainer.json": `{"image": "` + baseImage + `", "overrideCommand": true, "postStartCommand": "echo ` + goes + `; test ! -e /fails"}`},
		"compose": {
			".devcontainer/devcontainer.json": `{"dockerComposeFile": "compose.yml", "service": "app", "workspaceFolder": "/work", "overrideCommand": true, "postStartCommand": "echo ` + goes + `; test ! -e /fails"}`,
			".devcontainer/compose.yml":       "services:\n  app:\n    image: " + baseImage + "\n    volumes: [\"..:/work\"]\n  sidecar:\n    image: " + baseImage + "\n    command: [sleep, \"600\"]\n",
		},
	}
	for form, files := range forms {
		for _, fails := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, its command fails %t", form, fails), func(t *testing.T) {
				h := newHarness(t)
				own := maps.Clone(files)
				if fails {
					own[".devcontainer/devcontainer.json"] = strings.Replace(own[".devcontainer/devcontainer.json"], "! -e /fails", "-e /fails", 1)
				}
				folder := h.workspace("sample", own)
				var back func()
				p := &awayProgress{logProgress: logProgress{t: t}, opened: h.openedRoot(), at: goes, away: func() { back = h.rootAway() }}
				err := h.rt.Start(h.ctx, folder, p)
				if back == nil {
					t.Fatal("the root did not go")
				}
				if !errors.As(err, new(*workspace.Unusable)) || !strings.HasPrefix(err.Error(), "the workspace root ") || !strings.Contains(err.Error(), "the container was stopped again") || strings.Contains(err.Error(), "before that, the start had failed: up: ") != fails {
					t.Errorf("the start ended with %v", err)
				}
				status := h.status(folder)
				if status.State != devcontainer.StateStopped {
					t.Errorf("the container is %s", status.State)
				}
				if project := h.inspect(status.ContainerID).Config.Labels["com.docker.compose.project"]; project != "" {
					if sidecar := h.service(project, "sidecar"); h.inspect(sidecar).State.Running {
						t.Error("the other service runs")
					}
				}
				back()
				err = h.rt.Start(h.ctx, folder, &logProgress{t: t})
				if fails != (err != nil) {
					t.Errorf("with the root back the start ended with %v", err)
				}
				if status := h.status(folder); status.State != devcontainer.StateRunning {
					t.Errorf("after the next start the container is %s", status.State)
				}
			})
		}
	}
}
