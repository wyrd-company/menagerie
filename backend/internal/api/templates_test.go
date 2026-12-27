package api

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templatecheck"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

const kitAddress = "https://git.example.invalid/example-org/kit"

// templateService plays the template service for one repository at
// 1.0.0 and 1.1.0; without definition, a version's files have no
// devcontainer definition.
type templateService struct {
	down       bool
	definition map[string]bool
}

func (s *templateService) ReadAddress(_ context.Context, address string) (*templates.Address, error) {
	if s.down {
		return nil, &templates.UnavailableError{Err: errors.New("no socket")}
	}
	base, ref, _ := strings.Cut(strings.TrimPrefix(address, "https://"), "@")
	base = "https://" + base
	if base != kitAddress {
		return nil, &templates.Error{Status: 400, Kind: "invalid-address", Message: "the address is not a remote Git address"}
	}
	read := &templates.Address{Source: kitAddress, Base: kitAddress, URL: kitAddress}
	if ref != "" {
		read.Reference = &ref
	}
	return read, nil
}

func (s *templateService) ListVersions(context.Context, string, *templates.Credential) (*templates.Versions, error) {
	return &templates.Versions{Source: kitAddress, Versions: []templates.Version{
		{Version: "1.0.0", Tag: "1.0.0", Commit: commitOf("1.0.0")}, {Version: "1.1.0", Tag: "1.1.0", Commit: commitOf("1.1.0")},
	}}, nil
}

func (s *templateService) Check(_ context.Context, _, ref string, _ *templates.Credential) (*templates.Checked, error) {
	return &templates.Checked{Source: kitAddress, Commit: commitOf(ref), Definition: s.definition[ref]}, nil
}

func (s *templateService) CheckSince(ctx context.Context, address, ref, _ string, credential *templates.Credential) (*templates.Checked, error) {
	return s.Check(ctx, address, ref, credential)
}

// commitOf is the fixture's commit of a ref: a full object id.
func commitOf(ref string) string { return fmt.Sprintf("%x", sha1.Sum([]byte(ref))) }

func templateFixture(t *testing.T) (*fixture, *templateService) {
	t.Helper()
	f := newFixture(t, nil)
	service := &templateService{definition: map[string]bool{"1.0.0": true, "1.1.0": true}}
	f.hostOptions.Templates = templatecheck.Checks{Templates: service}
	f.connectLocal(t)
	f.server.opts.Registry = &registry.Registry{Data: f.data, Hosts: f.server.opts.Hosts, Root: f.server.opts.Root}
	f.server.opts.AppliedRecord = registry.Join
	return f, service
}

type templateBody struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Address        string   `json:"address"`
	CurrentVersion string   `json:"currentVersion"`
	RunnerImage    *string  `json:"runnerImage"`
	Workspaces     []string `json:"workspaces"`
}

type checkBody struct {
	Error struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
		Check   string `json:"check"`
	} `json:"error"`
}

