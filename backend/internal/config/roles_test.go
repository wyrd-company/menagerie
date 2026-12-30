package config

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

func TestAddHostConfigurationStartsAnAgent(t *testing.T) {
	block := strings.Replace(
		repoFile(t, "web/src/hosts/controller-config.yml"),
		"CONTROLLER_FINGERPRINT", fmt.Sprintf("%q", sampleHostKey), 1,
	)
	check := func(t *testing.T, document, workspaces, wyrwood string) {
		t.Helper()
		cfg, err := Parse([]byte(document))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.IsController() || !cfg.IsAgent() || cfg.Controller.HostKey != sampleHostKey || cfg.Controller.HostPort() != "controller.example:8022" {
			t.Fatalf("expected the configured agent and controller, got %+v", cfg.Controller)
		}
		if cfg.WorkspaceRoot != workspaces || cfg.WyrwoodDirectory != wyrwood {
			t.Fatalf("got workspace and Wyrwood paths %q, %q", cfg.WorkspaceRoot, cfg.WyrwoodDirectory)
		}
	}
	t.Run("New machine", func(t *testing.T) {
		check(t, repoFile(t, "web/src/hosts/agent-config.yml")+block, "/path/to/workspaces", "/run/wyrwood")
	})
	t.Run("Existing Menagerie install", func(t *testing.T) {
		var existing map[string]any
		if err := yaml.Unmarshal([]byte(repoFile(t, "deploy/config.yml")), &existing); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"oidc", "listen", "agents", "template-versions", "alerts"} {
			delete(existing, key)
		}
		rest, err := yaml.Marshal(existing)
		if err != nil {
			t.Fatal(err)
		}
		check(t, string(rest)+block, "/srv/menagerie/workspaces", "/run/wyrwood")
	})
}

var (
	controllerAlone = `oidc:
  issuer: https://id.example.test
  client-id: example-client
  redirect-url: https://menagerie.example.test/auth/callback
`
	agentAlone = `workspace-root: /srv/workspaces/
wyrwood-directory: /run/wyrwood
controller:
  address: ssh://menagerie.example.test:8022
  host-key: ` + sampleHostKey + `
  name: build-host
`
)

func TestTheKeysDecideTheRoles(t *testing.T) {
	for name, c := range map[string]struct {
		document          string
		controller, agent bool
		listen, socket    string
	}{
		"both":       {valid, true, true, DefaultListen, DefaultTemplateSocket},
		"controller": {controllerAlone, true, false, DefaultListen, ""},
		"agent":      {agentAlone, false, true, "", DefaultTemplateSocket},
		"merged":     {"<<: {workspace-root: /srv/workspaces, wyrwood-directory: /run/wyrwood}\n" + controllerAlone, true, true, DefaultListen, DefaultTemplateSocket},
	} {
		cfg, err := Parse([]byte(c.document))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if cfg.IsController() != c.controller || cfg.IsAgent() != c.agent {
			t.Errorf("%s: a controller %t, an agent %t", name, cfg.IsController(), cfg.IsAgent())
		}
		if cfg.Listen != c.listen || cfg.TemplateService.Socket != c.socket {
			t.Errorf("%s: it listens at %q, the template service at %q", name, cfg.Listen, cfg.TemplateService.Socket)
		}
	}
}

func TestADocumentWithoutARoleIsRefused(t *testing.T) {
	for _, document := range []string{"listen: :8080\n", "wyrwood-directory: /run/wyrwood\n", "{}\n", "~\n", "controller:\n  address: ssh://menagerie.example.test\n"} {
		if _, err := Parse([]byte(document)); err == nil || err.Error() != "the document gives this process no role: oidc makes it the controller, and workspace-root an agent" {
			t.Errorf("%q: %v", document, err)
		}
	}
}

// A key that lost its value keeps the role, and the start fails for that key.
func TestAKeyWithoutAValueKeepsItsRole(t *testing.T) {
	for _, c := range []struct{ document, want string }{
		{"oidc:\n" + strings.Split(agentAlone, "controller:")[0], "oidc.issuer is required"},
		{"oidc: ~\n", "oidc.issuer is required"},
		{controllerAlone + "workspace-root:\n", "workspace-root is required"},
		{controllerAlone + "workspace-root: ''\n", "workspace-root is required"},
		{strings.Split(agentAlone, "controller:")[0] + "controller:\n", "controller is required in an agent without oidc"},
	} {
		if _, err := Parse([]byte(c.document)); err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "is a key of") {
			t.Errorf("%q: %v, not %q", c.document, err, c.want)
		}
	}
}

