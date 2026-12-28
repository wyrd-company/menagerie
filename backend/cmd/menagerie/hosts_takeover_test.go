//go:build pocketid && browser && image && acceptance

package main

// The scenario of installs of the last release that become agents, on the rig of TestHostsRig. On
// each of its two hosts it puts an install of its own in the place of the rig's agent: the released
// image with its own data volume, its own OIDC client and the host's Wyrwood binding. It works in
// each as a manager, so that they have running workspaces, registrations and policies, and then
// starts the image that is tested on the same volume as an agent alone. In the end the rig has its
// two agents again, approved and without a workspace.

import (
	"archive/tar"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"

	"github.com/wyrd-company/menagerie/backend/internal/auth"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// lastRelease is the image of the last release before the roles were divided. It stays this one,
// because it is what installs come from.
const lastRelease = "ghcr.io/wyrd-company/menagerie:0.6.2@sha256:0cc94ed703bd9b8056d6992b585e04c305e70085edf2c41af0232d4b8ac8ad33"

const (
	// installVolume is the data volume of an install, and installState where it is.
	installVolume = "menagerie-install"
	installState  = "/var/lib/menagerie/state"
)

// install is a Menagerie on a host of the rig, which is an install of its own or an agent.
type install struct {
	*site
	h rigHost
	// name is that of its container, by which Wyrwood gives it its sockets.
	name string
	// own is its container, origin where its interface is, as a browser here reaches it, and
	// manager one that is signed in.
	own     *imageContainer
	origin  string
	manager *http.Client
	// both and alone are the paths of its configurations on the host.
	both, alone string
}

// installs puts an install of the last release in the place of the rig's agent on a host.
func (s *site) installs(h rigHost) *install {
	s.Helper()
	ctx, docker := context.Background(), s.engines[h.Name]
	i := &install{site: s, h: h, name: "menagerie-" + h.Name, both: rigWork + "/etc/install.yml", alone: rigWork + "/etc/joined.yml"}
	if enrolled, _ := s.hosts(); enrolled[h.Name].Name != "" {
		s.ask(http.MethodDelete, "/api/hosts/"+h.Name, "", http.StatusNoContent)
	}
	if err := docker.ContainerStop(ctx, h.Agent, container.StopOptions{}); err != nil {
		s.Fatal(err)
	}
	if err := docker.ContainerRename(ctx, h.Agent, "rig-"+h.Name); err != nil {
		s.Fatal(err)
	}
	rc, err := docker.ImagePull(ctx, lastRelease, image.PullOptions{})
	if err != nil {
		s.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, rc)
	rc.Close()

	// The interface is on the host's network. A browser reaches it at the port of the same number here.
	port := freePort(s.T)
	i.origin = fmt.Sprintf("http://localhost:%d", port)
	forwards(s.T, port, s.address(h))
	// The identity provider is at localhost for everybody, so on the host its port leads to where it is.
	at, err := url.Parse(s.Pocket)
	if err != nil {
		s.Fatal(err)
	}
	(&imageContainer{t: s.T, docker: docker, id: h.Wyrwood}).mustExec("sh", "-c", fmt.Sprintf("nc -z 127.0.0.1 %[1]s || { nc -lk -s 127.0.0.1 -p %[1]s -e nc %[2]s %[1]s >/dev/null 2>&1 & }", at.Port(), ownAddress(s.T)))
	client := s.pocket().admin(http.MethodPost, "/clients", map[string]any{"name": "Menagerie on " + h.Name, "callbackURLs": []string{i.origin + auth.CallbackPath}, "isPublic": true, "pkceEnabled": true})
	agent, err := os.ReadFile(h.here(rigWork + "/etc/config.yml"))
	if err != nil {
		s.Fatal(err)
	}
	named := regexp.MustCompile(`(?m)^controller:\n(  .*\n)+`)
	if !named.Match(agent) {
		s.Fatalf("the agent of the rig has no controller:\n%s", agent)
	}
	writeTo(s.T, h.Peer, "etc/install.yml", named.ReplaceAllString(string(agent), fmt.Sprintf("listen: 0.0.0.0:%d\noidc:\n  issuer: %s\n  client-id: %s\n  redirect-url: %s\n", port, s.Pocket, client["id"], i.origin+auth.CallbackPath)))
	writeTo(s.T, h.Peer, "etc/joined.yml", string(agent))
	s.Cleanup(func() {
		if s.Failed() && i.own != nil {
			s.Logf("the log of the install on %s:\n%s", h.Name, i.own.logs(time.Time{}))
		}
	})
	i.runs(lastRelease, i.both)
	i.own.waitReady(0)
	i.signsIn()
	return i
}

// approves has a manager approve the key of the install that is an agent now.
func (i *install) approves() {
	i.Helper()
	h := i.h
	h.Agent = i.own.id
	i.approve(h)
}

// pocket is the identity provider, with its administrator's key.
func (s *site) pocket() *pocketID {
	s.Helper()
	p := &pocketID{t: s.T, docker: s.docker, id: s.PocketContainer, url: s.Pocket}
	info, err := s.docker.ContainerInspect(context.Background(), s.PocketContainer)
	if err != nil {
		s.Fatal(err)
	}
	for _, env := range info.Config.Env {
		if key, ok := strings.CutPrefix(env, "STATIC_API_KEY="); ok {
			p.apiKey = key
		}
	}
	return p
}

// address is that of a host on the network of the rig.
func (s *site) address(h rigHost) string {
	s.Helper()
	wyrwood := &imageContainer{t: s.T, docker: s.engines[h.Name], id: h.Wyrwood}
	out := strings.Fields(wyrwood.mustExec("hostname", "-i"))
	if len(out) == 0 || net.ParseIP(out[0]) == nil {
		s.Fatalf("the address of %s is %q", h.Name, out)
	}
	return out[0]
}

// forwards has a port of this machine reach the one of the same number at an address.
func forwards(t *testing.T, port int, address string) {
	t.Helper()
	at := fmt.Sprintf(":%d", port)
	listener, err := net.Listen("tcp", "127.0.0.1"+at)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			from, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer from.Close()
				to, err := net.Dial("tcp", address+at)
				if err != nil {
					return
				}
				defer to.Close()
				go func() { _, _ = io.Copy(to, from); _ = to.(*net.TCPConn).CloseWrite() }()
				_, _ = io.Copy(from, to)
			}()
		}
	}()
}

