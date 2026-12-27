package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	git "github.com/go-git/go-git/v5"

	"golang.org/x/crypto/ssh"
	sshagent "golang.org/x/crypto/ssh/agent"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/backup/backuptest"
	"github.com/wyrd-company/menagerie/backend/internal/backuprepos"
	"github.com/wyrd-company/menagerie/backend/internal/backups"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/githubapp"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

type backupBody struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	URL        string            `json:"url"`
	Credential *BackupCredential `json:"credential"`
	Workspaces []string          `json:"workspaces"`
}

// A backup repository is checked, registered, listed with the workspaces
// that back up to it, shown on their rows, and removed once none does.
func TestABackupRepositoryIsRegisteredListedAndRemovedThroughTheAPI(t *testing.T) {
	f := newFixture(t, nil)
	host := backuptest.New(t)
	if _, err := git.PlainInit(filepath.Join(host.Dir, "backups.git"), true); err != nil {
		t.Fatal(err)
	}
	c := hostController(t, f, nil, nil)
	f.server.opts.Backups = &backuprepos.Registry{Data: f.data, HostCheck: c.CheckBackupRepository}
	url := host.URL("backups.git")
	publicKey := backuptest.AuthorizedKey(host.UserKey)
	key := `{"sshKey":"` + publicKey + `"}`
	body := `{"name":"Example backups","url":"` + url + `","credential":` + key + `}`
	resp, data := f.do(t, "POST", "/api/backup-repositories", body)
	if resp.StatusCode != 503 || decode[checkBody](t, data).Error.Kind != "host-unavailable" {
		t.Fatalf("registration before a host offers its credential: %d %s", resp.StatusCode, data)
	}
	source := &gitcreds.Source{Socket: host.AgentPath, KnownHosts: []string{host.KnownHosts}, Apps: githubapp.Apps{{Name: "a"}}}
	connectHost(t, c, "local", agent.HostRequests{Backups: &backups.Repositories{Credentials: source}, Credentials: source}, nil, nil, nil)

	resp, data = f.do(t, "POST", "/api/backup-repositories", `{"name":"Example backups","url":"`+url+`","credential":`+key+`,"check":true}`)
	if checked := decode[backupBody](t, data); resp.StatusCode != http.StatusOK || checked.ID != "example-backups" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	resp, data = f.do(t, "POST", "/api/backup-repositories", `{"name":"Example backups","url":"`+url+`","credential":`+key+`}`)
	saved := decode[backupBody](t, data)
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("Location") != "/api/backup-repositories/example-backups" ||
		saved.Credential == nil || saved.Credential.SSHKey != backuptest.AuthorizedKey(host.UserKey) || saved.Credential.Fingerprint != ssh.FingerprintSHA256(host.UserKey) {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	resp, data = f.do(t, "POST", "/api/backup-repositories", `{"name":"Again","url":"`+url+`","credential":`+key+`}`)
	assertRefusal(t, resp.StatusCode, data, 409, KindBackupRepositoryExists, "", "this repository is registered already, as Example backups (example-backups)")
	for _, tc := range []struct{ body, check, message string }{
		{`{"name":"Local","url":"/srv/backups.git"}`, "url", "the URL must be an ssh, scp-like or https Git URL; a local path, a file URL and plain http are refused"},
		{`{"name":"Empty URL","url":""}`, "url", "the URL must be an ssh or https Git URL with no surrounding space"},
		{`{"name":"Invalid URL","url":"https://host/%zz"}`, "url", "the URL is not a valid Git URL"},
		{`{"name":"Absent","url":"` + host.URL("absent.git") + `","credential":` + key + `}`, "write", "Menagerie could not write to the repository with SSH key " + ssh.FingerprintSHA256(host.UserKey) + ": repository not found"},
		{`{"name":"No key","url":"` + host.URL("other.git") + `"}`, "credential", "choose the SSH key that reaches the repository"},
		{`{"name":"App","url":"` + host.URL("other.git") + `","credential":{"githubApp":"a"}}`, "credential", "an SSH URL takes an SSH key as its credential, not a GitHub App"},
		{`{"name":"Invalid key","url":"` + url + `","credential":{"sshKey":"k"}}`, "credential", "the SSH key is not a public key in authorized-keys form"},
	} {
		resp, data = f.do(t, "POST", "/api/backup-repositories", tc.body)
		assertRefusal(t, resp.StatusCode, data, 422, KindBackupCheckFailed, tc.check, tc.message)
	}
	for _, tc := range []struct{ body, message string }{
		{`{"name":"","url":"` + url + `"}`, "name must be one line of 1 to 100 characters"},
		{`{"url":"` + url + `"}`, "name and url are required"},
		{`{"name":"x","url":"` + url + `","extra":1}`, `the body must be one JSON object with only the route's members: json: unknown field "extra"`},
		{`{"name":"x","url":"` + url + `","credential":{}}`, "a credential names exactly one of githubApp and sshKey"},
		{`{"name":"x","url":"` + url + `","credential":{"githubApp":"a","sshKey":"k"}}`, "a credential names exactly one of githubApp and sshKey"},
		{`{"name":"x","url":"` + url + `","credential":{"sshKey":"k","fingerprint":"f"}}`, "a credential names githubApp or sshKey; fingerprint is the reply's"},
	} {
		resp, data = f.do(t, "POST", "/api/backup-repositories", tc.body)
		assertRefusal(t, resp.StatusCode, data, 400, "invalid-request", "", tc.message)
	}

	if err := f.data.SetWorkspaceBackupRepository(context.Background(), "alpha", "example-backups"); err != nil {
		t.Fatal(err)
	}
	_, data = f.do(t, "GET", "/api/backup-repositories", "")
	var list struct{ BackupRepositories []backupBody }
	if err := json.Unmarshal(data, &list); err != nil || len(list.BackupRepositories) != 1 || strings.Join(list.BackupRepositories[0].Workspaces, ",") != "alpha" {
		t.Fatalf("%s %v", data, err)
	}
	_, data = f.do(t, "GET", "/api/workspaces", "")
	if !strings.Contains(string(data), `"backupRepository":{"id":"example-backups","name":"Example backups","url":"`+url+`"},`) {
		t.Fatalf("%s", data)
	}
	resp, data = f.do(t, "DELETE", "/api/backup-repositories/example-backups", "")
	assertRefusal(t, resp.StatusCode, data, 409, KindBackupRepositoryInUse, "", "workspace alpha backs up to this repository; move those workspaces' backups to another repository first")
	if err := f.data.RemoveWorkspace(context.Background(), "alpha"); err != nil {
		t.Fatal(err)
	}
	if resp, _ = f.do(t, "DELETE", "/api/backup-repositories/example-backups", ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("%d", resp.StatusCode)
	}
	resp, data = f.do(t, "DELETE", "/api/backup-repositories/example-backups", "")
	assertRefusal(t, resp.StatusCode, data, 404, KindUnknownBackupRepository, "", "no registered backup repository has this id")
}

// A repository the import took over with a password in its URL is listed,
// and shown on its workspaces' rows, without it.
func TestRepliesNameNoBackupCredential(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	url := "https://sentinel@git.example.invalid/example-org/backups.git?token=sentinel"
	r, err := f.data.RegisterBackupRepository(ctx, store.BackupRepository{Name: "Imported", URL: url})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.data.SetWorkspaceBackupRepository(ctx, "alpha", r.ID); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/backup-repositories", "/api/workspaces"} {
		_, data := f.do(t, "GET", path, "")
		if strings.Contains(string(data), "sentinel") || !strings.Contains(string(data), `"url":"https://git.example.invalid/example-org/backups.git"`) {
			t.Errorf("%s: %s", path, data)
		}
	}
}

