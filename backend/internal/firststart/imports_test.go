package firststart

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

const (
	kit      = "gh:example-org/kit"
	at100    = "c100000000000000000000000000000000000000"
	at110    = "c110000000000000000000000000000000000000"
	untagged = "c999000000000000000000000000000000000000"
)

// toha is an applied record of a source at a ref and commit.
func toha(source, ref, commit string) string {
	quoted, _ := json.Marshal(commit)
	return `{"applications":[{"target":".","template":"` + source + `@` + ref + `","source":"` + source + `","commit":` + string(quoted) + `}]}`
}

// undivided opens the host's database of an earlier release, to give it something.
func (h *host) undivided(fill func(store.UndividedTx) error) {
	h.t.Helper()
	u, err := store.OpenUndivided(h.controller())
	if err != nil {
		h.t.Fatal(err)
	}
	if err := errors.Join(u.Update(h.t.Context(), fill), u.Close()); err != nil {
		h.t.Fatal(err)
	}
}

// registered gives the host's database of an earlier release the template kit with these
// versions.
func (h *host) registered(versions ...store.Version) {
	h.t.Helper()
	h.undivided(func(store.UndividedTx) error { return nil })
	db := open(h.t, h.controller())
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO templates (id, name, address, source, current_version, current_tag) VALUES ('kit', 'Kit', ?, ?, '1.1.0', '1.1.0')`, kit, kit); err != nil {
		h.t.Fatal(err)
	}
	for i, v := range versions {
		if _, err := db.Exec(`INSERT INTO template_versions (template, position, version, tag, commit_id) VALUES ('kit', ?, ?, ?, ?)`, i, v.Version, v.Tag, v.Commit); err != nil {
			h.t.Fatal(err)
		}
	}
}

// The applied versions are imported once, by the one rule. A workspace with no
// template, one whose version is known and one with no readable record keep what they
// have.
func TestEachWorkspacesAppliedVersionIsImported(t *testing.T) {
	h := newHost(t)
	for name, record := range map[string]string{
		"alpha": toha(kit, "main", at110), "beta": toha(kit, "8.0.0", at100), "gamma": toha(kit, "1.1.0", untagged), "drift": toha("gh:example-org/other", "1.0.0", at100),
		"short": toha(kit, "1.0.0", at100[:12]), "known": toha(kit, "1.0.0", at100), "plain": "not Toha's JSON", "other": toha("gh:example-org/other", "1.0.0", at100),
	} {
		h.folders(name)
		h.write(filepath.Join(h.folder(name), applied.FileName), record)
	}
	h.registered(store.Version{Version: "1.0.0", Tag: "1.0.0", Commit: at100}, store.Version{Version: "1.1.0", Tag: "1.1.0", Commit: at110})
	h.undivided(func(tx store.UndividedTx) (err error) {
		for _, name := range []string{"alpha", "beta", "gamma", "drift", "short", "known", "plain"} {
			err = errors.Join(err, tx.AddWorkspace(name), tx.SetWorkspaceTemplate(name, "kit"))
		}
		return errors.Join(err, tx.SetAppliedVersion("known", store.AppliedVersion{Version: "1.1.0", Commit: at110}))
	})
	d := h.started("")
	for name, want := range map[string]store.AppliedVersion{
		"alpha": {Version: "1.1.0", Commit: at110}, "beta": {Commit: at100}, "gamma": {Commit: untagged}, "drift": {}, "short": {}, "known": {Version: "1.1.0", Commit: at110}, "plain": {}, "other": {},
	} {
		if got, err := d.decided.AppliedVersion(t.Context(), name); err != nil || got != want {
			t.Errorf("%s: %+v, %v, not %+v", name, got, err, want)
		}
	}
	h.logged("imported the applied versions of 3 workspaces")
}

// The configuration's repository is imported once and given to every workspace without
// one. A folder that has no data yet gets its workspace first, joined to its template.
func TestTheConfiguredRepositoryIsImportedOnceForEveryFolder(t *testing.T) {
	h := newHost(t, "alpha", "restored")
	h.write(filepath.Join(h.folder("restored"), applied.FileName), toha(kit, "1.0.0", at100))
	h.registered(store.Version{Version: "1.0.0", Tag: "1.0.0", Commit: at100})
	h.undivided(func(tx store.UndividedTx) error {
		return errors.Join(tx.AddWorkspace("alpha"), tx.AddWorkspace("away"))
	})
	u, err := store.OpenUndivided(h.controller())
	if err != nil {
		t.Fatal(err)
	}
	for _, mark := range []int{markWorkspaces, markProvisioned} {
		if _, err := u.Import(t.Context(), mark, func(store.UndividedTx) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := u.Close(); err != nil {
		t.Fatal(err)
	}
	h.repository = "ssh://git@git.example.invalid/example-org/workspace-backups.git"
	d := h.started("")
	for _, name := range []string{"alpha", "restored", "away"} {
		if r, ok, err := d.decided.WorkspaceBackupRepository(t.Context(), name); err != nil || !ok || r.URL != h.repository {
			t.Errorf("%s backs up to %+v, %v", name, r, err)
		}
		if a, err := d.held.Assignment(t.Context(), name); err != nil || a.BackupRepository == nil || a.BackupRepository.URL != h.repository {
			t.Errorf("%s is assigned %+v, %v", name, a.BackupRepository, err)
		}
	}
	if id, _ := d.decided.WorkspaceTemplate(t.Context(), "restored"); id != "kit" {
		t.Errorf("the restored folder has template %q", id)
	}
	if v, _ := d.decided.AppliedVersion(t.Context(), "restored"); v.Version != "1.0.0" {
		t.Errorf("the restored folder has version %+v", v)
	}
	if err := d.close(); err != nil {
		t.Fatal(err)
	}
	h.repository = "ssh://git@git.example.invalid/example-org/other.git"
	d = h.started("")
	if list, err := d.decided.BackupRepositories(t.Context()); err != nil || len(list) != 1 {
		t.Errorf("a later start imported again: %+v, %v", list, err)
	}
}

// A definition's selection is taken once, at the first start. One whose container name is
// the workspace's current one waits for its agent to read the binding, with what the
// definition declared for the case that there is none. So does a workspace with a current name
// whose definition cannot be read, which does not say that it declares nothing.
func TestADeclaredSelectionIsTakenOrWaitsForTheBinding(t *testing.T) {
	const block = `{"wyrwood":{"accessGroup":1000,"policies":["old"],"values":{"account":"legacy"}},"xolotl":{"keyPolicy":"legacy","keyName":"key"}}`
	h := newHost(t, "bound", "renamed", "plain", "unread")
	h.unreadable[h.folder("unread")] = true
	h.define("bound", "container-bound", block)
	h.define("renamed", "container-new", block)
	h.undivided(func(tx store.UndividedTx) error {
		err := errors.Join(tx.AddWorkspace("bound"), tx.AddWorkspace("renamed"), tx.AddWorkspace("plain"), tx.AddWorkspace("unread"),
			tx.HoldName("bound", "container-bound", sampleAgent, true), tx.HoldName("renamed", "container-old", sampleAgent, true),
			tx.HoldName("unread", "container-unread", sampleAgent, true))
		return err
	})
	u, err := store.OpenUndivided(h.controller())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Import(t.Context(), markProvisioned, func(store.UndividedTx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := u.SavePolicySettings(t.Context(), store.PolicySettings{Required: []string{"workspace"}}, []string{"workspace"}); err != nil {
		t.Fatal(err)
	}
	if err := u.Close(); err != nil {
		t.Fatal(err)
	}
	d := h.started(sampleAgent)
	for name, want := range map[string]store.Selection{
		"bound":   {Policies: []string{"workspace"}, Key: "legacy/key"},
		"renamed": {Policies: []string{"old", "workspace"}, Imported: true, Key: "legacy/key"},
		"plain":   {Policies: []string{"workspace"}, Imported: true},
		"unread":  {Policies: []string{"workspace"}},
	} {
		got, err := d.decided.Selection(t.Context(), name)
		if err != nil || !slices.Equal(got.Policies, want.Policies) || got.Imported != want.Imported || got.Key != want.Key {
			t.Errorf("%s: %+v, %v, not %+v", name, got, err, want)
		}
		a, err := d.held.Assignment(t.Context(), name)
		if err != nil || a.SelectionImported != want.Imported || want.Imported && !slices.Equal(a.Policies, want.Policies) || !want.Imported && len(a.Policies) != 0 {
			t.Errorf("%s is assigned %+v, %v", name, a, err)
		}
		if (a.XolotlKey == nil) != (want.Key == "") {
			t.Errorf("%s is assigned the key %v", name, a.XolotlKey)
		}
	}
	h.logged("imported value account=legacy of workspace renamed")
	holding, err := d.held.Holding(t.Context(), "bound")
	if err != nil || !slices.Equal(holding.Declared.Policies, []string{"old"}) || holding.Declared.Values["account"] != "legacy" {
		t.Fatalf("the declared selection is %+v, %v", holding.Declared, err)
	}
	if err := d.close(); err != nil {
		t.Fatal(err)
	}
	// The definition's file is replaced since.
	h.define("bound", "container-bound", strings.ReplaceAll(block, "old", "new"))
	d = h.started(sampleAgent)
	if holding, err := d.held.Holding(t.Context(), "bound"); err != nil || !slices.Equal(holding.Declared.Policies, []string{"old"}) {
		t.Errorf("a later start declares %+v, %v", holding.Declared, err)
	}
}

// A host with no database has one of each role, and its workspaces are assigned to it.
func TestAStartWithNoDatabaseMakesBoth(t *testing.T) {
	h := newHost(t)
	h.provisioned("alpha")
	d := h.started(sampleAgent)
	if held := d.holds(t, "alpha"); held.Current() != "container-alpha" {
		t.Errorf("alpha holds %+v", held)
	}
	if a, err := d.held.Assignment(t.Context(), "alpha"); err != nil || a.Role != agentprotocol.RoleActive || a.SelectionImported {
		t.Errorf("alpha is assigned %+v, %v", a, err)
	}
	if revision, err := d.held.Revision(t.Context()); err != nil || revision != 1 {
		t.Errorf("the agent has the assignments %d, %v", revision, err)
	}
	if found, _ := filepath.Glob(filepath.Join(h.state, "*before-split*")); len(found) != 0 {
		t.Errorf("a new install keeps %v", found)
	}
	empty := newHost(t)
	d = empty.started("")
	if revision, err := d.held.Revision(t.Context()); err != nil || revision != 0 {
		t.Errorf("an empty host has the assignments %d, %v", revision, err)
	}
}

// An agent's database that was lost takes the names and keys from the definitions and
// containers again, and the controller's part stays.
func TestALostAgentDatabaseIsMadeAgain(t *testing.T) {
	h := newHost(t)
	h.provisioned("alpha")
	d := h.started(sampleAgent)
	if err := d.close(); err != nil {
		t.Fatal(err)
	}
	h.removeAgent()
	d = h.started(sampleAgent)
	if held := d.holds(t, "alpha"); held.Current() != "container-alpha" || len(held.Keys) != 1 {
		t.Errorf("alpha holds %+v", held)
	}
	if exists, err := d.decided.Exists(t.Context(), "alpha"); err != nil || !exists {
		t.Errorf("the controller lost alpha: %v", err)
	}
	if revision, err := d.held.Revision(t.Context()); err != nil || revision != 0 {
		t.Errorf("the agent has the assignments %d, %v", revision, err)
	}
}