// runs starts an image on the install's data volume with a configuration, in the place of the
// container that ran before. Wyrwood gives its sockets by the name.
func (i *install) runs(ref, config string) {
	i.Helper()
	ctx, docker := context.Background(), i.engines[i.h.Name]
	if i.own != nil {
		if err := docker.ContainerStop(ctx, i.own.id, container.StopOptions{}); err != nil {
			i.Fatal(err)
		}
		if err := docker.ContainerRemove(ctx, i.own.id, container.RemoveOptions{}); err != nil {
			i.Fatal(err)
		}
	}
	created, err := docker.ContainerCreate(ctx, &container.Config{Image: ref, Env: []string{"SSH_AUTH_SOCK=/run/wyrwood/ssh-agent.sock", "MENAGERIE_HEALTH_URL=" + i.origin + "/healthz"}, Labels: map[string]string{"menagerie-test": "image"}},
		&container.HostConfig{NetworkMode: "host", RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped}, Binds: []string{
			"/var/run/docker.sock:/var/run/docker.sock", rigRoot + ":" + rigRoot, config + ":/etc/menagerie/config.yml:ro",
			rigWork + "/etc/known_hosts:/etc/ssh/ssh_known_hosts:ro", wyrwoodConsumers + "/" + i.name + ":/run/wyrwood", installVolume + ":/var/lib/menagerie"}}, nil, nil, i.name)
	if err != nil {
		i.Fatal(err)
	}
	i.own = &imageContainer{t: i.T, docker: docker, id: created.ID, site: i.origin}
	within(i.T, time.Minute, "Wyrwood has a token for "+i.name, func() bool { return i.tokenOf(i.name) == "valid" })
	startContainer(i.T, docker, i.own.id)
}

// tokenOf is what Wyrwood's agent on the host says of a container's token.
func (i *install) tokenOf(name string) string {
	i.Helper()
	wyrwood := &imageContainer{t: i.T, docker: i.engines[i.h.Name], id: i.h.Wyrwood}
	out, _ := wyrwood.exec("", "wyrwood", "agent", "containers", "--output", "json")
	var list struct {
		Containers []struct{ Name, Token string }
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		i.Fatalf("Wyrwood's containers on %s: %v: %s", i.h.Name, err, out)
	}
	for _, c := range list.Containers {
		if c.Name == name {
			return c.Token
		}
	}
	return ""
}