func TestAKeyOfTheOtherRoleIsRefusedByName(t *testing.T) {
	refused := func(document, key, want string) {
		t.Helper()
		for _, value := range []string{"", " {}", " sample"} {
			if _, err := Parse([]byte(document + key + ":" + value + "\n")); err == nil {
				t.Errorf("%s:%s is accepted", key, value)
			} else if value == "" && !slices.Contains(strings.Split(err.Error(), "\n"), want) {
				t.Errorf("%s: %v, not %q", key, err, want)
			}
		}
	}
	for _, key := range controllerKeys {
		if key != controllerRole {
			refused(agentAlone, key, key+" is a key of the controller, and without oidc this process is only an agent")
		}
	}
	for _, key := range agentKeys {
		switch key {
		case agentRole:
		case "controller":
			refused(controllerAlone, key, "controller is for an agent alone: with oidc this process is the controller")
			refused(valid, key, "controller is for an agent alone: with oidc this process is the controller")
		default:
			refused(controllerAlone, key, key+" is a key of an agent, and without workspace-root this process is only the controller")
		}
	}
}

// The parser, the design's table and the schema have the same keys for each role.
func TestEachKeyHasOneRole(t *testing.T) {
	var fields []string
	for i := range reflect.TypeFor[Config]().NumField() {
		if f := reflect.TypeFor[Config]().Field(i); f.IsExported() {
			fields = append(fields, f.Tag.Get("yaml"))
		}
	}
	all := slices.Concat(controllerKeys, agentKeys, sharedKeys)
	if a, b := slices.Sorted(slices.Values(all)), slices.Sorted(slices.Values(fields)); !slices.Equal(a, b) {
		t.Errorf("the roles have the keys %v, and the document %v", a, b)
	}

	var design struct {
		Proposed struct {
			Roles string `yaml:"roles"`
		} `yaml:"proposed-design"`
	}
	if err := yaml.Unmarshal([]byte(repoFile(t, "docs/technical-designs/controller-and-agents.yml")), &design); err != nil {
		t.Fatal(err)
	}
	schema := loadSchema(t)
	for _, role := range []struct {
		name, by string
		keys     []string
	}{{"Controller", controllerRole, controllerKeys}, {"Agent", agentRole, agentKeys}} {
		row := regexp.MustCompile(`(?m)^\| ` + role.name + ` \| (.*) \|$`).FindStringSubmatch(design.Proposed.Roles)
		if row == nil {
			t.Fatalf("the design has no row for %s", role.name)
		}
		var designed, needing []string
		for _, key := range strings.Split(row[1], ", ") {
			designed = append(designed, strings.Trim(key, "`"))
		}
		for key, needs := range schema.DependentRequired {
			if slices.Contains(needs, role.by) {
				needing = append(needing, key)
			}
		}
		want := slices.Sorted(slices.Values(slices.Concat(role.keys, sharedKeys)))
		if got := slices.Sorted(slices.Values(designed)); !slices.Equal(got, want) {
			t.Errorf("%s has the keys %v in the design, and %v here", role.name, got, want)
		}
		if got := slices.Sorted(slices.Values(slices.Concat(needing, sharedKeys, []string{role.by}))); !slices.Equal(got, want) {
			t.Errorf("%s has the keys %v in the schema, and %v here", role.name, got, want)
		}
	}
}

func TestParseController(t *testing.T) {
	for address, want := range map[string]string{
		"ssh://menagerie.example.test:8022": "menagerie.example.test:8022",
		"ssh://menagerie.example.test":      "menagerie.example.test:22",
		"ssh://192.0.2.1":                   "192.0.2.1:22",
		`"ssh://[2001:db8::1]"`:             "[2001:db8::1]:22",
		`"ssh://[2001:db8::1]:8022"`:        "[2001:db8::1]:8022",
	} {
		cfg, err := Parse([]byte(strings.Replace(agentAlone, "ssh://menagerie.example.test:8022", address, 1)))
		if err != nil {
			t.Errorf("%s: %v", address, err)
			continue
		}
		if got := cfg.Controller.HostPort(); got != want || cfg.Controller.HostKey != sampleHostKey || cfg.Controller.Name != "build-host" {
			t.Errorf("%s: %s, %+v", address, got, cfg.Controller)
		}
	}
	if cfg, err := Parse([]byte(strings.Replace(agentAlone, "  name: build-host\n", "", 1))); err != nil || cfg.Controller.Name != "" {
		t.Errorf("without a name: %+v, %v", cfg, err)
	}
}

