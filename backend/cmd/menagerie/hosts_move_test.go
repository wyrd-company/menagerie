//go:build pocketid && browser && image && acceptance

// ---
// relationships:
//   validates: [workspace-moves, moved-workspace-runs-on-two-hosts]
// ---

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"

	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

func (s *site) job(id string) (job jobs.Snapshot) {
	s.Helper()
	if err := json.Unmarshal([]byte(s.ask(http.MethodGet, "/api/jobs/"+id, "", http.StatusOK)), &job); err != nil {
		s.Fatal(err)
	}
	return job
}

// plan is what the API says of a move before it.
func (s *site) plan(name string, to rigHost) (refusals []string, body string) {
	s.Helper()
	body = s.ask(http.MethodPost, "/api/workspaces/"+name+"/move-plans", fmt.Sprintf(`{"host":%q}`, to.Name), http.StatusOK)
	var plan struct{ Refusals []struct{ Kind string } }
	if err := json.Unmarshal([]byte(body), &plan); err != nil {
		s.Fatal(err)
	}
	for _, r := range plan.Refusals {
		refusals = append(refusals, r.Kind)
	}
	return refusals, body
}

// moves begins a move. A scheduled commit can have the workspace, so it asks again while that is so.
func (s *site) moves(name string, to rigHost, volumes ...string) (id string) {
	s.Helper()
	header := http.Header{"Content-Type": {"application/json"}, "Sec-Fetch-Site": {"same-origin"}}
	chosen, _ := json.Marshal(append([]string{}, volumes...))
	within(s.T, 2*time.Minute, "the workspace "+name+" is free for its move", func() bool {
		got := fetch(s.T, s.browser, http.MethodPost, s.Site+"/api/jobs", strings.NewReader(fmt.Sprintf(`{"operation":"move","workspace":%q,"host":%q,"volumes":%s}`, name, to.Name, chosen)), header)
		if got.status == http.StatusConflict && strings.Contains(got.body, `"workspace-busy"`) {
			return false
		}
		if got.status != http.StatusAccepted {
			s.Fatalf("the move of %s: %d %s", name, got.status, got.body)
		}
		var snap jobs.Snapshot
		if err := json.Unmarshal([]byte(got.body), &snap); err != nil {
			s.Fatal(err)
		}
		id = snap.JobID
		return true
	})
	return id
}

func (s *site) phase(id, phase string) {
	s.Helper()
	within(s.T, endLimit, "the move is in "+phase, func() bool {
		job := s.job(id)
		if job.FinishedAt != nil {
			s.Fatalf("the move ended %s before %s: %+v", job.State, phase, job.Error)
		}
		return job.Phase == phase
	})
}

func (s *site) ends(id string, state jobs.State) jobs.Snapshot {
	s.Helper()
	within(s.T, endLimit, "the move ends", func() bool { return s.job(id).FinishedAt != nil })
	job := s.job(id)
	if job.State != state {
		s.Fatalf("the move ended %s, not %s: %+v", job.State, state, job.Error)
	}
	return job
}

