package api

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// unusable takes the workspace root away, by moving it or by putting an empty folder in its
// place, and returns what brings it back.
func (f *fixture) unusable(t *testing.T, empty bool) (back func()) {
	t.Helper()
	err := os.Rename(f.root, f.root+".away")
	if empty {
		err = errors.Join(err, os.Mkdir(f.root, 0o755))
	}
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := errors.Join(os.RemoveAll(f.root), os.Rename(f.root+".away", f.root)); err != nil {
			t.Fatal(err)
		}
	}
}

// answers waits until a request is answered with a status, which takes a listing of the root.
func (f *fixture) answers(t *testing.T, status int, method, path, body string) string {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		resp, data := f.do(t, method, path, body)
		if resp.StatusCode == status {
			return string(data)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s %s answers %d %s, not %d", method, path, resp.StatusCode, data, status)
		}
	}
}

// TestAWorkspaceRootThatCannotBeUsedIsAnError has the workspace root be away, with workspaces
// and without any: the list says so, as 0.6.2 did, and so does what needs a folder. With the
// root back the list is as before.
func TestAWorkspaceRootThatCannotBeUsedIsAnError(t *testing.T) {
	for name, c := range map[string]struct{ none, empty bool }{
		"with workspaces, moved":  {},
		"with workspaces, empty":  {empty: true},
		"without any, moved away": {none: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			if c.none {
				for _, name := range []string{"alpha", "beta", "gamma"} {
					if err := os.RemoveAll(filepath.Join(f.root, name)); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.look(t)
			_, before := f.do(t, "GET", "/api/workspaces", "")
			back := f.unusable(t, c.empty)
			said := "read workspace root: "
			if c.empty {
				said = "the workspace root " + f.root + " is another folder than before"
			}
			wants := func(got string) {
				t.Helper()
				if !strings.Contains(got, `"kind":"workspace-root-unreadable","message":"`+said) {
					t.Errorf("answered %s", got)
				}
			}
			wants(f.answers(t, http.StatusInternalServerError, "GET", "/api/workspaces", ""))
			if !c.none {
				wants(f.answers(t, http.StatusInternalServerError, "POST", "/api/jobs", `{"operation":"start","workspace":"alpha"}`))
				wants(f.answers(t, http.StatusInternalServerError, "PUT", "/api/workspaces/alpha/policies", `{"policies":[],"revision":0}`))
			}
			back()
			if after := f.answers(t, http.StatusOK, "GET", "/api/workspaces", ""); withoutReportTime(after) != withoutReportTime(string(before)) {
				t.Errorf("with its root back the list is %s, not %s", after, before)
			}
		})
	}
}

// TestTheRootOfOneHostFailsNoListOfTheOthers has two hosts, one of which cannot use its
// workspace root.
func TestTheRootOfOneHostFailsNoListOfTheOthers(t *testing.T) {
	f := newFixture(t, nil)
	if err := errors.Join(f.data.AddHost(t.Context(), "z-host"), f.data.Update(t.Context(), func(tx *store.Tx) error {
		return errors.Join(tx.AddWorkspace("elsewhere", "z-host"), tx.SetReport("z-host", "elsewhere", store.Report{State: store.StateStopped, Silent: true}),
			tx.AddWorkspace("never", "z-host"), tx.SetReport("z-host", "never", store.Report{Silent: true}), tx.SetRootProblem("z-host", "it is away"))
	})); err != nil {
		t.Fatal(err)
	}
	f.look(t)
	resp, data := f.do(t, "GET", "/api/workspaces", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"name":"elsewhere","state":"stopped"`) || !strings.Contains(string(data), `"name":"alpha"`) || strings.Contains(string(data), "never") {
		t.Errorf("the list answers %d %s", resp.StatusCode, data)
	}
}
