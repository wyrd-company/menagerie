//go:build pocketid && browser && image && acceptance

package main

// TestHostsRig holds a controller and the agents of two hosts open, for the scenarios in
// hosts_test.go (scripts/hosts-rig.sh). Each of the three runs from the built image, MENAGERIE_IMAGE,
// in a container of its own:
//
//   - the controller alone, on the Docker Engine of this runner, as an operator would run it on
//     a host without workspaces: its configuration and one volume, and nothing else
//   - an agent alone on the Engine of each peer (DIND_PEERS), with its own workspace root,
//     Wyrwood agent and Wyrwood binding. The first host has its name from controller.name, the
//     second from Docker Engine. All but the first reach the controller through a relay, a
//     container beside the controller, so that a scenario can cut the connection
//
// What they need runs beside the controller: Pocket ID with a manager, Wyrwood's controller,
// OpenBao, Xolotl, and an SSH Git host with a template and an empty backup repository, which
// Wyrwood's Transit key opens. Both hosts commit on a schedule.
//
// The fixture leaves the two agents waiting for a manager's approval, and writes what a scenario
// needs to MENAGERIE_RIG_INFO. A scenario is a test process of its own that reads it, so it can
// run again on a rig that stands. The fixture runs until it is ended, or its runner is removed.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	dockerclient "github.com/docker/docker/client"
	git "github.com/go-git/go-git/v5"

	"github.com/wyrd-company/menagerie/backend/internal/auth"
	"github.com/wyrd-company/menagerie/backend/internal/backup/backuptest"
)

const (
	// rigWork is the folder of each daemon that its containers and its runner have at one path,
	// and rigPeers where this runner has those of the hosts.
	rigWork  = "/menagerie-work"
	rigPeers = "/menagerie-peers"
	// rigRoot is the workspace root of each host.
	rigRoot = rigWork + "/workspaces"
	// rigCommits is the schedule of each agent's commits.
	rigCommits = 15 * time.Second
	// rigManager and rigOther sign in through Pocket ID. Only the first is a manager.
	rigManager, rigOther = "sample-manager", "sample-other"
)

// rig is what the fixture says of what it holds open.
type rig struct {
	// Site is the controller's origin, and Pocket the identity provider's.
	Site, Pocket string
	// PocketContainer, Controller and Relay are containers on the Engine of the runner. The
	// agents of all hosts but the first dial the controller through Relay.
	PocketContainer, Controller, Relay string
	// Template and BackupRepository are what a manager registers, with the credential Key, the
	// SSH key that both hosts offer. Backups is the folder of the backup repository.
	Template, BackupRepository, Key, Backups string
	// OpenBao has the keys that Xolotl issued.
	OpenBao, OpenBaoToken string
	Hosts                 []rigHost
}

// rigHost is a host with an agent alone.
type rigHost struct {
	Name string
	// Peer is the folder in which this runner has the host's work folder.
	Peer string
	// Agent is Menagerie's container on the host's Engine, and Wyrwood that of Wyrwood's agent.
	Agent, Wyrwood string
}

// here is where this runner has a path of the host's work folder.
func (h rigHost) here(path string) string {
	return filepath.Join(h.Peer, strings.TrimPrefix(path, rigWork))
}

// engine is the host's Docker Engine.
func (h rigHost) engine(t *testing.T) *dockerclient.Client {
	t.Helper()
	docker, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("unix://"+filepath.Join(h.Peer, "docker.sock")), dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { docker.Close() })
	return docker
}

// within waits until something is so, and fails the test with what did not happen in time.
func within(t *testing.T, limit time.Duration, what string, is func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); !is(); time.Sleep(250 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after %s this has not happened: %s", limit, what)
		}
	}
}

// ownAddress is this machine's address on the network that the hosts are on.
func ownAddress(t *testing.T) string {
	t.Helper()
	// A datagram socket sends nothing until it is written to.
	conn, err := net.Dial("udp", "192.0.2.1:9")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}

// copyImage gives another Engine an image of this one.
func copyImage(t *testing.T, from, to *dockerclient.Client, ref string) {
	t.Helper()
	ctx := context.Background()
	saved, err := from.ImageSave(ctx, []string{ref})
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Close()
	loaded, err := to.ImageLoad(ctx, saved)
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Body.Close()
	if out, err := io.ReadAll(loaded.Body); err != nil || !strings.Contains(string(out), ref) {
		t.Fatalf("loading %s: %v %s", ref, err, out)
	}
}