func (i *install) signsIn() {
	i.Helper()
	i.manager = signInBrowser()
	if got, _ := i.pocket().signIn(i.T, i.manager, rigManager, i.origin+"/"); got.status != http.StatusOK {
		i.Fatalf("the manager's sign-in at %s answered %d at %s: %.300q", i.h.Name, got.status, got.url, got.body)
	}
}

// asks makes a request of the install's own interface.
func (i *install) asks(method, path, body string, status int) string {
	i.Helper()
	got := fetch(i.T, i.manager, method, i.origin+path, strings.NewReader(body), http.Header{"Content-Type": {"application/json"}, "Sec-Fetch-Site": {"same-origin"}})
	if got.status != status {
		i.Fatalf("%s %s %s on %s: %d %s, not %d", method, path, body, i.h.Name, got.status, got.body, status)
	}
	return got.body
}

// worksIn has a manager register what the workspaces need and create them, as in any install.
func (i *install) worksIn(required string, names ...string) {
	i.Helper()
	registerTemplate(i.T, i.manager, i.origin, "Kit of "+i.h.Name, i.Template, i.Key)
	i.asks(http.MethodPost, "/api/backup-repositories", fmt.Sprintf(`{"name":"Backups of %s","url":%q,"credential":%s}`, i.h.Name, i.BackupRepository, i.Key), http.StatusCreated)
	i.asks(http.MethodPut, "/api/policies/settings", fmt.Sprintf(`{"required":[%q],"groups":[{"name":"Reach","mode":"multi","policies":["bob-ssh","ira-ssh"]}],"revision":0}`, required), http.StatusOK)
	for _, name := range names {
		snap := runInterview(i.T, i.manager, i.origin, fmt.Sprintf(`{"operation":"create","workspace":%q,"templateId":"kit-of-%s","policies":[%q,"bob-ssh"]}`, name, i.h.Name, provisionedPolicy),
			map[string]any{"label": name + " of " + i.h.Name, "size": "small", "verbose": false, "tags": []string{"alpha"}})
		if snap.State != jobs.Succeeded {
			i.Fatalf("the create of %s on %s ended %s: %+v", name, i.h.Name, snap.State, snap.Error)
		}
	}
}

// databaseOf reads a database of a container, with its log, as it is now.
func databaseOf(c *imageContainer, file string) *sql.DB {
	c.t.Helper()
	dir := c.t.TempDir()
	rc, _, err := c.docker.CopyFromContainer(context.Background(), c.id, installState)
	if err != nil {
		c.t.Fatal(err)
	}
	defer rc.Close()
	for archive := tar.NewReader(rc); ; {
		entry, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			c.t.Fatal(err)
		}
		if name := filepath.Base(entry.Name); name == file || name == file+"-wal" {
			content, err := io.ReadAll(archive)
			if err != nil {
				c.t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
				c.t.Fatal(err)
			}
		}
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, file))
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { db.Close() })
	return db
}