func TestATemplateIsRegisteredListedEditedAndRemovedThroughTheAPI(t *testing.T) {
	f, _ := templateFixture(t)
	resp, data := f.do(t, "POST", "/api/templates", `{"name":"Sample kit","address":"`+kitAddress+`@1.0.0","runnerImage":"alpine:3.22"}`)
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("Location") != "/api/templates/sample-kit" {
		t.Fatalf("%d %s %s", resp.StatusCode, resp.Header.Get("Location"), data)
	}
	created := decode[templateBody](t, data)
	if created.ID != "sample-kit" || created.Address != kitAddress || created.CurrentVersion != "1.0.0" || *created.RunnerImage != "alpine:3.22" || len(created.Workspaces) != 0 {
		t.Fatalf("%s", data)
	}
	resp, data = f.do(t, "POST", "/api/templates", `{"name":"Another kit","address":"`+kitAddress+`"}`)
	assertRefusal(t, resp.StatusCode, data, 409, "template-exists", "", "this template is registered already, as Sample kit (sample-kit)")
	resp, data = f.do(t, "PATCH", "/api/templates/sample-kit", `{"name":"A kit","runnerImage":null}`)
	if edited := decode[templateBody](t, data); resp.StatusCode != 200 || edited.Name != "A kit" || edited.RunnerImage != nil || edited.Address != kitAddress {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	if _, err := f.data.RegisterTemplate(context.Background(), store.Template{ID: "zulu", Name: "A kit", Address: "gh:o/z", Source: "gh:o/z", CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.RegisterTemplate(context.Background(), store.Template{ID: "alpha-kit", Name: "Zeta kit", Address: "gh:o/a", Source: "gh:o/a", CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}, nil); err != nil {
		t.Fatal(err)
	}
	_, data = f.do(t, "GET", "/api/templates", "")
	var list struct{ Templates []templateBody }
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, tpl := range list.Templates {
		ids = append(ids, tpl.ID)
	}
	if strings.Join(ids, ",") != "sample-kit,zulu,alpha-kit" {
		t.Fatalf("not by name, then by id: %s", data)
	}
	resp, _ = f.do(t, "DELETE", "/api/templates/zulu", "")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete %d", resp.StatusCode)
	}
	for _, path := range []string{"/api/templates/zulu"} {
		resp, data = f.do(t, "DELETE", path, "")
		assertRefusal(t, resp.StatusCode, data, 404, "unknown-template", "", "no registered template has this id")
		resp, data = f.do(t, "PATCH", path, `{"name":"x"}`)
		assertRefusal(t, resp.StatusCode, data, 404, "unknown-template", "", "no registered template has this id")
		resp, data = f.do(t, "POST", path+"/upgrades", `{"version":"1.1.0"}`)
		assertRefusal(t, resp.StatusCode, data, 404, "unknown-template", "", "no registered template has this id")
	}
}

func TestARegistrationRefusalNamesItsCheckAndNeverTheAddress(t *testing.T) {
	f, service := templateFixture(t)
	password := "https://sample-user:sample-password@git.example.invalid/example-org/kit"
	// These envelopes come from the last release's registry checks and API
	// mapping (f3f70d4), with the template service now reached through a session.
	for _, c := range []struct {
		body, kind, check, message string
		status                     int
	}{
		{`{"name":"Kit","address":"/srv/kit"}`, "template-check-failed", "address", "the address is refused: the address is not a remote Git address", 422},
		{`{"name":"Kit","address":"` + password + `"}`, "template-check-failed", "address", "the address is refused: the address is not a remote Git address", 422},
		{`{"name":"Kit","address":"` + kitAddress + `@main"}`, "template-check-failed", "version", "the address's ref is not a version's tag: a version is a tag MAJOR.MINOR.PATCH, with an optional leading v", 422},
		{`{"name":"","address":"` + kitAddress + `"}`, "invalid-request", "", "name must be one line of 1 to 100 characters", 400},
		{`{"name":"Kit","address":"` + kitAddress + `","runnerImage":"Not An Image!"}`, "invalid-request", "", "runnerImage must be an image reference such as alpine:3.22", 400},
		{`{"name":"Kit"}`, "invalid-request", "", "name and address are required", 400},
		{`{"name":"Kit","address":"` + kitAddress + `","extra":1}`, "invalid-request", "", `the body must be one JSON object with only the route's members: json: unknown field "extra"`, 400},
		{`{"name":"Kit","address":5}`, "invalid-request", "", "the body must be one JSON object with only the route's members: member address has the wrong type", 400},
		{`["` + password + `"]`, "invalid-request", "", "the body must be one JSON object with only the route's members: member  has the wrong type", 400},
		{`{"name":"Kit","address":"` + kitAddress + `"} {}`, "invalid-request", "", "request body must hold exactly one JSON document", 400},
	} {
		resp, data := f.do(t, "POST", "/api/templates", c.body)
		assertRefusal(t, resp.StatusCode, data, c.status, c.kind, c.check, c.message)
	}
	service.definition["1.1.0"] = false
	resp, data := f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`"}`)
	assertRefusal(t, resp.StatusCode, data, 422, "template-check-failed", "definition", "the template's files at version 1.1.0 have no .devcontainer/devcontainer.json")
	service.down = true
	resp, data = f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`"}`)
	assertRefusal(t, resp.StatusCode, data, 503, "template-service-unavailable", "", "the template service could not be reached or failed the request; try again")
	if templates, _ := f.data.Templates(context.Background()); len(templates) != 0 {
		t.Fatalf("a refused template was recorded: %+v", templates)
	}
}

