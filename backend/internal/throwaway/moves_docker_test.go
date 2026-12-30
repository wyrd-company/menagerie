//go:build docker

// ---
// relationships:
//   validates: workspace-moves
// ---

package throwaway_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/mount"
	dockerclient "github.com/docker/docker/client"

	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
)

// TestAMovesContainerHasOnlyItsMounts has no network, cannot write to what it only reads, and as
// root can set the attributes that only the host's root can.
func TestAMovesContainerHasOnlyItsMounts(t *testing.T) {
	client, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	read, written := t.TempDir(), t.TempDir()
	var out bytes.Buffer
	docker := throwaway.NewDocker(client, throwaway.DockerOptions{Root: read, User: throwaway.ServiceUser()})
	code, err := docker.Run(t.Context(), throwaway.Command{
		Kind: throwaway.KindMove, Image: runnerImage, User: "0:0", Dir: "/",
		Argv: []string{"sh", "-c", `
ls /sys/class/net | grep -v lo && echo network
touch /read/file 2>/dev/null && echo wrote
touch /written/file && chown 123:456 /written/file && echo owned
grep CapEff /proc/self/status`},
		Mounts: []mount.Mount{{Type: mount.TypeBind, Source: read, Target: "/read", ReadOnly: true}, {Type: mount.TypeBind, Source: written, Target: "/written"}},
		Stdout: &out, Stderr: &out,
	})
	if err != nil || code != 0 {
		t.Fatalf("code %d, %v: %s", code, err, out.String())
	}
	if text := out.String(); strings.Contains(text, "network") || strings.Contains(text, "wrote") || !strings.Contains(text, "owned") || !strings.Contains(text, "CapEff:\t00000000a82425fb") {
		t.Errorf("the container says %s", text)
	}
}