// A credential change is checked first, recorded only without check, and
// refused for an unknown repository; the credential list names the Apps and
// the agent's keys, or why the agent listed none.
func TestABackupRepositorysCredentialIsChangedThroughTheAPI(t *testing.T) {
	f := newFixture(t, nil)
	host := backuptest.New(t)
	if _, err := git.PlainInit(filepath.Join(host.Dir, "backups.git"), true); err != nil {
		t.Fatal(err)
	}
	source := &gitcreds.Source{Socket: host.AgentPath, KnownHosts: []string{host.KnownHosts}, Apps: githubapp.Apps{{Name: "sample-org", Server: "https://git.example.invalid"}}}
	f.server.opts.Backups = &backuprepos.Registry{Data: f.data, HostCheck: f.server.opts.Hosts.CheckBackupRepository}
	f.hostOptions.Backups = &backups.Repositories{Credentials: source}
	f.hostOptions.Credentials = source
	f.connectLocal(t)
	ctx := context.Background()
	if _, err := f.data.RegisterBackupRepository(ctx, store.BackupRepository{Name: "Earlier", URL: host.URL("backups.git")}); err != nil {
		t.Fatal(err)
	}
	_, data := f.do(t, "GET", "/api/backup-repositories", "")
	if !strings.Contains(string(data), `"credential":null`) {
		t.Fatalf("a registration with no credential: %s", data)
	}
	key := backuptest.AuthorizedKey(host.UserKey)
	resp, data := f.do(t, "PUT", "/api/backup-repositories/earlier/credential", `{"credential":{"sshKey":"`+key+` a-comment"},"check":true}`)
	if got := decode[backupBody](t, data); resp.StatusCode != http.StatusOK || got.Credential == nil || got.Credential.SSHKey != key {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	if r, _ := f.data.BackupRepository(ctx, "earlier"); !r.Credential.IsZero() {
		t.Fatalf("a checked change was stored: %+v", r)
	}
	resp, data = f.do(t, "PUT", "/api/backup-repositories/earlier/credential", `{"credential":{"githubApp":"sample-org"}}`)
	assertRefusal(t, resp.StatusCode, data, 422, KindBackupCheckFailed, "credential", "an SSH URL takes an SSH key as its credential, not a GitHub App")
	for _, tc := range []struct{ body, message string }{
		{`{}`, "credential is required"},
		{`{"credential":null}`, "credential is required"},
		{`{"credential":{}}`, "a credential names exactly one of githubApp and sshKey"},
		{`{"credential":{"sshKey":"k"},"extra":1}`, `the body must be one JSON object with only the route's members: json: unknown field "extra"`},
	} {
		resp, data := f.do(t, "PUT", "/api/backup-repositories/earlier/credential", tc.body)
		assertRefusal(t, resp.StatusCode, data, 400, "invalid-request", "", tc.message)
	}
	resp, data = f.do(t, "PUT", "/api/backup-repositories/absent/credential", `{"credential":{"sshKey":"`+key+`"}}`)
	assertRefusal(t, resp.StatusCode, data, 404, KindUnknownBackupRepository, "", "no registered backup repository has this id")
	resp, data = f.do(t, "PUT", "/api/backup-repositories/earlier/credential", `{"credential":{"sshKey":"`+key+`"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	if r, _ := f.data.BackupRepository(ctx, "earlier"); r.Credential.Key != key {
		t.Fatalf("not stored: %+v", r)
	}

	_, data = f.do(t, "GET", "/api/credentials", "")
	want := `{"githubApps":[{"name":"sample-org","server":"https://git.example.invalid","hosts":["local"]}],"sshKeys":[{"name":"` + backuptest.UserKeyName + `","fingerprint":"` + ssh.FingerprintSHA256(host.UserKey) + `","publicKey":"` + key + `","hosts":["local"]}],"sshAgent":null}`
	if strings.TrimSpace(string(data)) != want {
		t.Fatalf("%s\nwant %s", data, want)
	}
	source.Socket = host.ServeAgent(t, sshagent.NewKeyring())
	if _, data = f.do(t, "GET", "/api/credentials", ""); !strings.Contains(string(data), `"sshKeys":[],"sshAgent":null`) {
		t.Fatalf("an empty agent: %s", data)
	}
	source.Socket = filepath.Join(t.TempDir(), "absent.sock")
	if _, data = f.do(t, "GET", "/api/credentials", ""); !strings.Contains(string(data), `"sshKeys":[],"sshAgent":"the SSH agent could not be reached"`) {
		t.Fatalf("no agent: %s", data)
	}
	f.hostOptions.Credentials = nil
	f.connectLocal(t)
	if _, data = f.do(t, "GET", "/api/credentials", ""); strings.TrimSpace(string(data)) != `{"githubApps":[],"sshKeys":[],"sshAgent":null}` {
		t.Fatalf("no source: %s", data)
	}
}

func TestCredentialChangeChecksAnEarlierBackupURLAsItWasStored(t *testing.T) {
	f := newFixture(t, nil)
	host := backuptest.New(t)
	if _, err := git.PlainInit(filepath.Join(host.Dir, "backups.git"), true); err != nil {
		t.Fatal(err)
	}
	source := &gitcreds.Source{Socket: host.AgentPath, KnownHosts: []string{host.KnownHosts}}
	f.hostOptions.Backups = &backups.Repositories{Credentials: source}
	f.hostOptions.Credentials = source
	f.connectLocal(t)
	f.server.opts.Backups = &backuprepos.Registry{Data: f.data, HostCheck: f.server.opts.Hosts.CheckBackupRepository}
	saved, err := url.Parse(host.URL("backups.git"))
	if err != nil {
		t.Fatal(err)
	}
	saved.User = url.UserPassword("git", "earlier-password")
	key := backuptest.AuthorizedKey(host.UserKey)
	credential := `{"sshKey":"` + key + `"}`
	resp, body := f.do(t, http.MethodPost, "/api/backup-repositories", `{"name":"Earlier","url":"`+saved.String()+`","credential":`+credential+`}`)
	assertRefusal(t, resp.StatusCode, body, 422, "backup-repository-check-failed", "url", "the URL must not hold a password: Menagerie's credentials come from the SSH agent or the GitHub App")
	if _, err := f.data.RegisterBackupRepository(t.Context(), store.BackupRepository{Name: "Earlier", URL: saved.String()}); err != nil {
		t.Fatal(err)
	}
	resp, body = f.do(t, http.MethodPut, "/api/backup-repositories/earlier/credential", `{"credential":`+credential+`}`)
	got := decode[backupBody](t, body)
	if resp.StatusCode != 200 || got.Credential == nil || got.Credential.SSHKey != key || strings.Contains(string(body), "earlier-password") {
		t.Fatalf("credential change: %d %s", resp.StatusCode, body)
	}
}