func TestATemplateUpgradesOnlyToANewerVersionItsChecksPass(t *testing.T) {
	f, service := templateFixture(t)
	if resp, data := f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`@1.0.0"}`); resp.StatusCode != 201 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	for _, version := range []string{"1.0.0", "0.9.0", "2.0.0", "main"} {
		resp, data := f.do(t, "POST", "/api/templates/kit/upgrades", `{"version":"`+version+`"}`)
		assertRefusal(t, resp.StatusCode, data, 409, "version-not-newer", "", "the version is not a found version of the template newer than its current one, nor its current version while that version's tag has moved; check the template's versions to find new ones")
	}
	service.definition["1.1.0"] = false
	resp, data := f.do(t, "POST", "/api/templates/kit/upgrades", `{"version":"1.1.0"}`)
	if body := decode[checkBody](t, data); resp.StatusCode != 422 || body.Error.Kind != "template-check-failed" || body.Error.Check != "definition" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	service.definition["1.1.0"] = true
	resp, data = f.do(t, "POST", "/api/templates/kit/upgrades", `{"version":"1.1.0"}`)
	if upgraded := decode[templateBody](t, data); resp.StatusCode != 200 || upgraded.CurrentVersion != "1.1.0" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	if tpl, _ := f.data.Template(context.Background(), "kit"); tpl.CurrentCommit != commitOf("1.1.0") || tpl.CurrentTag != "1.1.0" {
		t.Fatalf("%+v", tpl)
	}
	resp, data = f.do(t, "POST", "/api/templates/kit/upgrades", `{}`)
	if body := decode[checkBody](t, data); resp.StatusCode != 400 || body.Error.Kind != "invalid-request" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
}

func TestAWorkspaceListedForTheFirstTimeJoinsItsTemplateWhichItsUseKeeps(t *testing.T) {
	f, _ := templateFixture(t)
	if resp, data := f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`"}`); resp.StatusCode != 201 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	folder := filepath.Join(f.root, "delta")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	record := `{"applications":[{"target":".","template":"` + kitAddress + `@1.0.0","source":"` + kitAddress + `","commit":"` + commitOf("1.0.0") + `"}]}`
	if err := os.WriteFile(filepath.Join(folder, applied.FileName), []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
	_, data := f.do(t, "GET", "/api/workspaces", "")
	if !strings.Contains(string(data), `"template":{"id":"kit","name":"Kit"},"backupRepository":null,"appliedVersion":"1.0.0","appliedCommit":"`+commitOf("1.0.0")+`","needsUpgrade":true,"name":"delta"`) || !strings.Contains(string(data), `"template":null,"backupRepository":null,"appliedVersion":null,"appliedCommit":null,"needsUpgrade":false,"name":"alpha"`) {
		t.Fatalf("%s", data)
	}
	resp, data := f.do(t, "DELETE", "/api/templates/kit", "")
	assertRefusal(t, resp.StatusCode, data, 409, "template-in-use", "", "the template is used by workspace delta; delete those workspaces first")
	_, data = f.do(t, "GET", "/api/templates", "")
	if !strings.Contains(string(data), `"workspaces":["delta"]`) {
		t.Fatalf("%s", data)
	}
}

