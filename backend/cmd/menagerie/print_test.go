package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const printConfig = `workspace-root: /srv/sample/workspaces/
workspace-repository: git@example.test:example/workspaces.git
wyrwood-directory: /run/sample/./wyrwood
oidc:
  issuer: https://id.example.test
  client-id: sample-client
  redirect-url: https://menagerie.example.test/auth/callback
`

func TestPrintConfiguredWritesTheRolesAndTheCleanedPaths(t *testing.T) {
	agentAlone := strings.Split(printConfig, "oidc:")[0] + "controller:\n  address: ssh://menagerie.example.test\n  host-key: SHA256:" + strings.Repeat("a", 43) + "\n"
	controllerAlone := "oidc:" + strings.Split(printConfig, "oidc:")[1]
	for _, c := range []struct {
		document             string
		roles, root, wyrwood bool
		want                 string
	}{
		{printConfig, false, true, false, "/srv/sample/workspaces\n"},
		{printConfig, false, false, true, "/run/sample/wyrwood\n"},
		{printConfig, false, true, true, "/srv/sample/workspaces\n/run/sample/wyrwood\n"},
		{printConfig, true, false, false, "controller agent\n"},
		{agentAlone, true, true, false, "agent\n/srv/sample/workspaces\n"},
		// Nothing, and not the folder that it runs in.
		{controllerAlone, true, true, true, "controller\n\n\n"},
	} {
		path := filepath.Join(t.TempDir(), "config.yml")
		if err := os.WriteFile(path, []byte(c.document), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := printConfigured(&out, path, c.roles, c.root, c.wyrwood); err != nil {
			t.Fatal(err)
		}
		if out.String() != c.want {
			t.Errorf("roles %t root %t wyrwood %t printed %q, want %q, of\n%s", c.roles, c.root, c.wyrwood, out.String(), c.want, c.document)
		}
	}
}

func TestPrintConfiguredRefusesAnInvalidConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	invalid := strings.Replace(printConfig, "workspace-root: /srv/sample/workspaces/", "workspace-root: relative", 1)
	if err := os.WriteFile(path, []byte(invalid), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printConfigured(&out, path, true, true, true); err == nil || out.Len() != 0 {
		t.Fatalf("printed %q with error %v", out.String(), err)
	}
}
