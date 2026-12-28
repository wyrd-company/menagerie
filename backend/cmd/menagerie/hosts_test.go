//go:build pocketid && browser && image && acceptance

package main

// The scenarios of a controller and the agents of two hosts, on the rig that TestHostsRig holds
// open (scripts/hosts-rig.sh). Each is a test that finds the rig by MENAGERIE_RIG_INFO, works as
// a manager through the workspace API, and looks at what came of it where that is: on each
// host's Docker Engine and in its folders, at Wyrwood's agent there, in OpenBao for Xolotl's
// keys, and in the backup repository. A scenario leaves both hosts approved and connected, and
// removes the workspaces it made, so any of them can run again and in any order.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	dockerclient "github.com/docker/docker/client"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	openbao "github.com/openbao/openbao/api/v2"

	"github.com/wyrd-company/menagerie/backend/internal/commits"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

const (
	// connectLimit is how long an agent may take to be back: it dials at least once a minute.
	connectLimit = 90 * time.Second
	// commitLimit is how long a change may take to be in the backup repository.
	commitLimit = 4 * rigCommits
	// seenLimit is how long the list of workspaces may take to show what happened on a host.
	seenLimit = 30 * time.Second
	// endLimit is how long the end of a job may take. It is far more than any takes, also on a
	// slow machine, so only a job whose end never comes reaches it.
	endLimit = 4 * time.Minute
)

// site is the rig, as a manager uses it.
type site struct {
	*testing.T
	rig
	browser *http.Client
	// docker is the Engine with the controller, and engines are those of the hosts.
	docker  *dockerclient.Client
	engines map[string]*dockerclient.Client
	bao     *openbao.Client
}

// openRig finds the rig that stands and signs a manager in.
func openRig(t *testing.T) *site {
	t.Helper()
	data, err := os.ReadFile(requireEnv(t, "MENAGERIE_RIG_INFO"))
	if err != nil {
		t.Fatalf("no rig stands: %v", err)
	}
	s := &site{T: t, engines: map[string]*dockerclient.Client{}}
	if err := json.Unmarshal(data, &s.rig); err != nil {
		t.Fatal(err)
	}
	if s.docker, err = dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.docker.Close() })
	for _, h := range s.Hosts {
		s.engines[h.Name] = h.engine(t)
	}
	config := openbao.DefaultConfig()
	config.Address = s.OpenBao
	if s.bao, err = openbao.NewClient(config); err != nil {
		t.Fatal(err)
	}
	s.bao.SetToken(s.OpenBaoToken)
	since := time.Now()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		t.Logf("the controller's log since the scenario began:\n%s", s.controller().logs(since))
		for _, h := range s.Hosts {
			t.Logf("the log of the agent of %s since the scenario began:\n%s", h.Name, s.agent(h).logs(since))
		}
	})
	s.signIn()
	return s
}

// at is the rig in a part of a test.
func (s *site) at(t *testing.T) *site {
	of := *s
	of.T = t
	return &of
}

func (s *site) signIn() {
	s.Helper()
	p := &pocketID{t: s.T, docker: s.docker, id: s.PocketContainer, url: s.Pocket}
	s.browser = signInBrowser()
	if got, _ := p.signIn(s.T, s.browser, rigManager, s.Site+"/"); got.status != http.StatusOK {
		s.Fatalf("the manager's sign-in answered %d at %s: %.300q", got.status, got.url, got.body)
	}
}

func (s *site) controller() *imageContainer {
	return &imageContainer{t: s.T, docker: s.docker, id: s.Controller, site: s.Site}
}

func (s *site) agent(h rigHost) *imageContainer {
	return &imageContainer{t: s.T, docker: s.engines[h.Name], id: h.Agent}
}

// ask makes a request as the manager, which has to answer with the status.
func (s *site) ask(method, path, body string, status int) string {
	s.Helper()
	header := http.Header{"Content-Type": {"application/json"}, "Sec-Fetch-Site": {"same-origin"}}
	got := fetch(s.T, s.browser, method, s.Site+path, strings.NewReader(body), header)
	if got.status != status {
		s.Fatalf("%s %s %s: %d %s, not %d", method, path, body, got.status, got.body, status)
	}
	return got.body
}

// enrolledHost and pendingKey are what the list of hosts says of each.
type enrolledHost struct {
	Name, Fingerprint, MenagerieVersion, Architecture string
	Connected, UpdateNeeded                           bool
	FreeBytes                                         int64
	Workspaces, NameTaken                             []string
	Credentials                                       *struct{ SSHKeys []struct{ PublicKey string } }
}