// With check, registration and a template's upgrade run their checks and
// refuse as they do, answer 200 with the template they would store, with
// no Location, and store nothing; check must be a boolean.
func TestACheckRegistersAndUpgradesNothing(t *testing.T) {
	f, service := templateFixture(t)
	ctx := context.Background()
	resp, data := f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`@1.0.0","check":true}`)
	if checked := decode[templateBody](t, data); resp.StatusCode != 200 || checked.ID != "kit" || checked.CurrentVersion != "1.0.0" || checked.Address != kitAddress {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	if location := resp.Header.Get("Location"); location != "" {
		t.Fatalf("a check answered Location %s", location)
	}
	if list, _ := f.data.Templates(ctx); len(list) != 0 {
		t.Fatalf("a check stored %+v", list)
	}
	service.definition["1.0.0"] = false
	resp, data = f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`@1.0.0","check":true}`)
	if body := decode[checkBody](t, data); resp.StatusCode != 422 || body.Error.Check != "definition" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	service.definition["1.0.0"] = true
	if resp, data := f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`@1.0.0","check":false}`); resp.StatusCode != 201 || resp.Header.Get("Location") != "/api/templates/kit" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	resp, data = f.do(t, "POST", "/api/templates", `{"name":"Again","address":"`+kitAddress+`","check":true}`)
	if body := decode[checkBody](t, data); resp.StatusCode != 409 || body.Error.Kind != "template-exists" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	resp, data = f.do(t, "POST", "/api/templates/kit/upgrades", `{"version":"1.1.0","check":true}`)
	if checked := decode[templateBody](t, data); resp.StatusCode != 200 || checked.CurrentVersion != "1.1.0" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	if tpl, _ := f.data.Template(ctx, "kit"); tpl.CurrentVersion != "1.0.0" {
		t.Fatalf("a check stored %+v", tpl)
	}
	resp, data = f.do(t, "POST", "/api/templates/kit/upgrades", `{"version":"1.0.0","check":true}`)
	if body := decode[checkBody](t, data); resp.StatusCode != 409 || body.Error.Kind != "version-not-newer" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	for _, body := range []string{
		`{"name":"Kit","address":"` + kitAddress + `","check":"yes"}`,
		`{"name":"Kit","address":"` + kitAddress + `","check":null,"other":1}`,
	} {
		resp, data := f.do(t, "POST", "/api/templates", body)
		if decoded := decode[checkBody](t, data); resp.StatusCode != 400 || decoded.Error.Kind != "invalid-request" {
			t.Fatalf("%s: %d %s", body, resp.StatusCode, data)
		}
	}
	if resp, data := f.do(t, "POST", "/api/templates/kit/upgrades", `{"version":"1.1.0","check":1}`); resp.StatusCode != 400 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
}

type versionsBody struct {
	templateBody
	NewestVersion *string `json:"newestVersion"`
	Versions      []struct {
		Version, Tag, Commit string
	} `json:"versions"`
	CurrentMoved bool `json:"currentMoved"`
	LastCheck    *struct {
		At      time.Time `json:"at"`
		Failure *string   `json:"failure"`
	} `json:"lastCheck"`
}