// once looks all the time that no two hosts run the workspace, until the returned function is called.
func (s *site) once(name string) (stop func()) {
	ctx, end := context.WithCancel(context.Background())
	var done sync.WaitGroup
	done.Go(func() {
		looks := 0
		for ctx.Err() == nil {
			var on []string
			for _, h := range s.Hosts {
				list, err := s.engines[h.Name].ContainerList(ctx, container.ListOptions{Filters: labelFilter(filepath.Join(rigRoot, name))})
				if err == nil && len(list) > 0 {
					on = append(on, h.Name)
				}
			}
			if looks++; len(on) > 1 {
				s.Errorf("%s runs on %v", name, on)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		s.Logf("looked %d times whether %s runs twice", looks, name)
	})
	return func() { end(); done.Wait() }
}

// is waits until a host has the workspace, and checks that it runs there and nowhere else.
func (s *site) is(name string, on, not rigHost) (id string) {
	s.Helper()
	within(s.T, seenLimit, name+" is on "+on.Name, func() bool {
		enrolled, _ := s.hosts()
		return slices.Contains(enrolled[on.Name].Workspaces, name) && !slices.Contains(enrolled[not.Name].Workspaces, name) && len(enrolled[not.Name].NameTaken) == 0
	})
	id, state := s.container(on, name)
	if state != "running" {
		s.Errorf("the container of %s on %s is %q", name, on.Name, state)
	}
	if other, state := s.container(not, name); other != "" && state == "running" {
		s.Errorf("%s runs %s too", not.Name, name)
	}
	info, err := s.engines[on.Name].ContainerInspect(context.Background(), id)
	if err != nil {
		s.Fatal(err)
	}
	s.Logf("%s runs on %s with the restart policy %q", name, on.Name, info.HostConfig.RestartPolicy.Name)
	return id
}

// afresh creates a workspace, after deleting what a run that failed left of it.
func (s *site) afresh(h rigHost, name string) {
	s.Helper()
	if s.listed(name) != "" {
		s.runs("delete", name)
	}
	s.create(h, name)
}

// defines changes a text of a workspace's definition.
func (s *site) defines(h rigHost, name, was, is string) {
	s.Helper()
	path := h.here(filepath.Join(rigRoot, name, ".devcontainer/devcontainer.json"))
	raw, err := os.ReadFile(path)
	if err != nil {
		s.Fatal(err)
	}
	if strings.Count(string(raw), was) != 1 {
		s.Fatalf("the definition of %s does not have %q once: %s", name, was, raw)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), was, is, 1)), 0o644); err != nil {
		s.Fatal(err)
	}
}

// fills gives a workspace what its backup branch does not have.
func (s *site) fills(h rigHost, name string) {
	s.Helper()
	at := h.here(filepath.Join(rigRoot, name))
	clone := filepath.Join(at, "clones/café repository")
	// Before the files, so that no scheduled commit takes them.
	if err := errors.Join(os.MkdirAll(filepath.Join(at, ".git/info"), 0o755), os.WriteFile(filepath.Join(at, ".git/info/exclude"), []byte("/clones/\n/hold\n"), 0o644), os.MkdirAll(clone, 0o755)); err != nil {
		s.Fatal(err)
	}
	gitRun(s.T, clone, "init", "-q", "-b", "main")
	if err := errors.Join(
		os.WriteFile(filepath.Join(clone, "work.txt"), []byte("not committed anywhere\n"), 0o640),
		os.WriteFile(filepath.Join(at, "clones/of-root"), []byte("only root reads this\n"), 0o600),
		os.Link(filepath.Join(clone, "work.txt"), filepath.Join(at, "clones/linked")),
		os.Symlink("of-root", filepath.Join(at, "clones/symlink")),
		os.WriteFile(filepath.Join(at, "clones/big"), []byte(strings.Repeat("0123456789abcdef", 2<<20)), 0o644),
		os.Chown(filepath.Join(at, "clones/big"), 12345, 54321),
	); err != nil {
		s.Fatal(err)
	}
}

// holding lists what a folder holds, for a comparison of two.
func (s *site) holding(h rigHost, name string) map[string]string {
	s.Helper()
	root, out := h.here(filepath.Join(rigRoot, name)), map[string]string{}
	if err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		st := info.Sys().(*syscall.Stat_t)
		content := ""
		if info.Mode().IsRegular() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			content = fmt.Sprintf("%d %x", len(raw), raw[:min(len(raw), 64)])
		}
		out[rel] = fmt.Sprintf("%s %d:%d links=%d %d %s", info.Mode(), st.Uid, st.Gid, st.Nlink, info.ModTime().UnixNano(), content)
		if info.IsDir() {
			out[rel] = fmt.Sprintf("%s %d:%d", info.Mode(), st.Uid, st.Gid)
		}
		return nil
	}); err != nil {
		s.Fatal(err)
	}
	return out
}