type pendingKey struct{ Name, Fingerprint, Address string }

func (s *site) hosts() (enrolled map[string]enrolledHost, pending map[string]pendingKey) {
	s.Helper()
	var list struct {
		Hosts   []enrolledHost
		Pending []pendingKey
	}
	if err := json.Unmarshal([]byte(s.ask(http.MethodGet, "/api/hosts", "", http.StatusOK)), &list); err != nil {
		s.Fatal(err)
	}
	enrolled, pending = map[string]enrolledHost{}, map[string]pendingKey{}
	for _, h := range list.Hosts {
		enrolled[h.Name] = h
	}
	for _, p := range list.Pending {
		pending[p.Name] = p
	}
	return enrolled, pending
}

// approve approves the key with which a host's agent waits, once the agent's log has it too.
func (s *site) approve(h rigHost) {
	s.Helper()
	within(s.T, connectLimit, "the agent of "+h.Name+" waits for an approval", func() bool { _, pending := s.hosts(); return pending[h.Name].Name != "" })
	_, pending := s.hosts()
	key := pending[h.Name]
	line := regexp.MustCompile(`this host (?:has|made) the key (SHA256:\S+), which a manager has to approve once for the host ` + h.Name + `\b`).FindStringSubmatch(s.agent(h).logs(time.Time{}))
	if line == nil || line[1] != key.Fingerprint {
		s.Fatalf("the controller shows the key %s for %s, and the agent's log says %q", key.Fingerprint, h.Name, line)
	}
	s.Logf("the agent's log on %s: %s", h.Name, line[0])
	s.Logf("GET /api/hosts, pending: %+v", key)
	body, _ := json.Marshal(map[string]string{"fingerprint": key.Fingerprint})
	// A manager whose first answer was lost sends it again.
	for range 2 {
		s.ask(http.MethodPost, "/api/hosts/"+h.Name+"/approvals", string(body), http.StatusNoContent)
	}
	s.Logf("POST /api/hosts/%s/approvals %s: 204", h.Name, body)
}

// connected waits until a host has a session.
func (s *site) connected(h rigHost) {
	s.Helper()
	within(s.T, connectLimit, "the agent of "+h.Name+" is connected", func() bool { enrolled, _ := s.hosts(); return enrolled[h.Name].Connected })
}

// ready has both hosts approved and connected, and the template and the backup repository
// registered, each once for both.
func (s *site) ready() {
	s.Helper()
	for _, h := range s.Hosts {
		if enrolled, _ := s.hosts(); enrolled[h.Name].Name == "" {
			s.approve(h)
		}
	}
	for _, h := range s.Hosts {
		s.connected(h)
	}
	s.registers()
}

func (s *site) registers() {
	s.Helper()
	if !strings.Contains(s.ask(http.MethodGet, "/api/templates", "", http.StatusOK), `"workspace-kit"`) {
		registerTemplate(s.T, s.browser, s.Site, "Workspace kit", s.Template, s.Key)
	}
	if !strings.Contains(s.ask(http.MethodGet, "/api/backup-repositories", "", http.StatusOK), `"Backups"`) {
		s.ask(http.MethodPost, "/api/backup-repositories", fmt.Sprintf(`{"name":"Backups","url":%q,"credential":%s}`, s.BackupRepository, s.Key), http.StatusCreated)
	}
}

// create has a workspace created on a host.
func (s *site) create(h rigHost, name string) {
	s.Helper()
	snap := runInterview(s.T, s.browser, s.Site, fmt.Sprintf(`{"operation":"create","workspace":%q,"templateId":"workspace-kit","host":%q,"policies":[%q]}`, name, h.Name, provisionedPolicy),
		map[string]any{"label": "On " + h.Name, "size": "small", "verbose": false, "tags": []string{"alpha"}})
	if snap.State != jobs.Succeeded {
		s.Fatalf("the create of %s on %s ended %s: %+v", name, h.Name, snap.State, snap.Error)
	}
}

// runs runs a job on a workspace. A scheduled commit can have the workspace, so it asks again
// while that is so.
func (s *site) runs(operation, name string) {
	s.Helper()
	if snap := waitJob(s.T, s.browser, s.Site, s.begins(operation, name)); snap.State != jobs.Succeeded {
		s.Fatalf("the %s of %s ended %s: %+v", operation, name, snap.State, snap.Error)
	}
}