// A check on request answers the template with its check's record: the
// versions found, the newest, and the time with no failure; while the
// template service is down it answers 200 too, with the failure recorded
// and the found versions kept. An unknown template is 404.
func TestACheckOnRequestAnswersTheTemplateWhateverTheOutcome(t *testing.T) {
	f, _ := templateFixture(t)
	if resp, data := f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`@1.0.0"}`); resp.StatusCode != 201 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	resp, data := f.do(t, "POST", "/api/templates/kit/version-checks", "")
	checked := decode[versionsBody](t, data)
	if resp.StatusCode != 200 || checked.NewestVersion == nil || *checked.NewestVersion != "1.1.0" || len(checked.Versions) != 2 ||
		checked.Versions[1].Tag != "1.1.0" || checked.CurrentVersion != "1.0.0" || checked.CurrentMoved ||
		checked.LastCheck == nil || checked.LastCheck.Failure != nil || time.Since(checked.LastCheck.At) > time.Minute {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	// The template service is down: no socket answers.
	f.hostOptions.Templates.Templates = templates.New(filepath.Join(t.TempDir(), "absent.sock"))
	f.connectLocal(t)
	resp, data = f.do(t, "POST", "/api/templates/kit/version-checks", "")
	down := decode[versionsBody](t, data)
	if resp.StatusCode != 200 || down.LastCheck == nil || down.LastCheck.Failure == nil || *down.LastCheck.Failure != "template-service-unavailable" ||
		len(down.Versions) != 2 || *down.NewestVersion != "1.1.0" || down.LastCheck.At.Before(checked.LastCheck.At) {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	if strings.Contains(string(data), "absent.sock") {
		t.Fatalf("the answer names the socket: %s", data)
	}
	_, data = f.do(t, "GET", "/api/templates", "")
	if !strings.Contains(string(data), `"failure":"template-service-unavailable"`) {
		t.Fatalf("the list does not show the failure: %s", data)
	}
	resp, data = f.do(t, "POST", "/api/templates/absent/version-checks", "")
	if body := decode[checkBody](t, data); resp.StatusCode != 404 || body.Error.Kind != KindUnknownTemplate {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
}

// Each workspace shows its applied version and commit, and that it needs an
// upgrade while its template's current version is newer; an unknown
// version never needs one. A folder listed for the first time takes the
// version whose tag is at its record's commit, whatever the record's ref
// says, else an unknown version with the commit.
func TestTheWorkspaceListShowsAppliedVersionsAndUpgrades(t *testing.T) {
	f, _ := templateFixture(t)
	ctx := context.Background()
	for name, at := range map[string][2]string{
		"delta":   {"1.0.0", commitOf("1.0.0")},
		"echo":    {"main", commitOf("echo")},
		"foxtrot": {"8.0.0", commitOf("1.0.0")},
	} {
		folder := filepath.Join(f.root, name)
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
		record := `{"applications":[{"target":".","template":"` + kitAddress + `@` + at[0] + `","source":"` + kitAddress + `","commit":"` + at[1] + `"}]}`
		if err := os.WriteFile(filepath.Join(folder, applied.FileName), []byte(record), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if resp, data := f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`@1.0.0"}`); resp.StatusCode != 201 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	type row struct {
		Name           string  `json:"name"`
		AppliedVersion *string `json:"appliedVersion"`
		AppliedCommit  *string `json:"appliedCommit"`
		NeedsUpgrade   bool    `json:"needsUpgrade"`
	}
	list := func() map[string]row {
		_, data := f.do(t, "GET", "/api/workspaces", "")
		var body struct{ Workspaces []row }
		if err := json.Unmarshal(data, &body); err != nil {
			t.Fatal(err)
		}
		out := map[string]row{}
		for _, r := range body.Workspaces {
			out[r.Name] = r
		}
		return out
	}
	rows := list()
	if r := rows["delta"]; r.AppliedVersion == nil || *r.AppliedVersion != "1.0.0" || *r.AppliedCommit != commitOf("1.0.0") || r.NeedsUpgrade {
		t.Fatalf("%+v", r)
	}
	for _, name := range []string{"echo", "foxtrot"} {
		want := map[string]string{"echo": commitOf("echo"), "foxtrot": commitOf("1.0.0")}[name]
		if r := rows[name]; r.AppliedVersion != nil || r.AppliedCommit == nil || *r.AppliedCommit != want || r.NeedsUpgrade {
			t.Fatalf("%s: %+v", name, r)
		}
	}
	if r := rows["alpha"]; r.AppliedVersion != nil || r.AppliedCommit != nil || r.NeedsUpgrade {
		t.Fatalf("%+v", r)
	}
	if resp, data := f.do(t, "POST", "/api/templates/kit/upgrades", `{"version":"1.1.0"}`); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	rows = list()
	if !rows["delta"].NeedsUpgrade || rows["echo"].NeedsUpgrade {
		t.Fatalf("%+v", rows)
	}
	if err := f.data.SetAppliedVersion(ctx, "delta", store.AppliedVersion{Version: "1.1.0", Commit: commitOf("1.1.0")}); err != nil {
		t.Fatal(err)
	}
	if r := list()["delta"]; r.NeedsUpgrade || *r.AppliedVersion != "1.1.0" {
		t.Fatalf("%+v", r)
	}
}

// acceptAll is a credential check that every credential passes.
type acceptAll struct{}

func (acceptAll) Fit(context.Context, string, store.Credential) error          { return nil }
func (acceptAll) Authenticate(context.Context, string, store.Credential) error { return nil }

const sampleTemplateKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBHK2Ry9R6NHMnm7k0aS9sH1cKXqXlCgS2tJ1x0m2Zq1"

func TestATemplatesCredentialIsRegisteredShownAndChanged(t *testing.T) {
	f, _ := templateFixture(t)
	f.hostOptions.Templates.Credentials = acceptAll{}
	f.hostOptions.Credentials = offeredCredentials{apps: []gitcreds.App{{Name: "sample-org"}}, keys: []gitcreds.Key{{PublicKey: sampleTemplateKey}}}
	f.connectLocal(t)
	resp, data := f.do(t, "POST", "/api/templates/addresses", `{"address":"`+kitAddress+`@1.0.0"}`)
	if resp.StatusCode != 200 || strings.TrimSpace(string(data)) != `{"url":"`+kitAddress+`"}` {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	resp, data = f.do(t, "POST", "/api/templates/addresses", `{"address":"./kit"}`)
	if body := decode[checkBody](t, data); resp.StatusCode != 422 || body.Error.Check != "address" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	resp, data = f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`","credential":{"githubApp":"sample-org","fingerprint":"SHA256:x"}}`)
	if body := decode[checkBody](t, data); resp.StatusCode != 400 || body.Error.Kind != "invalid-request" {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	resp, data = f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`","credential":{"githubApp":"sample-org"}}`)
	if resp.StatusCode != http.StatusCreated || !strings.Contains(string(data), `"credential":{"githubApp":"sample-org"}`) {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	resp, data = f.do(t, "PUT", "/api/templates/kit/credential", `{}`)
	if resp.StatusCode != 400 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	key := sampleTemplateKey
	resp, data = f.do(t, "PUT", "/api/templates/kit/credential", `{"credential":{"sshKey":"`+key+` sample-comment"},"check":true}`)
	if resp.StatusCode != 200 || !strings.Contains(string(data), `"sshKey":"`+key+`","fingerprint":"SHA256:`) {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	if _, data = f.do(t, "GET", "/api/templates", ""); !strings.Contains(string(data), `"credential":{"githubApp":"sample-org"}`) {
		t.Fatalf("a check changed the credential: %s", data)
	}
	resp, data = f.do(t, "PUT", "/api/templates/kit/credential", `{"credential":{"sshKey":"`+key+`"}}`)
	if resp.StatusCode != 200 || !strings.Contains(string(data), `"sshKey":"`+key+`"`) {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	resp, _ = f.do(t, "PUT", "/api/templates/absent/credential", `{"credential":{"sshKey":"`+key+`"}}`)
	if resp.StatusCode != 404 {
		t.Fatalf("absent %d", resp.StatusCode)
	}
	if _, err := f.data.RegisterTemplate(context.Background(), store.Template{ID: "zulu", Name: "Zulu", Address: "gh:o/z", Source: "gh:o/z", CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, data = f.do(t, "GET", "/api/templates", ""); !strings.Contains(string(data), `"id":"zulu","name":"Zulu","address":"gh:o/z","currentVersion":"1.0.0","runnerImage":null,"credential":null`) {
		t.Fatalf("an earlier template's credential: %s", data)
	}
}

// The template service and repository refusal mappings in f3f70d4 are
// also the HTTP contract when the service runs on an agent.
func TestTemplateServiceRefusalEnvelopesThroughSession(t *testing.T) {
	for _, tc := range []struct {
		name, remoteKind, check, message string
		remoteStatus, status             int
		duringRead                       bool
	}{
		{"missing repository", "template-not-found", "fetch", "the template could not be fetched: the Git host has no such repository", 422, 422, false},
		{"fetch refused", "template-resolve-failed", "fetch", "the template could not be fetched: the Git host refused or failed the request (template-resolve-failed)", 422, 422, false},
		{"invalid template", "template-invalid", "read", "the template could not be read: Toha refused its manifest or its folder is not in its repository", 422, 422, true},
		{"link leaves checkout", "unsafe-template-link", "read", "the template could not be read: its folder, or a symbolic link in it, leads outside its repository", 422, 422, true},
		{"service fault", "template-resolve-failed", "", "the template service could not be reached or failed the request; try again", 500, 503, false},
		{"no versions", "", "version", "the repository has no version: a version is a tag MAJOR.MINOR.PATCH, with an optional leading v", 0, 422, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			svc := agentTemplates("1.1.0")
			refusal := &templates.Error{Status: tc.remoteStatus, Kind: tc.remoteKind, Message: "private Git URL"}
			switch {
			case tc.remoteKind == "":
				svc.version = ""
			case tc.duringRead:
				svc.checkErr = refusal
			default:
				svc.listErr = refusal
			}
			c := hostController(t, f, nil, nil)
			connectHost(t, c, "local", agent.HostRequests{Templates: templatecheck.Checks{Templates: svc}}, nil, nil, nil)
			f.server.opts.Registry = &registry.Registry{Data: f.data, Hosts: c}
			resp, body := f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`"}`)
			kind := "template-check-failed"
			if tc.status == 503 {
				kind = "template-service-unavailable"
			}
			assertRefusal(t, resp.StatusCode, body, tc.status, kind, tc.check, tc.message)
		})
	}
}

func TestTemplateRouteRequestRefusals(t *testing.T) {
	f, _ := templateFixture(t)
	for _, tc := range []struct{ method, path, body, message string }{
		{"POST", "/api/templates/addresses", `{}`, "address is required"},
		{"PUT", "/api/templates/kit/credential", `{}`, "credential is required"},
		{"POST", "/api/templates/kit/upgrades", `{}`, "version is required"},
		{"PATCH", "/api/templates/kit", `{"runnerImage":3}`, "runnerImage must be a string or null"},
		{"POST", "/api/templates", "", "the body must be one JSON object with only the route's members: the body is empty"},
		{"POST", "/api/templates", "{]", "the body must be one JSON object with only the route's members: the body is not JSON"},
		{"POST", "/api/templates", `{"name":"Kit","address":"` + kitAddress + `","credential":{}}`, "a credential names exactly one of githubApp and sshKey"},
		{"POST", "/api/templates", `{"name":"Kit","address":"` + kitAddress + `","credential":{"sshKey":"k","fingerprint":"f"}}`, "a credential names githubApp or sshKey; fingerprint is the reply's"},
	} {
		resp, body := f.do(t, tc.method, tc.path, tc.body)
		assertRefusal(t, resp.StatusCode, body, 400, "invalid-request", "", tc.message)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"PUT", "/api/templates/kit/credential", `{"credential":{"githubApp":"missing"}}`},
		{"POST", "/api/templates/kit/version-checks", ""},
	} {
		resp, body := f.do(t, tc.method, tc.path, tc.body)
		assertRefusal(t, resp.StatusCode, body, 404, "unknown-template", "", "no registered template has this id")
	}
	resp, body := f.do(t, "POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`","credential":{"sshKey":"k"}}`)
	assertRefusal(t, resp.StatusCode, body, 422, "template-check-failed", "credential", "the SSH key is not a public key in authorized-keys form")
}

type changedTemplateService struct {
	templateService
	commit string
}

func (s changedTemplateService) Check(ctx context.Context, address, ref string, credential *templates.Credential) (*templates.Checked, error) {
	checked, err := s.templateService.Check(ctx, address, ref, credential)
	if err == nil {
		checked.Commit = s.commit
	}
	return checked, err
}

func TestTemplateVersionRefusalEnvelopesThroughSession(t *testing.T) {
	f, service := templateFixture(t)
	moved := commitOf("moved")
	f.hostOptions.Templates.Templates = &changedTemplateService{templateService: *service, commit: moved}
	f.hostOptions.Credentials = offeredCredentials{apps: []gitcreds.App{{Name: "kit-app"}}}
	f.hostOptions.Templates.Credentials = acceptAll{}
	f.connectLocal(t)
	assertMoved := func(method, path, request, version, remedy string) {
		t.Helper()
		resp, body := f.do(t, method, path, request)
		want := fmt.Sprintf("the tag of version %s moved after its versions were listed: it was at commit %s and is now at %s; %s", version, commitOf(version), moved, remedy)
		assertRefusal(t, resp.StatusCode, body, 422, "template-check-failed", "version", want)
	}
	const credential = `{"credential":{"githubApp":"kit-app"}}`
	assertMoved("POST", "/api/templates", `{"name":"Kit","address":"`+kitAddress+`@1.0.0"}`, "1.0.0", "register the template again")
	if _, err := f.data.RegisterTemplate(t.Context(), store.Template{
		Name: "Kit", Address: kitAddress, Source: kitAddress,
		CurrentVersion: "1.0.0", CurrentTag: "1.0.0", CurrentCommit: commitOf("1.0.0"), CheckedAt: time.Now(),
		Versions: []store.Version{{Version: "1.1.0", Tag: "1.1.0", Commit: commitOf("1.1.0")}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	assertMoved("PUT", "/api/templates/kit/credential", credential, "1.0.0", "change the credential again")
	assertMoved("POST", "/api/templates/kit/upgrades", `{"version":"1.1.0"}`, "1.1.0", "check the template's versions, then upgrade it again")
	f.hostOptions.Templates.Templates = agentTemplates("1.1.0")
	f.connectLocal(t)
	resp, body := f.do(t, "PUT", "/api/templates/kit/credential", credential)
	assertRefusal(t, resp.StatusCode, body, 422, "template-check-failed", "version", "the repository no longer has the tag 1.0.0 of the current version 1.0.0")
}