func (s *site) equal(name string, a, b rigHost) {
	s.Helper()
	was, is := s.holding(a, name), s.holding(b, name)
	for path, want := range was {
		// The start on the new host writes these.
		if strings.HasPrefix(path, ".git") || path == "." || strings.HasPrefix(path, ".devcontainer") {
			continue
		}
		if got := is[path]; got != want {
			s.Errorf("%s has %s as %q, and %s as %q", b.Name, path, got, a.Name, want)
		}
	}
	s.Logf("compared %d entries of %s", len(was), name)
}

// copies are those that a host has, as the list of hosts says.
func (s *site) copies(h rigHost) (out []string) {
	s.Helper()
	var list struct {
		Hosts []struct {
			Name   string
			Copies []struct{ Workspace, State string }
		}
	}
	if err := json.Unmarshal([]byte(s.ask(http.MethodGet, "/api/hosts", "", http.StatusOK)), &list); err != nil {
		s.Fatal(err)
	}
	for _, host := range list.Hosts {
		for _, c := range host.Copies {
			if host.Name == h.Name {
				out = append(out, c.Workspace+" "+c.State)
			}
		}
	}
	slices.Sort(out)
	return out
}

func (s *site) hasCopies(h rigHost, want ...string) {
	s.Helper()
	within(s.T, seenLimit, fmt.Sprintf("%s has the copies %v", h.Name, want), func() bool { return slices.Equal(s.copies(h), want) })
}

func (s *site) removesCopy(h rigHost, name string) {
	s.Helper()
	body := s.ask(http.MethodPost, "/api/jobs", fmt.Sprintf(`{"operation":"remove-copy","workspace":%q,"host":%q}`, name, h.Name), http.StatusAccepted)
	var snap jobs.Snapshot
	if err := json.Unmarshal([]byte(body), &snap); err != nil {
		s.Fatal(err)
	}
	if ended := waitJob(s.T, s.browser, s.Site, snap.JobID); ended.State != jobs.Succeeded {
		s.Fatalf("the removal of the copy of %s on %s ended %s: %+v", name, h.Name, ended.State, ended.Error)
	}
	if _, err := os.Lstat(h.here(filepath.Join(rigRoot, name))); !os.IsNotExist(err) {
		s.Errorf("%s still has the copy of %s: %v", h.Name, name, err)
	}
}

func (s *site) releases(h rigHost, name string) {
	s.Helper()
	if err := os.Remove(h.here(filepath.Join(rigRoot, name, "hold"))); err != nil {
		s.Fatal(err)
	}
}

// watched runs a container that mounts the workspace root, as a collector of a host's logs does, and
// a volume. No move is refused for it.
func (s *site) watched(h rigHost, of, volume string) (stop func()) {
	s.Helper()
	ctx, docker := context.Background(), s.engines[h.Name]
	info, err := docker.ContainerInspect(ctx, of)
	if err != nil {
		s.Fatal(err)
	}
	made, err := docker.ContainerCreate(ctx, &container.Config{Image: info.Image, Entrypoint: []string{"sleep"}, Cmd: []string{"infinity"}},
		&container.HostConfig{Binds: []string{rigRoot + ":/host:ro", volume + ":/volume"}}, nil, nil, "")
	if err != nil {
		s.Fatal(err)
	}
	stop = sync.OnceFunc(func() {
		if err := docker.ContainerRemove(ctx, made.ID, container.RemoveOptions{Force: true}); err != nil {
			s.Error(err)
		}
	})
	s.Cleanup(stop)
	if err := docker.ContainerStart(ctx, made.ID, container.StartOptions{}); err != nil {
		s.Fatal(err)
	}
	return stop
}