// begins starts a job and returns its ID.
func (s *site) begins(operation, name string) string {
	s.Helper()
	header := http.Header{"Content-Type": {"application/json"}, "Sec-Fetch-Site": {"same-origin"}}
	var snap jobs.Snapshot
	within(s.T, time.Minute, "the workspace "+name+" is free for its "+operation, func() bool {
		got := fetch(s.T, s.browser, http.MethodPost, s.Site+"/api/jobs", strings.NewReader(fmt.Sprintf(`{"operation":%q,"workspace":%q}`, operation, name)), header)
		if got.status == http.StatusConflict && strings.Contains(got.body, `"workspace-busy"`) {
			return false
		}
		if got.status != http.StatusAccepted {
			s.Fatalf("the %s of %s: %d %s", operation, name, got.status, got.body)
		}
		if err := json.Unmarshal([]byte(got.body), &snap); err != nil {
			s.Fatal(err)
		}
		return true
	})
	return snap.JobID
}

// container is a workspace's container on a host, "" for none.
func (s *site) container(h rigHost, name string) (id, state string) {
	s.Helper()
	list, err := s.engines[h.Name].ContainerList(context.Background(), container.ListOptions{All: true, Filters: labelFilter(filepath.Join(rigRoot, name))})
	if err != nil || len(list) > 1 {
		s.Fatalf("the containers of %s on %s are %+v, %v", name, h.Name, list, err)
	}
	if len(list) == 0 {
		return "", ""
	}
	return list[0].ID, list[0].State
}

// listed is the state in which the list of workspaces has one, "" for one it does not have.
func (s *site) listed(name string) string {
	s.Helper()
	var list struct {
		Workspaces []struct{ Name, State string }
	}
	if err := json.Unmarshal([]byte(s.ask(http.MethodGet, "/api/workspaces", "", http.StatusOK)), &list); err != nil {
		s.Fatal(err)
	}
	for _, w := range list.Workspaces {
		if w.Name == name {
			return w.State
		}
	}
	return ""
}

func (s *site) shows(name, state string) {
	s.Helper()
	within(s.T, seenLimit, fmt.Sprintf("the list has the workspace %s as %q", name, state), func() bool { return s.listed(name) == state })
}

// bound says whether Wyrwood's agent on a host has a token for the container of a workspace.
func (s *site) bound(h rigHost, name string) bool {
	s.Helper()
	wyrwood := &imageContainer{t: s.T, docker: s.engines[h.Name], id: h.Wyrwood}
	out, _ := wyrwood.exec("", "wyrwood", "agent", "containers", "--output", "json")
	var list struct {
		Containers []struct{ Name, Token string }
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		s.Fatalf("Wyrwood's containers on %s: %v: %s", h.Name, err, out)
	}
	for _, c := range list.Containers {
		if c.Name == "devcontainer-"+name {
			return c.Token == "valid"
		}
	}
	return false
}

// keyed says whether a workspace has a key of Xolotl. Of one that was revoked Xolotl keeps that it
// was, without the key.
func (s *site) keyed(name string) bool {
	s.Helper()
	secret, err := s.bao.KVv2("kv").Get(context.Background(), "xolotl/keys/"+provisionedKeyPolicy+"/"+name)
	if errors.Is(err, openbao.ErrSecretNotFound) {
		return false
	}
	if err != nil {
		s.Fatal(err)
	}
	key, _ := secret.Data["api_key"].(string)
	return key != ""
}

// backedUp is the message and a file of the newest backup of a workspace, "" for none.
func (s *site) backedUp(name, file string) (message, content string) {
	s.Helper()
	repository, err := git.PlainOpen(s.Backups)
	if err != nil {
		s.Fatal(err)
	}
	ref, err := repository.Reference(plumbing.NewBranchReferenceName(name), false)
	if err != nil {
		return "", ""
	}
	commit, err := repository.CommitObject(ref.Hash())
	if err != nil {
		s.Fatal(err)
	}
	if f, err := commit.File(file); err == nil {
		content, _ = f.Contents()
	}
	return commit.Message, content
}

// writes writes a file into a workspace on its host, as the operator there.
func (s *site) writes(h rigHost, name, file, content string) {
	s.Helper()
	path := h.here(filepath.Join(rigRoot, name, file))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		s.Fatal(err)
	}
	if err := os.Chown(path, operatorUID, operatorGID); err != nil {
		s.Fatal(err)
	}
}

