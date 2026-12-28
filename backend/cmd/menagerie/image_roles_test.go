//go:build pocketid && image

package main

// TestImageRoles starts the built image again and again on one data folder, as a host whose
// configuration changes its roles: as whom Menagerie runs, whether it is healthy, and that a
// start that would lose something stops with nothing changed.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"

	"github.com/wyrd-company/menagerie/backend/internal/auth"
)

func TestImageRoles(t *testing.T) {
	ref, p, tmp := requireEnv(t, "MENAGERIE_IMAGE"), startPocketID(t), os.TempDir()
	base := t.TempDir()
	openTo(t, base, tmp)
	root, wyrwood := filepath.Join(base, "workspaces"), filepath.Join(base, "wyrwood")
	for _, folder := range []string{filepath.Join(root, "alpha"), wyrwood} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	chownTree(t, root)
	site := fmt.Sprintf("http://localhost:%d", freePort(t))
	managers := fmt.Sprintf("listen: %s\noidc:\n  issuer: %s\n  client-id: sample\n  redirect-url: %s\n", strings.TrimPrefix(site, "http://localhost"), p.url, site+auth.CallbackPath)
	workspaces := fmt.Sprintf("workspace-root: %s\nwyrwood-directory: %s\n", root, wyrwood)
	writeTo(t, base, "both.yml", managers+workspaces)
	writeTo(t, base, "controller.yml", managers)
	writeTo(t, base, "agent.yml", workspaces+"controller:\n  address: ssh://localhost:1\n  host-key: SHA256:"+strings.Repeat("a", 43)+"\n  name: sample-host\n")

	// starts starts the image with a configuration and a data folder, and stops it once it is
	// healthy, for which its log and its process say who it is.
	starts := func(t *testing.T, config, data, says string, uid int) {
		t.Helper()
		o := startWithData(t, p, ref, tmp, filepath.Join(base, config), data)
		for i := 0; ; i++ {
			if !o.inspect().State.Running {
				t.Fatalf("with %s it stopped:\n%s", config, o.logs(time.Time{}))
			}
			out, code := o.exec("", "env", "MENAGERIE_HEALTH_URL="+site+"/healthz", "menagerie-healthcheck")
			if code == 0 {
				break
			}
			if i == imageReadyAttempts {
				t.Fatalf("with %s it is not healthy: %s\n%s", config, out, o.logs(time.Time{}))
			}
			time.Sleep(imageReadyInterval)
		}
		if logs := o.logs(time.Time{}); !strings.Contains(logs, says) {
			t.Errorf("the log lacks %q:\n%s", says, logs)
		}
		// It is healthy only while each service of its roles answers.
		for _, silent := range map[string][]string{
			"both.yml":       {"MENAGERIE_HEALTH_URL=http://127.0.0.1:1/healthz", "MENAGERIE_TEMPLATE_SOCKET=/run/menagerie/absent.sock"},
			"controller.yml": {"MENAGERIE_HEALTH_URL=http://127.0.0.1:1/healthz"},
			"agent.yml":      {"MENAGERIE_HOOK_RUNNER_SOCKET=/run/menagerie/absent.sock", "MENAGERIE_TEMPLATE_SOCKET=/run/menagerie/absent.sock"},
		}[config] {
			if out, code := o.exec("", "env", "MENAGERIE_HEALTH_URL="+site+"/healthz", silent, "menagerie-healthcheck"); code == 0 {
				t.Errorf("with %s it is healthy with %s: %q", config, silent, out)
			}
		}
		status := o.mustExec("sh", "-c", "cat /proc/$(/command/s6-svstat -o pid /run/service/workspace-service)/status")
		if want := fmt.Sprintf("Uid:\t%d\t%[1]d\t%[1]d\t%[1]d\n", uid); !strings.Contains(status, want) {
			t.Errorf("%s does not run as uid %d:\n%s", config, uid, status)
		}
		// The Docker socket is mounted each time, and only an agent gets its group.
		group := o.mustExec("stat", "-L", "-c", "%g", "/var/run/docker.sock")
		has := strings.Contains(status, " "+group+" ") || strings.Contains(status, "\t"+group+" ")
		if want := config != "controller.yml"; has != want {
			t.Errorf("with %s it has the group %s of the Docker socket: %t\n%s", config, group, has, status)
		}
		up := o.mustExec("/command/s6-svstat", "-o", "up", "/run/service/template-service")
		if want := fmt.Sprint(config != "controller.yml"); up != want {
			t.Errorf("with %s the template service is up: %s", config, up)
		}
		if err := p.docker.ContainerStop(t.Context(), o.id, container.StopOptions{}); err != nil {
			t.Fatal(err)
		}
		if code := o.waitExit(); code != 0 {
			t.Errorf("with %s it stopped with %d", config, code)
		}
	}
	stops := func(t *testing.T, config, data string, says ...string) {
		t.Helper()
		o := startWithData(t, p, ref, tmp, filepath.Join(base, config), data)
		code := o.waitExit()
		logs := o.logs(time.Time{})
		for _, say := range says {
			if code == 0 || !strings.Contains(logs, say) {
				t.Errorf("with %s it stopped with %d, and the log lacks %q:\n%s", config, code, say, logs)
			}
		}
	}
	folder := func(t *testing.T, name string, owner int) string {
		t.Helper()
		path := filepath.Join(base, name)
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(path, owner, owner); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("one data folder in turn", func(t *testing.T) {
		data := folder(t, "data", 0)
		starts(t, "both.yml", data, "menagerie: services run as menagerie (uid 1000,", operatorUID)
		// The owner of what is there.
		starts(t, "controller.yml", data, "menagerie: the controller runs as menagerie (uid 1000, gid 1000), with no Docker socket, Wyrwood socket or template service", operatorUID)
		// It has something to hand over, which no controller here takes, and then it is its own again.
		starts(t, "agent.yml", data, "menagerie: this install had a controller of its own: ", operatorUID)
		starts(t, "both.yml", data, "menagerie: services run as menagerie (uid 1000,", operatorUID)
	})
	t.Run("an agent alone", func(t *testing.T) {
		starts(t, "agent.yml", folder(t, "agent", 0), "which a manager has to approve once for the host sample-host", operatorUID)
	})
	t.Run("a controller whose data folder is given to someone", func(t *testing.T) {
		starts(t, "controller.yml", folder(t, "given", 1234), "menagerie: the controller runs as menagerie (uid 1234, gid 1234)", 1234)
	})
	t.Run("a controller whose data folder has root's group", func(t *testing.T) {
		data := folder(t, "half-given", 0)
		if err := os.Chown(data, 1235, 0); err != nil {
			t.Fatal(err)
		}
		starts(t, "controller.yml", data, "menagerie: the controller runs as menagerie (uid 1235, gid 1235)", 1235)
	})
	t.Run("a controller with data of root", func(t *testing.T) {
		data := folder(t, "roots", 0)
		writeTo(t, data, "state/menagerie.db", "of root")
		stops(t, "controller.yml", data, "belongs to uid 0 and is not empty", "a controller that is no agent does not run as root. Give the data volume with all that is in it to uid 10001")
		if kept, err := os.ReadFile(filepath.Join(data, "state/menagerie.db")); err != nil || string(kept) != "of root" {
			t.Errorf("the database is %q, %v", kept, err)
		}
	})
}