// TestHostsMove moves a workspace with what no backup has of it to the other host and back, and
// looks all the while that it never runs on both.
func TestHostsMove(t *testing.T) {
	s := openRig(t)
	s.ready()
	first, second := s.Hosts[0], s.Hosts[1]
	const name = "traveller"
	s.afresh(first, name)
	s.fills(first, name)
	// Docker starts it by itself, and it has a volume.
	const volume = name + "-data"
	s.defines(first, name, `"mounts": [`, `"mounts": ["type=volume,source=`+volume+`,target=/data", `)
	s.defines(first, name, `"runArgs": [`, `"runArgs": ["--restart=unless-stopped", `)
	s.runs("rebuild", name)
	id := s.is(name, first, second)
	(&imageContainer{t: t, docker: s.engines[first.Name], id: id}).exec("root", "sh", "-c", "echo in the volume > /data/kept")
	unwatched := s.watched(first, id, volume)
	refusals, body := s.plan(name, second)
	if len(refusals) > 0 || !strings.Contains(body, `"name":"`+volume+`"`) {
		t.Fatalf("the plan is %s", body)
	}
	works := func(on, not rigHost) {
		t.Helper()
		id := s.is(name, on, not)
		if out, code := (&imageContainer{t: t, docker: s.engines[on.Name], id: id}).exec("", "cat", "/data/kept"); code != 0 || strings.TrimSpace(out) != "in the volume" {
			t.Errorf("the volume on %s has %q", on.Name, out)
		}
		if info, err := s.engines[on.Name].ContainerInspect(context.Background(), id); err != nil || info.HostConfig.RestartPolicy.Name != "unless-stopped" {
			t.Errorf("the container on %s has the restart policy %+v, %v", on.Name, info.HostConfig.RestartPolicy, err)
		}
	}
	stop := s.once(name)
	s.ends(s.moves(name, second, volume), jobs.Succeeded)
	works(second, first)
	s.equal(name, first, second)
	if info, err := s.engines[first.Name].ContainerList(context.Background(), container.ListOptions{}); err != nil || !slices.ContainsFunc(info, func(c container.Summary) bool {
		return slices.ContainsFunc(c.Mounts, func(m container.MountPoint) bool { return m.Source == rigRoot })
	}) {
		t.Errorf("the container that mounts the workspace root did not run through the move: %v", err)
	}
	unwatched()
	if id, _ := s.container(first, name); id != "" {
		t.Errorf("%s still has the container %s", first.Name, id)
	}
	if !s.bound(second, name) || s.bound(first, name) || !s.keyed(name) {
		t.Errorf("%s is bound on the new host: %t, on the old one: %t, and has a key: %t", name, s.bound(second, name), s.bound(first, name), s.keyed(name))
	}
	s.hasCopies(first, name+" old")
	s.hasCopies(second)
	s.writes(second, name, "note.txt", "written on the new host\n")
	within(t, commitLimit, "a change on the new host is backed up", func() bool {
		_, content := s.backedUp(name, "note.txt")
		return content == "written on the new host\n"
	})

	// Back onto the old copy: what was deleted since is gone, and what changed is there.
	if err := os.RemoveAll(second.here(filepath.Join(rigRoot, name, "clones/linked"))); err != nil {
		t.Fatal(err)
	}
	s.ends(s.moves(name, first, volume), jobs.Succeeded)
	works(first, second)
	s.equal(name, second, first)
	if _, err := os.Lstat(first.here(filepath.Join(rigRoot, name, "clones/linked"))); !os.IsNotExist(err) {
		t.Errorf("the old copy still has what was deleted: %v", err)
	}
	stop()
	s.hasCopies(first)
	s.hasCopies(second, name+" old")
	s.removesCopy(second, name)
	s.hasCopies(second)
	if _, err := s.engines[second.Name].VolumeInspect(context.Background(), volume); err == nil {
		t.Errorf("%s still has the volume of the copy", second.Name)
	}
	works(first, second)
	if !s.keyed(name) {
		t.Error("the removal of the copy took the workspace's key")
	}
	s.removes(first, name)
}