func TestControllerErrors(t *testing.T) {
	address, hostKey, name := "ssh://menagerie.example.test:8022", "  host-key: "+sampleHostKey+"\n", "name: build-host"
	for _, c := range []struct{ name, was, is, want string }{
		{"no section", agentAlone[strings.Index(agentAlone, "controller:"):], "", "controller is required in an agent without oidc"},
		{"empty section", agentAlone[strings.Index(agentAlone, "controller:"):], "controller: {}\n", "controller.address is required\ncontroller.host-key is required"},
		{"no address", "  address: " + address + "\n", "", "controller.address is required"},
		{"no scheme", address, "menagerie.example.test:8022", "controller.address must be ssh://host[:port]"},
		{"another scheme", address, "https://menagerie.example.test", "controller.address must be ssh://host[:port]"},
		{"a user", address, "ssh://agent@menagerie.example.test", "controller.address must be ssh://host[:port]"},
		{"a path", address, "ssh://menagerie.example.test/agents", "controller.address must be ssh://host[:port]"},
		{"no such port", address, "ssh://menagerie.example.test:70000", "controller.address must be ssh://host[:port]"},
		{"no host key", hostKey, "", "controller.host-key is required"},
		{"a public key", sampleHostKey, "ssh-ed25519", "controller.host-key must be the SHA256 fingerprint"},
		{"no host's name", name, "name: build host", "controller.name must be"},
		{"a long name", name, "name: " + strings.Repeat("a", 129), "controller.name must be"},
		{"unknown member", name, "names: build-host", "controller has no field names"},
	} {
		document := strings.Replace(agentAlone, c.was, c.is, 1)
		if document == agentAlone {
			t.Fatalf("%s changes nothing", c.name)
		}
		if _, err := Parse([]byte(document)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, not %q", c.name, err, c.want)
		}
	}
}

// The release before had one role, with both keys. Its configuration still gives both.
func TestTheExampleConfigurationHasBothRoles(t *testing.T) {
	cfg, err := Parse([]byte(repoFile(t, "deploy/config.yml")))
	if err != nil || !cfg.IsController() || !cfg.IsAgent() {
		t.Errorf("%v, %v", fmt.Sprint(cfg != nil), err)
	}
}

// An editor that checks the document against the schema accepts and refuses the same roles.
func TestTheSchemaDecidesTheRolesAlike(t *testing.T) {
	compiler := jsonschema.NewCompiler()
	schema, err := compiler.Compile("../../../docs/specifications/configuration.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	examples := map[string]string{"listen": ":8080", "agents": "{listen: ':8022'}", "template-versions": "{every: 1h}", "alerts": "{webhook: https://hooks.example.test}",
		"wyrwood-directory": "/run/wyrwood", "template-service": "{socket: /run/sample.sock}", "runner-image": "alpine:3.22",
		"registry-credentials": "{kv-mount: kv, registries: [{registry: ghcr.io, path: sample}]}", "local-env": "[TZ]", "job-limits": "{default: 1h}",
		"workspace-socket": "{folder: /srv/sockets}", "auto-commit": "{every: 1h}", "github-apps": "[{name: sample, app-id: 1, transit-key: sample}]",
		"github-app": "{app-id: 1, transit-key: sample}", "provisioning": "{readiness-wait: 1m}", "workspace-repository": "git@example.test:sample.git",
		"controller": "{address: ssh://menagerie.example.test, host-key: '" + sampleHostKey + "'}"}
	documents := []string{valid, controllerAlone, agentAlone, "listen: :8080\n", valid + "controller: " + examples["controller"] + "\n", strings.Split(agentAlone, "controller:")[0],
		controllerAlone + "workspace-root: /srv/workspaces\n"}
	for _, key := range slices.Concat(controllerKeys, agentKeys, sharedKeys) {
		if key == controllerRole || key == agentRole {
			continue
		}
		value, ok := examples[key]
		if !ok {
			t.Fatalf("the test has no value for %s", key)
		}
		for _, document := range []string{controllerAlone, agentAlone} {
			if !strings.Contains("\n"+document, "\n"+key+":") {
				documents = append(documents, document+key+": "+value+"\n")
			}
		}
	}
	accepted := 0
	for _, document := range documents {
		var value any
		if err := yaml.Unmarshal([]byte(document), &value); err != nil {
			t.Fatal(err)
		}
		_, parsed := Parse([]byte(document))
		if validated := schema.Validate(value); (parsed == nil) != (validated == nil) {
			t.Errorf("%s\nthe parser says %v, and the schema %v", document, parsed, validated)
		}
		if parsed == nil {
			accepted++
		}
	}
	// The three first, and each document whose last key is of a role that it has, or of both.
	if want := 3 + len(controllerKeys) - 1 + len(agentKeys) - 3 + 2*len(sharedKeys); accepted != want {
		t.Errorf("%d documents are accepted, not %d", accepted, want)
	}
}