// removes deletes a workspace, and checks that its host has nothing of it any more.
func (s *site) removes(h rigHost, name string) {
	s.Helper()
	s.runs("delete", name)
	if id, _ := s.container(h, name); id != "" {
		s.Errorf("%s still has the container %s of %s", h.Name, id, name)
	}
	if _, err := os.Lstat(h.here(filepath.Join(rigRoot, name))); !os.IsNotExist(err) {
		s.Errorf("%s still has the folder of %s: %v", h.Name, name, err)
	}
	if s.bound(h, name) || s.keyed(name) {
		s.Errorf("%s is still bound (%t) or has a key (%t)", name, s.bound(h, name), s.keyed(name))
	}
	s.shows(name, "")
}

// eachHost runs a part of a scenario for every host at the same time, each with a workspace
// that is named after its host.
func (s *site) eachHost(what string, does func(s *site, h rigHost, name string)) {
	s.Helper()
	s.Run(what, func(t *testing.T) {
		for _, h := range s.Hosts {
			t.Run(h.Name, func(t *testing.T) {
				t.Parallel()
				does(s.at(t), h, "on-"+h.Name)
			})
		}
	})
	if s.Failed() {
		s.FailNow()
	}
}

// TestHostsApprove has a manager approve the agents of both hosts by the fingerprints in their
// logs, and looks at what each process is from inside its container.
func TestHostsApprove(t *testing.T) {
	s := openRig(t)
	for _, h := range s.Hosts {
		if enrolled, _ := s.hosts(); enrolled[h.Name].Name != "" {
			// A scenario ran before on this rig: the host is enrolled anew.
			s.ask(http.MethodDelete, "/api/hosts/"+h.Name, "", http.StatusNoContent)
		}
	}
	if enrolled, _ := s.hosts(); len(enrolled) != 0 {
		t.Fatalf("before an approval the hosts are %+v", enrolled)
	}
	if got := s.ask(http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"early","templateId":"workspace-kit"}`, http.StatusBadRequest); !strings.Contains(got, "no host is approved yet") {
		t.Errorf("a create without a host: %s", got)
	}
	for _, h := range s.Hosts {
		s.approve(h)
	}
	for _, h := range s.Hosts {
		s.connected(h)
	}
	built := s.controller().inspect().Config.Labels["org.opencontainers.image.version"]
	for _, h := range s.Hosts {
		var is enrolledHost
		within(t, time.Minute, h.Name+" has said which keys it offers", func() bool { enrolled, _ := s.hosts(); is = enrolled[h.Name]; return is.Credentials != nil })
		if is.MenagerieVersion != built || built == "" || is.Architecture == "" || is.FreeBytes <= 0 || is.UpdateNeeded || len(is.Credentials.SSHKeys) != 1 {
			t.Errorf("%s is %+v, from an image of version %q", h.Name, is, built)
		}
		if out := s.agent(h).mustExec("menagerie-healthcheck"); out != "" {
			t.Errorf("the health check of %s says %q", h.Name, out)
		}
	}
	t.Run("the controller has nothing of a host", func(t *testing.T) { s.at(t).controllerAlone() })
}

// controllerAlone looks into the container of the controller.
func (s *site) controllerAlone() {
	t, c := s.T, s.controller()
	c.mustExec("menagerie-healthcheck")
	// One volume, and its configuration that it cannot write.
	var volumes, others []string
	for _, m := range c.inspect().Mounts {
		if m.Type == "volume" {
			volumes = append(volumes, m.Destination)
		} else {
			others = append(others, fmt.Sprintf("%s at %s, writable %t", m.Type, m.Destination, m.RW))
		}
	}
	if !slices.Equal(volumes, []string{"/var/lib/menagerie"}) || !slices.Equal(others, []string{"bind at /etc/menagerie/config.yml, writable false"}) {
		t.Errorf("the controller has the volumes %q and the mounts %q", volumes, others)
	}
	// Whatever listens in the container, none of it is a socket of Docker, of Wyrwood or of the
	// template service. The supervisor, s6, has its own.
	if out := c.mustExec("sh", "-c", `find / -path /proc -prune -o -path /sys -prune -o -path '/run/s6*' -prune -o -type s -print`); out != "" {
		t.Errorf("the controller's container has the sockets %q", out)
	}
	if out, code := c.exec("", "sh", "-c", "ls -d /var/run/docker.sock /run/wyrwood /run/menagerie/template.sock /run/menagerie/hook-runner.sock 2>/dev/null"); out != "" {
		t.Errorf("the controller's container has %q (%d)", out, code)
	}
	if out := c.mustExec("/command/s6-svstat", "-o", "up", "/run/service/template-service"); out != "false" {
		t.Errorf("the template service is up: %q", out)
	}
	// Its processes: root has only the supervisor's and those of this look, and the other one is
	// Menagerie, in one group and without a capability.
	var menagerie []string
	for _, process := range strings.Split(c.mustExec("sh", "-c", `for p in /proc/[0-9]*; do
  awk '/^(Name|Uid|Gid|Groups|CapEff|CapPrm):/ { $1 = $1; printf "%s ", $0 }' "$p/status" 2>/dev/null && echo
done`), "\n") {
		if root := regexp.MustCompile(`^Name: (\S+) Uid: 0 0 0 0 `).FindStringSubmatch(process); root == nil {
			menagerie = append(menagerie, strings.TrimSpace(process))
		} else if !strings.HasPrefix(root[1], "s6-") && root[1] != "sh" && root[1] != "awk" {
			t.Errorf("root runs %s in the controller's container", root[1])
		}
	}
	const want = "Name: menagerie Uid: 10001 10001 10001 10001 Gid: 10001 10001 10001 10001 Groups: 10001 CapPrm: 0000000000000000 CapEff: 0000000000000000"
	if !slices.Equal(menagerie, []string{want}) {
		t.Errorf("the controller's processes that are not root's are\n%s\nnot\n%s", strings.Join(menagerie, "\n"), want)
	}
}

// TestHostsWork creates a workspace on each host, stops, starts, rebuilds and deletes it. While
// the controller is stopped in between, a scheduled commit of each reaches the backup branch.
func TestHostsWork(t *testing.T) {
	s := openRig(t)
	s.ready()
	if got := s.ask(http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"nowhere","templateId":"workspace-kit"}`, http.StatusBadRequest); !strings.Contains(got, "name one of the approved hosts, host-a, host-b") {
		t.Errorf("a create without a host: %s", got)
	}
	s.eachHost("create, stop, start and rebuild", func(s *site, h rigHost, name string) {
		s.create(h, name)
		first, state := s.container(h, name)
		if state != "running" {
			s.Fatalf("the container of %s on %s is %q", name, h.Name, state)
		}
		for _, other := range s.Hosts {
			if id, _ := s.container(other, name); other.Name != h.Name && id != "" {
				s.Errorf("%s has a container of %s, which is on %s", other.Name, name, h.Name)
			}
		}
		if others := notOperatorOwned(s.T, h.here(filepath.Join(rigRoot, name))); len(others) > 0 {
			s.Errorf("the operator of %s does not own %v", h.Name, others)
		}
		if !s.bound(h, name) || !s.keyed(name) {
			s.Errorf("%s is bound: %t, and has a key: %t", name, s.bound(h, name), s.keyed(name))
		}
		if _, result := s.backedUp(name, "result.txt"); !strings.Contains(result, "label: On "+h.Name) {
			s.Errorf("the backup of %s has %q", name, result)
		}
		s.shows(name, "running")
		if enrolled, _ := s.hosts(); !slices.Contains(enrolled[h.Name].Workspaces, name) {
			s.Errorf("%s has the workspaces %q", h.Name, enrolled[h.Name].Workspaces)
		}

		s.runs("stop", name)
		if id, state := s.container(h, name); id != first || state != "exited" {
			s.Errorf("after the stop the container is %s, %q", id, state)
		}
		s.shows(name, "stopped")
		s.runs("start", name)
		if id, state := s.container(h, name); id != first || state != "running" {
			s.Errorf("after the start the container is %s, %q", id, state)
		}
		s.runs("rebuild", name)
		if id, state := s.container(h, name); id == first || state != "running" {
			s.Errorf("after the rebuild the container is %s, %q", id, state)
		}
		s.shows(name, "running")
	})

	stopped := s.stopsController()
	s.eachHost("a scheduled commit without the controller", func(s *site, h rigHost, name string) {
		note := "written on " + h.Name + " while the controller is stopped\n"
		s.writes(h, name, "note.txt", note)
		var message string
		within(s.T, commitLimit, "the change of "+name+" is in the backup repository", func() bool {
			var content string
			message, content = s.backedUp(name, "note.txt")
			return content == note
		})
		if strings.TrimSpace(message) != commits.AutomaticMessage {
			s.Errorf("the backup of %s says %q", name, message)
		}
		if s.controller().inspect().State.Running {
			s.Error("the controller runs again")
		}
	})
	stopped()

	s.eachHost("delete", func(s *site, h rigHost, name string) { s.removes(h, name) })
}