// TestHostsMoveGoesBack has moves fail and be cancelled. The workspace is then as it was, with the
// same container.
func TestHostsMoveGoesBack(t *testing.T) {
	s := openRig(t)
	s.ready()
	first, second := s.Hosts[0], s.Hosts[1]
	const name = "stayer"
	s.afresh(first, name)
	s.fills(first, name)
	container := s.is(name, first, second)
	stop := s.once(name)
	defer stop()
	same := func(what string) {
		t.Helper()
		if id := s.is(name, first, second); id != container {
			t.Errorf("after %s the container is %s, not %s", what, id, container)
		}
		if id, _ := s.container(second, name); id != "" {
			t.Errorf("after %s the other host has the container %s", what, id)
		}
		if s.bound(second, name) || !s.bound(first, name) || !s.keyed(name) {
			t.Errorf("after %s it is bound on the other host: %t, on its own: %t, and has a key: %t", what, s.bound(second, name), s.bound(first, name), s.keyed(name))
		}
	}

	// A command that fails on the new host.
	s.defines(first, name, "echo go on", "echo go on; exit 7")
	job := s.ends(s.moves(name, second), jobs.Failed)
	if job.Error == nil || job.Error.Kind != "initialize-command-failed" {
		t.Errorf("the move failed with %+v", job.Error)
	}
	same("a start that failed")
	s.defines(first, name, "echo go on; exit 7", "echo go on")
	s.hasCopies(second, name+" incomplete")

	// A start that does not end, and is cancelled.
	s.writes(first, name, "hold", "")
	id := s.moves(name, second)
	s.phase(id, "start")
	if _, state := s.container(first, name); state == "running" {
		t.Error("the workspace runs while it starts on the other host")
	}
	if got := s.ask(http.MethodPost, "/api/jobs", fmt.Sprintf(`{"operation":"start","workspace":%q}`, name), http.StatusConflict); !strings.Contains(got, "workspace-moving") {
		t.Errorf("a start during the move: %s", got)
	}
	s.ask(http.MethodPost, "/api/jobs/"+id+"/cancel", "", http.StatusAccepted)
	s.ends(id, jobs.Ended)
	same("a cancel")

	// The controller stops while the workspace starts, and the move goes on.
	id = s.moves(name, second)
	s.phase(id, "start")
	s.stopsController()()
	if job := s.job(id); job.FinishedAt != nil {
		t.Fatalf("the move ended with the controller: %+v", job)
	}

	// The new host is away while the move is undone: the workspace waits, until a manager says
	// that the host is off.
	restored := s.cuts(second)
	within(t, connectLimit, second.Name+" is away", func() bool { enrolled, _ := s.hosts(); return !enrolled[second.Name].Connected })
	s.ask(http.MethodPost, "/api/jobs/"+id+"/cancel", "", http.StatusAccepted)
	within(t, endLimit, "the undo waits for the new host", func() bool {
		job := s.job(id)
		return job.Phase == "undo" && job.Move != nil && job.Move.WaitingFor != nil && *job.Move.WaitingFor == "destination"
	})
	if _, state := s.container(first, name); state == "running" {
		t.Error("the workspace was started while the other host may run it")
	}
	s.ask(http.MethodPost, "/api/jobs/"+id+"/destination-off", "", http.StatusNoContent)
	s.ends(id, jobs.Ended)
	within(t, seenLimit, "the workspace runs again", func() bool { _, state := s.container(first, name); return state == "running" })
	restored()
	within(t, endLimit, "the new host has removed what it started", func() bool {
		id, _ := s.container(second, name)
		return id == "" && !s.bound(second, name)
	})
	same("an undo without the new host")
	s.releases(first, name)
	s.removesCopy(second, name)
	s.removes(first, name)
}