// hostsTemplate is the sample template with a declaration of a Wyrwood binding and a Xolotl key.
// Each start of its devcontainer waits while the file hold is in the workspace, so a scenario can
// stop anything while a job runs, and then proves the workspace's credentials.
func hostsTemplate(t *testing.T, dir string) {
	t.Helper()
	provisionedTemplate(t, dir, 1)
	path := filepath.Join(dir, "template/.devcontainer/devcontainer.json")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const feature = `  "features": {"ghcr.io/wyrd-company/devcontainers/t3code-server:latest": {}},` + "\n"
	light := strings.Replace(string(body), feature, `  "initializeCommand": "echo initialize; while [ -e hold ]; do sleep 0.2; done; echo go on",`+"\n", 1)
	if light == string(body) {
		t.Fatal("the provisioned template has no feature to leave out")
	}
	writeTo(t, dir, "template/.devcontainer/devcontainer.json", light)
}

func TestHostsRig(t *testing.T) {
	image, info := requireEnv(t, "MENAGERIE_IMAGE"), requireEnv(t, "MENAGERIE_RIG_INFO")
	port, pocketPort := envPort(t, "MENAGERIE_RIG_PORT"), envPort(t, "MENAGERIE_RIG_POCKETID_PORT")
	xolotl, names := requireEnv(t, "MENAGERIE_XOLOTL_IMAGE"), strings.Fields(requireEnv(t, "MENAGERIE_RIG_HOSTS"))
	at, ctx := ownAddress(t), context.Background()
	step := func(what string) { t.Logf("%s %s", time.Now().Format("15:04:05"), what) }

	step("Pocket ID, Wyrwood, OpenBao and Xolotl")
	p := startPocketIDAt(t, "0.0.0.0", pocketPort)
	w := startWyrwoodController(t, p, at)
	base := t.TempDir()
	openTo(t, base, os.TempDir())
	startXolotl(t, w, p, xolotl, base)
	saveWorkspacePolicies(t, w)
	if _, err := w.bao.Logical().Write("transit/keys/sample-git", map[string]any{"type": "ed25519"}); err != nil {
		t.Fatal(err)
	}
	gitKey := transitKey(t, w, "sample-git")

	step("the Git host")
	host := backuptest.NewAt(t, at)
	host.Authorize(gitKey)
	work := filepath.Join(base, "template-work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, work, "init", "-q", "-b", "main")
	hostsTemplate(t, work)
	gitRun(t, work, "add", "-A")
	gitRun(t, work, "commit", "-q", "-m", "v1")
	gitRun(t, work, "tag", "1.0.0")
	gitRun(t, host.Dir, "clone", "-q", "--bare", work, filepath.Join(host.Dir, "workspace-kit.git"))
	backups := filepath.Join(host.Dir, "backups.git")
	if _, err := git.PlainInit(backups, true); err != nil {
		t.Fatal(err)
	}
	knownHosts, err := os.ReadFile(host.KnownHosts)
	if err != nil {
		t.Fatal(err)
	}

	step("the controller alone")
	site := fmt.Sprintf("http://localhost:%d", port)
	group := p.admin(http.MethodPost, "/user-groups", map[string]any{"friendlyName": "Managers", "name": auth.ManagersGroup})
	other := p.admin(http.MethodPost, "/user-groups", map[string]any{"friendlyName": "Other", "name": "other"})
	p.user(rigManager, "Sample", "Manager", group["id"].(string))
	p.user(rigOther, "Sample", "Other", other["id"].(string))
	client := p.admin(http.MethodPost, "/clients", map[string]any{"name": "Menagerie", "callbackURLs": []string{site + auth.CallbackPath}, "isPublic": true, "pkceEnabled": true})
	agentsPort := freePort(t)
	writeTo(t, base, "controller.yml", fmt.Sprintf(`listen: 0.0.0.0:%d
agents:
  listen: "%s:%d"
oidc:
  issuer: %s
  client-id: %s
  redirect-url: %s
`, port, at, agentsPort, p.url, client["id"], site+auth.CallbackPath))
	c := runMenagerie(t, p.docker, image, "menagerie-controller", []string{fmt.Sprintf("MENAGERIE_HEALTH_URL=http://127.0.0.1:%d/healthz", port)},
		filepath.Join(base, "controller.yml")+":/etc/menagerie/config.yml:ro", "menagerie-controller-data:/var/lib/menagerie")
	c.site = site
	if err := p.docker.ContainerStart(ctx, c.id, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	c.waitReady(0)
	// The operator of a host copies the key from the controller's log.
	key := regexp.MustCompile(`the key that their configuration names is (SHA256:\S+)`).FindStringSubmatch(c.logs(time.Time{}))
	if key == nil {
		t.Fatalf("the controller's log has no host key:\n%s", c.logs(time.Time{}))
	}

	step("the relay to the controller")
	relayPort := freePort(t)
	relay := startRelay(t, p, fmt.Sprintf("nc -lk -s %s -p %d -e nc %[1]s %[3]d", at, relayPort, agentsPort))

	out := rig{Relay: relay, Site: site, Pocket: p.url, PocketContainer: p.id, Controller: c.id, Template: host.URL("workspace-kit.git"), BackupRepository: host.URL("backups.git"),
		Key: sshKeyCredential(gitKey), Backups: backups, OpenBao: w.baoAddr, OpenBaoToken: w.bao.Token()}
	for i, name := range names {
		step("the agent of " + name)
		h := rigHost{Name: name, Peer: filepath.Join(rigPeers, name)}
		docker := h.engine(t)
		copyImage(t, p.docker, docker, image)
		// The files of an operator there, at the paths that its containers have them at.
		writeTo(t, h.Peer, "etc/known_hosts", string(knownHosts))
		executable, err := os.ReadFile(w.bin)
		if err != nil {
			t.Fatal(err)
		}
		writeTo(t, h.Peer, "etc/wyrwood", string(executable))
		if err := os.Chmod(filepath.Join(h.Peer, "etc/wyrwood"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(h.here(rigRoot), 0o755); err != nil {
			t.Fatal(err)
		}
		chownTree(t, h.here(rigRoot))

		on := w.onHost(docker, name, rigWork+"/etc/wyrwood")
		h.Wyrwood = on.agent.id
		provisioned := approveOperatorKey(t, on, "operator-"+name, at)
		called, dials := "", relayPort
		if i == 0 {
			called, dials = "\n  name: "+name, agentsPort
		} else if given, err := docker.Info(ctx); err != nil || given.Name != name {
			t.Fatalf("Docker Engine calls the host %q, not %s: %v", given.Name, name, err)
		}
		writeTo(t, h.Peer, "etc/config.yml", fmt.Sprintf(`workspace-root: %s
wyrwood-directory: /run/wyrwood
controller:
  address: ssh://%s:%d
  host-key: %s%s
auto-commit:
  every: %ds
%s`, rigRoot, at, dials, key[1], called, int(rigCommits.Seconds()), provisioned.config))
		container := "menagerie-" + name
		agent := runMenagerie(t, docker, image, container, []string{"SSH_AUTH_SOCK=/run/wyrwood/ssh-agent.sock"},
			"/var/run/docker.sock:/var/run/docker.sock", rigRoot+":"+rigRoot, rigWork+"/etc/config.yml:/etc/menagerie/config.yml:ro",
			rigWork+"/etc/known_hosts:/etc/ssh/ssh_known_hosts:ro", wyrwoodConsumers+"/"+container+":/run/wyrwood", "menagerie-data:/var/lib/menagerie")
		h.Agent = agent.id
		on.savePolicy(container, `path "transit/keys/sample-git" { capabilities = ["read"] }
path "transit/sign/sample-git" { capabilities = ["update"] }
`+provisioned.policy, true, append([]string{"sample-git"}, provisioned.transitKeys...), "/run/wyrwood")
		on.bind(container, []string{container}, "1h", "8h", wyrwoodGID)
		within(t, time.Minute, "Wyrwood has a token for the agent of "+name, func() bool { return on.token(container) == "valid" })
		startContainer(t, docker, agent.id)
		out.Hosts = append(out.Hosts, h)
	}

	data, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	// It is there whole or not at all.
	if err := os.WriteFile(info+".new", data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(info+".new", info); err != nil {
		t.Fatal(err)
	}
	step("the rig stands")
	ended, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ended.Done()
}

// startRelay runs a command that relays connections, on the network of an Engine's host. It is its
// container's only process, so to kill the container closes each connection at once.
func startRelay(t *testing.T, p *pocketID, command string) (id string) {
	t.Helper()
	pull(t, p, wyrwoodAgentImage)
	created, err := p.docker.ContainerCreate(context.Background(), &container.Config{Image: wyrwoodAgentImage, Cmd: strings.Fields(command), Labels: map[string]string{"menagerie-test": "relay"}},
		&container.HostConfig{NetworkMode: "host"}, nil, nil, "rig-relay")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = p.docker.ContainerRemove(context.Background(), created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	})
	startContainer(t, p.docker, created.ID)
	return created.ID
}

// runMenagerie makes a container of the image on an Engine's host network, with these mounts and
// no others.
func runMenagerie(t *testing.T, docker *dockerclient.Client, image, name string, env []string, binds ...string) *imageContainer {
	t.Helper()
	created, err := docker.ContainerCreate(context.Background(), &container.Config{Image: image, Env: env, Labels: map[string]string{"menagerie-test": "image"}},
		&container.HostConfig{NetworkMode: "host", RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped}, Binds: binds}, nil, nil, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = docker.ContainerRemove(context.Background(), created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	})
	return &imageContainer{t: t, docker: docker, id: created.ID}
}

func startContainer(t *testing.T, docker *dockerclient.Client, id string) {
	t.Helper()
	if err := docker.ContainerStart(context.Background(), id, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
}