// stopsController stops the controller. What it returns starts it again, signs the manager in,
// whose session the controller had in memory, and waits until both hosts are back.
func (s *site) stopsController() (start func()) {
	s.Helper()
	if err := s.docker.ContainerStop(context.Background(), s.Controller, container.StopOptions{}); err != nil {
		s.Fatal(err)
	}
	return func() {
		s.Helper()
		startContainer(s.T, s.docker, s.Controller)
		s.controller().waitReady(s.controller().inspect().RestartCount)
		s.signIn()
		for _, h := range s.Hosts {
			s.connected(h)
		}
	}
}

// cuts ends the connection of the second host's agent, as a network that fails does: neither side is
// stopped, and the agent cannot dial. What it returns gives the network back and waits until the
// host is. A test that fails before that leaves the network as it was too.
func (s *site) cuts(h rigHost) (restored func()) {
	s.Helper()
	if h.Name != s.Hosts[1].Name {
		s.Fatalf("%s does not reach the controller through the relay", h.Name)
	}
	if err := s.docker.ContainerKill(context.Background(), s.Relay, "KILL"); err != nil {
		s.Fatal(err)
	}
	s.Cleanup(func() {
		// A relay that runs is left as it is.
		if err := s.docker.ContainerStart(context.Background(), s.Relay, container.StartOptions{}); err != nil {
			s.Errorf("the relay does not start again: %v", err)
		}
	})
	return func() {
		s.Helper()
		startContainer(s.T, s.docker, s.Relay)
		s.connected(h)
	}
}