// reads has a line for each row of a query, by its first column.
func reads(t *testing.T, db *sql.DB, into map[string]string, of, query string) {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", of, err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, says string
		if err := rows.Scan(&name, &says); err != nil {
			t.Fatal(err)
		}
		into[of+" of "+name] = says
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

const (
	policiesOf = `SELECT workspace, group_concat(policy, ' ' ORDER BY policy) FROM workspace_policies GROUP BY workspace`
	appliedOf  = `SELECT name, coalesce(applied_version, '-') || ' ' || coalesce(applied_commit, '-') || ' selection ' || selection_revision || ' imported ' || selection_imported FROM workspaces`
	valuesOf   = `SELECT name, policy_values FROM workspaces`
	backupOf   = `SELECT w.name, r.url || ' ' || coalesce(r.credential_key, '-') FROM workspaces w JOIN backup_repositories r ON r.id = w.backup_repository`
	templateOf = `SELECT w.name, t.source || ' ' || coalesce(t.credential_key, '-') FROM workspaces w JOIN templates t ON t.id = w.template`
	namesOf    = `SELECT name, workspace || ' on ' || agent || ' current ' || current || ' binding ' || coalesce(binding_id, '-') FROM container_names`
	keysOf     = `SELECT policy || '/' || name, workspace FROM xolotl_keys`
)

// decided is what the install's managers and jobs have decided, from its own database.
func (i *install) decided() map[string]string {
	i.Helper()
	db, out := databaseOf(i.own, "menagerie.db"), map[string]string{}
	for of, query := range map[string]string{"policies": policiesOf, "applied version": appliedOf, "values": valuesOf, "backups": backupOf, "template": templateOf, "container name": namesOf, "key": keysOf,
		"key name": `SELECT name, json_extract(xolotl_identity, '$.Policy') || '/' || json_extract(xolotl_identity, '$.Name') FROM workspaces`} {
		reads(i.T, db, out, of, query)
	}
	return out
}

// kept is the same at a controller and at the agent.
func (i *install) kept(controller *imageContainer) map[string]string {
	i.Helper()
	db, out := databaseOf(controller, "menagerie.db"), map[string]string{}
	for of, query := range map[string]string{"policies": policiesOf, "applied version": appliedOf, "values": valuesOf, "backups": backupOf, "template": templateOf, "key name": `SELECT name, coalesce(xolotl_key, '-') FROM workspaces`} {
		reads(i.T, db, out, of, query)
	}
	held := databaseOf(i.own, "agent.db")
	reads(i.T, held, out, "container name", namesOf)
	reads(i.T, held, out, "key", keysOf)
	return out
}

// runningOf is each container of a workspace on the host, with when it started.
func (i *install) runningOf(names ...string) map[string]string {
	i.Helper()
	out := map[string]string{}
	for _, name := range names {
		id, state := i.container(i.h, name)
		if id == "" {
			i.Fatalf("%s has no container of %s", i.h.Name, name)
		}
		info, err := i.engines[i.h.Name].ContainerInspect(context.Background(), id)
		if err != nil {
			i.Fatal(err)
		}
		out[name] = fmt.Sprintf("%s %s since %s, restarted %d times", id, state, info.State.StartedAt, info.RestartCount)
	}
	return out
}

// tip is the commit of a workspace's backup branch, "" for none.
func (s *site) tip(name string) string {
	s.Helper()
	repository, err := git.PlainOpen(s.Backups)
	if err != nil {
		s.Fatal(err)
	}
	ref, err := repository.Reference(plumbing.NewBranchReferenceName(name), false)
	if err != nil {
		return ""
	}
	return ref.Hash().String()
}

// keyOf is the key that Xolotl has for a workspace.
func (s *site) keyOf(name string) string {
	s.Helper()
	secret, err := s.bao.KVv2("kv").Get(context.Background(), "xolotl/keys/"+provisionedKeyPolicy+"/"+name)
	if err != nil {
		s.Fatal(err)
	}
	key, _ := secret.Data["api_key"].(string)
	return key
}

// backsUp writes into a workspace and waits until the host's schedule has it in the backup branch.
func (i *install) backsUp(name, note string) {
	i.Helper()
	i.writes(i.h, name, "note.txt", note+"\n")
	within(i.T, commitLimit, fmt.Sprintf("the change of %s on %s is in the backup repository: %s", name, i.h.Name, note), func() bool {
		_, content := i.backedUp(name, "note.txt")
		return content == note+"\n"
	})
}

// takeover is that of the host in the list.
type takeover struct {
	State, OfferID                          string
	At                                      time.Time
	Brings                                  struct{ Workspaces, Templates, BackupRepositories []string }
	Confirmed                               bool
	Workspaces, Replaced, UnfinishedCreates []string
	Templates, BackupRepositories           []string
	NameTaken                               []struct{ Name, Host string }
	Kept                                    []struct{ Kind, Name, Message string }
}

func (i *install) takeover() (out *takeover) {
	i.Helper()
	var list struct {
		Hosts []struct {
			Name     string
			Takeover json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(i.ask(http.MethodGet, "/api/hosts", "", http.StatusOK)), &list); err != nil {
		i.Fatal(err)
	}
	for _, h := range list.Hosts {
		if h.Name != i.h.Name || string(h.Takeover) == "null" {
			continue
		}
		// The settings are a list in one state and a decision in the other.
		if err := json.Unmarshal(h.Takeover, &out); err != nil {
			i.Fatalf("%s: %v", h.Takeover, err)
		}
		return out
	}
	return nil
}

func (i *install) awaits(state string) *takeover {
	i.Helper()
	within(i.T, connectLimit, "the takeover of "+i.h.Name+" is "+state, func() bool { t := i.takeover(); return t != nil && t.State == state })
	return i.takeover()
}

func same(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if got[key] != want[key] {
			t.Errorf("%s: %s is %q, and was %q", what, key, got[key], want[key])
		}
	}
}

// freezes stops the process of the Menagerie of the host where it is, and returns what kills it, so
// that it does nothing in between. Its container ends with it, and Docker starts that again. A
// container that is paused goes on for a moment as Docker kills it.
func (i *install) freezes() (killed func()) {
	i.Helper()
	process := strings.TrimSpace(i.own.mustExec("/command/s6-svstat", "-o", "pid", "/run/service/workspace-service"))
	i.own.mustExec("sh", "-c", "kill -STOP "+process)
	return func() {
		i.Helper()
		before := i.own.inspect().State.StartedAt
		i.own.mustExec("sh", "-c", "kill -KILL "+process)
		within(i.T, time.Minute, "the container runs again", func() bool {
			is := i.own.inspect().State
			return is.Running && is.StartedAt != before
		})
	}
}

// killed kills the Menagerie of the host as a power cut does, and starts it again.
func (i *install) killed() {
	i.Helper()
	ctx, docker := context.Background(), i.engines[i.h.Name]
	if err := docker.ContainerKill(ctx, i.own.id, "KILL"); err != nil {
		i.Fatal(err)
	}
	within(i.T, time.Minute, "the agent has ended", func() bool { return !i.own.inspect().State.Running })
	startContainer(i.T, docker, i.own.id)
}

// TestHostsTakeOver has two installs of the last release become the agents of the rig's
// controller. The first is taken over at once. The second has a workspace of the same name, waits
// for a manager, and each side is killed on the way. Then the folder of that name is removed, and the first
// install goes back to the last release, is upgraded on its own with its configuration as it is, and
// joins again.
func TestHostsTakeOver(t *testing.T) {
	s := openRig(t)
	s.ready()
	// Settings that nobody has changed are taken. On a rig on which this has run before, a manager
	// has, at the end of it, and what the installs had is reported.
	fresh := s.settings() == 0
	first, second := s.installs(s.Hosts[0]), s.installs(s.Hosts[1])
	t.Run("the installs of the last release", func(t *testing.T) {
		first.worksIn("workspace", "harbour", "shared")
		second.worksIn("workspace", "orchard")
		if s.Failed() {
			t.FailNow()
		}
	})
	first.backsUp("harbour", "by the last release")

	// The first install.
	before, was := first.runningOf("harbour", "shared"), first.decided()
	original := was
	key := s.keyOf("shared")
	first.runs(s.testedImage(), first.alone)
	first.backsUp("harbour", "before the approval")
	first.killed()
	first.backsUp("shared", "still before the approval, by another process")
	first.approves()
	report := first.awaits("done")
	if !slices.Equal(report.Workspaces, []string{"harbour", "shared"}) || len(report.NameTaken)+len(report.Replaced)+len(report.UnfinishedCreates)+len(report.Templates)+len(report.BackupRepositories) != 0 {
		t.Errorf("the report of the first install is %+v", report)
	}
	// The rig has the same template and repository by other names.
	kept := map[string]string{}
	for _, k := range report.Kept {
		kept[k.Kind] = k.Name + ": " + k.Message
	}
	if kept["template"] != "Workspace kit: It keeps its name. This host called it Kit of host-a." || kept["backup-repository"] != "Backups: It keeps its name. This host called it Backups of host-a." || (kept["policy-settings"] == "") != fresh {
		t.Errorf("what was kept is %q, and nobody had changed the settings: %t", kept, fresh)
	}
	s.shows("harbour", "running")
	s.shows("shared", "running")
	same(t, "after the takeover", first.runningOf("harbour", "shared"), before)
	same(t, "after the takeover", first.kept(s.controller()), was)
	first.backsUp("harbour", "after the takeover")
	if got := s.keyOf("shared"); got != key || got == "" {
		t.Error("the Xolotl key of shared is another one")
	}

	// The second one has a workspace of the same name by now. It shares the branch and the key.
	second.worksInOne("shared")
	before, was = second.runningOf("orchard", "shared"), second.decided()
	second.runs(s.testedImage(), second.alone)
	second.approves()
	waits := second.awaits("waiting")
	if !slices.Equal(waits.Brings.Workspaces, []string{"orchard", "shared"}) || len(waits.NameTaken) != 1 || waits.NameTaken[0].Name != "shared" || waits.NameTaken[0].Host != first.h.Name || waits.Confirmed {
		t.Fatalf("the second install waits for %+v", waits)
	}
	if got := s.ask(http.MethodPost, "/api/jobs", fmt.Sprintf(`{"operation":"create","workspace":"early","templateId":"workspace-kit","host":%q,"policies":[%q,"bob-ssh"]}`, second.h.Name, provisionedPolicy), http.StatusConflict); !strings.Contains(got, `"takeover-waiting"`) {
		t.Errorf("a create on a host that waits: %s", got)
	}
	second.backsUp("orchard", "while a manager has to confirm")
	second.killed()
	s.stopsController()()
	if again := second.awaits("waiting"); again.OfferID != waits.OfferID {
		t.Errorf("another offer waits after both were stopped: %s, not %s", again.OfferID, waits.OfferID)
	}
	s.connected(second.h)
	confirm := func(names string, status int) string {
		return s.ask(http.MethodPost, "/api/hosts/"+second.h.Name+"/takeover", fmt.Sprintf(`{"offerId":%q,"nameTaken":[%s]}`, waits.OfferID, names), status)
	}
	if got := confirm("", http.StatusConflict); !strings.Contains(got, `"takeover-changed"`) {
		t.Errorf("a confirmation without the name: %s", got)
	}
	// The agent hears nothing from here on. The controller takes the offer, and the agent is killed
	// before it reads the answer.
	killed := second.freezes()
	confirm(`"shared"`, http.StatusNoContent)
	done := second.awaits("done")
	killed()
	within(t, connectLimit, "the controller answers the offer once more", func() bool {
		return strings.Contains(s.controller().logs(time.Time{}), "host "+second.h.Name+" was taken over at "+done.At.Format(time.RFC3339)+", and hears so once more")
	})
	within(t, connectLimit, "the agent has put its database away", func() bool {
		return strings.Contains(second.own.logs(time.Time{}), "is kept as "+installState+"/menagerie.db.taken-over")
	})
	if now := second.takeover(); !now.At.Equal(done.At) || now.OfferID != done.OfferID {
		t.Errorf("the offer was taken twice: %+v, and before %+v", now, done)
	}
	if !slices.Equal(done.Workspaces, []string{"orchard"}) || len(done.NameTaken) != 1 {
		t.Errorf("the report of the second install is %+v", done)
	}
	within(t, seenLimit, "the folder of the taken name is listed", func() bool {
		enrolled, _ := s.hosts()
		return slices.Equal(enrolled[second.h.Name].NameTaken, []string{"shared"})
	})
	same(t, "after the takeover", second.runningOf("orchard", "shared"), before)
	now := second.kept(s.controller())
	for key := range was {
		if strings.HasSuffix(key, " of shared") && !strings.HasPrefix(key, "key ") {
			delete(was, key) // The controller has the other workspace of the name.
		}
	}
	same(t, "after the takeover", now, was)
	second.backsUp("orchard", "after the takeover")

	// The folder of the taken name has work that nobody saves. It is removed when a manager says so.
	first.backsUp("shared", "of the first install")
	tip := s.tip("shared")
	second.writes(second.h, "shared", "lost.txt", "not saved anywhere\n")
	time.Sleep(2 * rigCommits)
	if got := s.tip("shared"); got != tip {
		t.Errorf("the branch of shared is at %s, not %s: the folder of the second install is still backed up", got, tip)
	}
	removes := func(status int) string {
		return s.ask(http.MethodPost, "/api/jobs", fmt.Sprintf(`{"operation":"remove-copy","workspace":"shared","host":%q}`, second.h.Name), status)
	}
	var job jobs.Snapshot
	if err := json.Unmarshal([]byte(removes(http.StatusAccepted)), &job); err != nil {
		t.Fatal(err)
	}
	if snap := waitJob(t, s.browser, s.Site, job.JobID); snap.State != jobs.Succeeded {
		t.Fatalf("the removal ended %s: %+v", snap.State, snap.Error)
	}
	s.wholeConsole(job.JobID, "it is not backed up", "binding of devcontainer-shared is gone", "left the Xolotl key host-sample/shared", "left the backup branch shared")
	if id, _ := s.container(second.h, "shared"); id != "" || s.bound(second.h, "shared") {
		t.Errorf("%s still has the container %q of shared, or its binding", second.h.Name, id)
	}
	if _, err := os.Lstat(second.h.here(filepath.Join(rigRoot, "shared"))); !os.IsNotExist(err) {
		t.Errorf("the folder is there: %v", err)
	}
	within(t, seenLimit, "no folder of a taken name is listed", func() bool { enrolled, _ := s.hosts(); return len(enrolled[second.h.Name].NameTaken) == 0 })
	if got := removes(http.StatusNotFound); !strings.Contains(got, `"unknown-copy"`) {
		t.Errorf("a second removal: %s", got)
	}
	if got := s.tip("shared"); got != tip {
		t.Errorf("the branch of the first install's shared is at %s, not %s", got, tip)
	}
	if got := s.keyOf("shared"); got != key {
		t.Error("the Xolotl key of the first install's shared is another one, or gone")
	}
	if !s.bound(first.h, "shared") {
		t.Error("the first install's shared has lost its binding")
	}
	// Its start proves the key and the sockets.
	s.runs("stop", "shared")
	s.runs("start", "shared")

	// The way back to the last release.
	before = first.runningOf("harbour", "shared")
	first.goesBack()
	same(t, "back at the last release", first.runningOf("harbour", "shared"), before)
	same(t, "back at the last release", first.decided(), original)
	var list struct {
		Workspaces []struct{ Name, State string }
	}
	if err := json.Unmarshal([]byte(first.asks(http.MethodGet, "/api/workspaces", "", http.StatusOK)), &list); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(list.Workspaces); got != "[{harbour running} {shared running}]" {
		t.Errorf("the last release has the workspaces %s", got)
	}
	first.backsUp("harbour", "by the last release again")
	if snap := runJob(t, first.manager, first.origin, "stop", "harbour"); snap.State != jobs.Succeeded {
		t.Errorf("a stop by the last release ended %s: %+v", snap.State, snap.Error)
	}
	if snap := runJob(t, first.manager, first.origin, "start", "harbour"); snap.State != jobs.Succeeded {
		t.Errorf("a start by the last release ended %s: %+v", snap.State, snap.Error)
	}
	// The controller keeps the host, which it does not hear.
	if got := s.ask(http.MethodDelete, "/api/hosts/"+first.h.Name, "", http.StatusConflict); !strings.Contains(got, "host-in-use") {
		t.Errorf("the host is removed: %s", got)
	}

	// The upgrade of an install that stays its own: the configuration of the last release, which has
	// both roles, and the volume that it wrote.
	before, was = first.runningOf("harbour", "shared"), first.decided()
	first.runs(s.testedImage(), first.both)
	first.own.waitReady(0)
	first.signsIn()
	within(t, seenLimit, "the upgraded install lists its workspaces", func() bool {
		list.Workspaces = nil
		if err := json.Unmarshal([]byte(first.asks(http.MethodGet, "/api/workspaces", "", http.StatusOK)), &list); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(list.Workspaces) == "[{harbour running} {shared running}]"
	})
	same(t, "upgraded with both roles", first.runningOf("harbour", "shared"), before)
	same(t, "upgraded with both roles", first.kept(first.own), was)
	first.backsUp("harbour", "upgraded with both roles")
	if snap := runJob(t, first.manager, first.origin, "commit", "shared"); snap.State != jobs.Succeeded {
		t.Errorf("a commit by the upgraded install ended %s: %+v", snap.State, snap.Error)
	}

	before = first.runningOf("harbour", "shared")
	offer := first.takeover().OfferID
	first.runs(s.testedImage(), first.alone)
	within(t, connectLimit, "the first install has joined again", func() bool { now := first.takeover(); return now.State == "done" && now.OfferID != offer })
	if again := first.takeover(); !slices.Equal(again.Replaced, []string{"harbour", "shared"}) || len(again.NameTaken) != 0 {
		t.Errorf("the second report of the first install is %+v", again)
	}
	s.connected(first.h)
	same(t, "after the second takeover", first.runningOf("harbour", "shared"), before)
	first.backsUp("shared", "after the second takeover")

	// The rig as it was.
	s.removes(first.h, "harbour")
	s.removes(first.h, "shared")
	s.removes(second.h, "orchard")
	for _, i := range []*install{first, second} {
		i.leaves()
	}
	s.ready()
	s.ask(http.MethodPut, "/api/policies/settings", fmt.Sprintf(`{"required":[],"groups":[],"revision":%d}`, s.settings()), http.StatusOK)
}

// settings is the revision of the policy settings, 0 for those that nobody has changed.
func (s *site) settings() int64 {
	s.Helper()
	var list struct{ Settings struct{ Revision int64 } }
	if err := json.Unmarshal([]byte(s.ask(http.MethodGet, "/api/policies", "", http.StatusOK)), &list); err != nil {
		s.Fatal(err)
	}
	return list.Settings.Revision
}

// testedImage is the image that the rig runs.
func (s *site) testedImage() string { s.Helper(); return s.agent(s.Hosts[0]).inspect().Config.Image }

// worksInOne creates one more workspace in the install.
func (i *install) worksInOne(name string) {
	i.Helper()
	snap := runInterview(i.T, i.manager, i.origin, fmt.Sprintf(`{"operation":"create","workspace":%q,"templateId":"kit-of-%s","policies":[%q,"ira-ssh"]}`, name, i.h.Name, provisionedPolicy),
		map[string]any{"label": name + " of " + i.h.Name, "size": "small", "verbose": false, "tags": []string{"alpha"}})
	if snap.State != jobs.Succeeded {
		i.Fatalf("the create of %s on %s ended %s: %+v", name, i.h.Name, snap.State, snap.Error)
	}
}

// goesBack returns to the last release as the documentation says: Menagerie is stopped, the copy
// that the upgrade kept gets the name of the database, and the last release starts with the earlier
// configuration.
func (i *install) goesBack() {
	i.Helper()
	ctx, docker := context.Background(), i.engines[i.h.Name]
	if err := docker.ContainerStop(ctx, i.own.id, container.StopOptions{}); err != nil {
		i.Fatal(err)
	}
	created, err := docker.ContainerCreate(ctx, &container.Config{Image: i.testedImage(), Entrypoint: []string{"sh", "-ec"}, Labels: map[string]string{"menagerie-test": "image"},
		Cmd: []string{"cd " + installState + "; test ! -e menagerie.db; rm -f menagerie.db-wal menagerie.db-shm; mv menagerie.db.before-split menagerie.db"}},
		&container.HostConfig{Binds: []string{installVolume + ":/var/lib/menagerie"}}, &network.NetworkingConfig{}, nil, "")
	if err != nil {
		i.Fatal(err)
	}
	defer func() { _ = docker.ContainerRemove(ctx, created.ID, container.RemoveOptions{Force: true}) }()
	startContainer(i.T, docker, created.ID)
	ended, failed := docker.ContainerWait(ctx, created.ID, container.WaitConditionNotRunning)
	select {
	case state := <-ended:
		if state.StatusCode != 0 {
			i.Fatalf("the copy does not get its name: %s", (&imageContainer{t: i.T, docker: docker, id: created.ID}).logs(time.Time{}))
		}
	case err := <-failed:
		i.Fatal(err)
	}
	i.runs(lastRelease, i.both)
	i.own.waitReady(0)
	i.signsIn()
}

// leaves removes the install, and puts the rig's agent back.
func (i *install) leaves() {
	i.Helper()
	ctx, docker := context.Background(), i.engines[i.h.Name]
	i.ask(http.MethodDelete, "/api/hosts/"+i.h.Name, "", http.StatusNoContent)
	if err := docker.ContainerRemove(ctx, i.own.id, container.RemoveOptions{Force: true}); err != nil {
		i.Fatal(err)
	}
	i.own = nil
	if err := docker.VolumeRemove(ctx, installVolume, true); err != nil {
		i.Fatal(err)
	}
	if left, err := docker.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("name", "^/"+i.name+"$"))}); err != nil || len(left) != 0 {
		i.Fatalf("%s still has %+v, %v", i.h.Name, left, err)
	}
	if err := docker.ContainerRename(ctx, i.h.Agent, i.name); err != nil {
		i.Fatal(err)
	}
	startContainer(i.T, docker, i.h.Agent)
}