// TestHostsReturn stops the controller while a rebuild runs on each host. One ends while the
// controller is away, and the other once it is back. The controller then has each job with its
// whole console and its end. So it has the job of a rebuild that ends while only the connection of
// its host is cut, and both sides go on.
func TestHostsReturn(t *testing.T) {
	s := openRig(t)
	s.ready()
	ids := map[string]string{}
	s.eachHost("create", func(s *site, h rigHost, name string) { s.create(h, name) })
	for _, h := range s.Hosts {
		name := "on-" + h.Name
		s.writes(h, name, "hold", "")
		ids[h.Name] = s.begins("rebuild", name)
		s.prints(ids[h.Name], "initialize")
	}
	release := func(h rigHost) {
		if err := os.Remove(h.here(filepath.Join(rigRoot, "on-"+h.Name, "hold"))); err != nil {
			t.Fatal(err)
		}
	}
	first, second := s.Hosts[0], s.Hosts[1]
	before, _ := s.container(first, "on-"+first.Name)
	start := s.stopsController()
	release(first)
	within(t, 2*time.Minute, "the rebuild on "+first.Name+" ends without the controller", func() bool {
		id, state := s.container(first, "on-"+first.Name)
		return id != before && state == "running"
	})
	start()
	release(second)

	name := "on-" + second.Name
	if snap := waitJob(t, s.browser, s.Site, ids[second.Name]); snap.State != jobs.Succeeded {
		t.Fatalf("the rebuild of %s ended %s: %+v", name, snap.State, snap.Error)
	}
	job := func(id string) (snap jobs.Snapshot) {
		t.Helper()
		if err := json.Unmarshal([]byte(s.ask(http.MethodGet, "/api/jobs/"+id, "", http.StatusOK)), &snap); err != nil {
			t.Fatal(err)
		}
		return snap
	}
	s.writes(second, name, "hold", "")
	cut := s.begins("rebuild", name)
	s.prints(cut, "initialize")
	before, _ = s.container(second, name)
	restored := s.cuts(second)
	within(t, connectLimit, second.Name+" is away", func() bool { enrolled, _ := s.hosts(); return !enrolled[second.Name].Connected })
	// The schedule of the host commits no workspace that has a job. So this change is in the backup
	// repository, which the host reaches all the time, only once the rebuild has ended.
	const after = "committed after the rebuild\n"
	s.writes(second, name, "note.txt", after)
	release(second)
	within(t, endLimit, "the rebuild on "+second.Name+" ends without the connection", func() bool {
		message, content := s.backedUp(name, "note.txt")
		return content == after && strings.TrimSpace(message) == commits.AutomaticMessage
	})
	if id, state := s.container(second, name); id == "" || id == before || state != "running" {
		t.Errorf("after the rebuild the container of %s is %s, %q", name, id, state)
	}
	if known := job(cut); known.State != jobs.Running {
		t.Errorf("while its host is away the job is %s: %+v", known.State, known.Error)
	}
	if enrolled, _ := s.hosts(); !enrolled[first.Name].Connected || enrolled[second.Name].Connected {
		t.Errorf("while the connection of %s is cut the hosts are %+v", second.Name, enrolled)
	}
	restored()
	within(t, endLimit, "the controller has the end of the job that ended while the connection was cut", func() bool { return job(cut).FinishedAt != nil })
	if snap := job(cut); snap.State != jobs.Succeeded {
		t.Errorf("the rebuild across the cut ended %s: %+v", snap.State, snap.Error)
	}
	s.wholeConsole(cut, "initialize", "go on", "check-credentials: the Xolotl key reads through vault.sock, and ssh-agent.sock signs.")

	s.eachHost("each job ended with its whole console", func(s *site, h rigHost, name string) {
		if snap := waitJob(s.T, s.browser, s.Site, ids[h.Name]); snap.State != jobs.Succeeded {
			s.Fatalf("the rebuild of %s ended %s: %+v", name, snap.State, snap.Error)
		}
		s.wholeConsole(ids[h.Name], "initialize", "go on", "check-credentials: the Xolotl key reads through vault.sock, and ssh-agent.sock signs.")
		s.removes(h, name)
	})
}

// events reads the event stream of a job from its first event on, until enough says so of what
// came. It fails the test when an event is not there once and in its order, and when enough has
// not said so after the limit.
func (s *site) events(id string, limit time.Duration, what string, enough func(event, console string) bool) {
	s.Helper()
	ctx, stop := context.WithTimeout(context.Background(), limit)
	defer stop()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, s.Site+"/api/jobs/"+id+"/events", nil)
	if err != nil {
		s.Fatal(err)
	}
	resp, err := s.browser.Do(request)
	if err != nil {
		s.Fatal(err)
	}
	defer resp.Body.Close()
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(make([]byte, 1<<20), 64<<20)
	next, event, console := 1, "", ""
	for lines.Scan() {
		switch line := lines.Text(); {
		case strings.HasPrefix(line, "id: "):
			if line != fmt.Sprintf("id: %d", next) {
				s.Fatalf("job %s has the event %q, and %d is next", id, line, next)
			}
			next++
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			if console += line + "\n"; enough(event, console) {
				return
			}
		}
	}
	s.Fatalf("after %s this has not happened: %s; the events of job %s end (%v) with\n%s", limit, what, id, lines.Err(), console)
}

// prints waits until a running job has written a text.
func (s *site) prints(id, text string) {
	s.Helper()
	s.events(id, time.Minute, fmt.Sprintf("the job writes %q", text), func(_, console string) bool { return strings.Contains(console, text) })
}

// wholeConsole checks that a job that has ended has each of its events, with these texts, and the
// result last.
func (s *site) wholeConsole(id string, texts ...string) {
	s.Helper()
	s.events(id, 10*time.Second, "the job's result is there", func(event, console string) bool {
		if event != jobs.EventResult {
			return false
		}
		for _, text := range texts {
			if !strings.Contains(console, text) {
				s.Errorf("the console of job %s lacks %q:\n%s", id, text, console)
			}
		}
		return true
	})
}

// TestHostsShow leaves workspaces on both hosts for a person to look at. No scenario runs on the
// rig after it, unless its workspaces are deleted.
func TestHostsShow(t *testing.T) {
	s := openRig(t)
	s.ready()
	for i, names := range [][]string{{"orchard", "meadow"}, {"harbour", "lighthouse"}} {
		for _, name := range names {
			if s.listed(name) == "" {
				s.create(s.Hosts[i], name)
			}
		}
		if s.listed(names[1]) == "running" {
			s.runs("stop", names[1])
		}
	}
	enrolled, _ := s.hosts()
	for _, h := range s.Hosts {
		t.Logf("%s has %s", h.Name, strings.Join(enrolled[h.Name].Workspaces, ", "))
	}
}
