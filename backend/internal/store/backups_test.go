package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

func backupRepository(t *testing.T, s *Store, name, url string) BackupRepository {
	t.Helper()
	r, err := s.RegisterBackupRepository(context.Background(), BackupRepository{Name: name, URL: url})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A registration takes the id of its name, with -2 for a second of that
// name; a URL that is registered is refused with the registration it has,
// and a dry registration stores nothing.
func TestBackupRepositoriesTakeIDsFromTheirNamesAndOneRegistrationPerURL(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	first := backupRepository(t, s, "Example backups", "ssh://git@git.example.invalid/example-org/one.git")
	second := backupRepository(t, s, "Example backups", "ssh://git@git.example.invalid/example-org/two.git")
	if first.ID != "example-backups" || second.ID != "example-backups-2" {
		t.Fatalf("ids %q %q", first.ID, second.ID)
	}
	if none := backupRepository(t, s, "!!", "ssh://git@git.example.invalid/example-org/three.git"); none.ID != "backups" {
		t.Fatalf("id %q", none.ID)
	}
	_, err := s.RegisterBackupRepository(ctx, BackupRepository{Name: "Again", URL: first.URL})
	var exists *BackupRepositoryExistsError
	if !errors.As(err, &exists) || exists.ID != first.ID || !errors.Is(err, ErrBackupRepositoryExists) {
		t.Fatalf("%v", err)
	}
	tried, err := s.TryRegisterBackupRepository(ctx, BackupRepository{Name: "Dry", URL: "https://git.example.invalid/example-org/dry.git"})
	if err != nil || tried.ID != "dry" {
		t.Fatalf("%+v %v", tried, err)
	}
	if _, err := s.BackupRepository(ctx, "dry"); !errors.Is(err, ErrNoBackupRepository) {
		t.Fatalf("a dry registration was stored: %v", err)
	}
	list, err := s.BackupRepositories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range list {
		ids = append(ids, r.ID)
	}
	if want := []string{"backups", "example-backups", "example-backups-2"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("%v", ids)
	}
}

// A create records its backup repository from its start, which keeps the
// repository registered while the create runs and after it; one no
// workspace backs up to can be removed.
func TestAWorkspaceKeepsItsBackupRepositoryRegistered(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	used := backupRepository(t, s, "Used", "ssh://git@git.example.invalid/example-org/used.git")
	idle := backupRepository(t, s, "Idle", "ssh://git@git.example.invalid/example-org/idle.git")
	begin(t, s, "alpha", "", used.ID)
	got, ok, err := s.WorkspaceBackupRepository(ctx, "alpha")
	if err != nil || !ok || got.ID != used.ID || !reflect.DeepEqual(got.Workspaces, []string{"alpha"}) {
		t.Fatalf("%+v %v %v", got, ok, err)
	}
	err = s.RemoveBackupRepository(ctx, used.ID)
	var inUse *BackupRepositoryInUseError
	if !errors.As(err, &inUse) || !reflect.DeepEqual(inUse.Workspaces, []string{"alpha"}) {
		t.Fatalf("%v", err)
	}
	if _, err := s.db.Exec(`DELETE FROM backup_repositories WHERE id = ?`, used.ID); err == nil {
		t.Fatal("the database removed a backup repository a workspace backs up to")
	}
	if err := s.RemoveBackupRepository(ctx, idle.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveBackupRepository(ctx, idle.ID); !errors.Is(err, ErrNoBackupRepository) {
		t.Fatalf("%v", err)
	}
}

// A workspace with no recorded repository has none; setting one needs a
// registered repository; adopting gives a repository only to workspaces
// that have none.
func TestSettingAndAdoptingBackupRepositories(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	begin(t, s, "alpha", "", "")
	begin(t, s, "beta", "", "")
	if _, ok, err := s.WorkspaceBackupRepository(ctx, "alpha"); err != nil || ok {
		t.Fatalf("%v %v", ok, err)
	}
	if _, ok, err := s.WorkspaceBackupRepository(ctx, "absent"); err != nil || ok {
		t.Fatalf("%v %v", ok, err)
	}
	if err := setBackups(s, "alpha", "unregistered"); !errors.Is(err, ErrNoBackupRepository) {
		t.Fatalf("%v", err)
	}
	one := backupRepository(t, s, "One", "ssh://git@git.example.invalid/example-org/one.git")
	two := backupRepository(t, s, "Two", "ssh://git@git.example.invalid/example-org/two.git")
	if err := setBackups(s, "beta", two.ID); err != nil {
		t.Fatal(err)
	}
	var adopted int64
	if err := s.Update(ctx, func(tx *Tx) (err error) { adopted, err = tx.AdoptBackupRepository(one.ID); return err }); err != nil {
		t.Fatal(err)
	}
	if adopted != 1 {
		t.Fatalf("adopted %d", adopted)
	}
	for name, want := range map[string]string{"alpha": one.ID, "beta": two.ID} {
		if got, ok, err := s.WorkspaceBackupRepository(ctx, name); err != nil || !ok || got.ID != want {
			t.Errorf("%s backs up to %+v, %v, not to %s", name, got, err, want)
		}
	}
}

// A removed repository's id is never given to another registration, so a
// request that names it cannot reach the repository registered after; its
// URL can be registered again.
func TestARemovedBackupRepositorysIDIsNeverReused(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	first := backupRepository(t, s, "Other", "ssh://git@git.example.invalid/example-org/first.git")
	if err := s.RemoveBackupRepository(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BackupRepository(ctx, first.ID); !errors.Is(err, ErrNoBackupRepository) {
		t.Fatalf("%v", err)
	}
	again := backupRepository(t, s, "Other", "ssh://git@git.example.invalid/example-org/again.git")
	if again.ID == first.ID {
		t.Fatalf("the removed id %q was reused", first.ID)
	}
	if err := setBackups(s, "alpha", first.ID); !errors.Is(err, ErrNoBackupRepository) {
		t.Fatalf("%v", err)
	}
	same := backupRepository(t, s, "First again", first.URL)
	if same.ID == first.ID {
		t.Fatalf("%+v", same)
	}
	list, _ := s.BackupRepositories(ctx)
	if len(list) != 2 {
		t.Fatalf("%+v", list)
	}
}

// A create that names a repository removed since it was read is refused in
// the transaction that would record it.
func TestACreateRefusesARemovedBackupRepository(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	r := backupRepository(t, s, "Other", "ssh://git@git.example.invalid/example-org/other.git")
	if err := s.RemoveBackupRepository(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(ctx, func(tx *Tx) error {
		return tx.BeginCreate(Create{Workspace: "alpha", Host: "host-a"}, "", r.ID)
	}); !errors.Is(err, ErrNoBackupRepository) {
		t.Fatalf("%v", err)
	}
	if exists, _ := s.Exists(ctx, "alpha"); exists {
		t.Fatal("a refused create left data")
	}
}

func setBackups(s *Store, workspace, id string) error {
	return s.Update(context.Background(), func(tx *Tx) error { return tx.SetWorkspaceBackupRepository(workspace, id) })
}

// A repository is found by the URL a backup landed at while it is registered there.
func TestABackupRepositoryIsFoundByItsURL(t *testing.T) {
	s, ctx := open(t), t.Context()
	first := backupRepository(t, s, "Other", "ssh://git@git.example.invalid/example-org/other.git")
	at := func() (r BackupRepository, err error) {
		err = s.Update(ctx, func(tx *Tx) error { r, err = tx.BackupRepositoryAt(first.URL); return err })
		return r, err
	}
	if r, err := at(); err != nil || r.ID != first.ID {
		t.Fatalf("%+v, %v", r, err)
	}
	must(t, s.RemoveBackupRepository(ctx, first.ID))
	if r, err := at(); !errors.Is(err, ErrNoBackupRepository) {
		t.Fatalf("a removed one: %+v, %v", r, err)
	}
	second := backupRepository(t, s, "Again", first.URL)
	if r, err := at(); err != nil || r.ID != second.ID {
		t.Fatalf("registered again: %+v, %v", r, err)
	}
}

// A registration keeps its credential, an App or a key, and a change of it
// lands only while the repository is still registered at the URL checked.
func TestABackupRepositoryKeepsItsCredential(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	url := "https://git.example.invalid/example-org/backups.git"
	r, err := s.RegisterBackupRepository(ctx, BackupRepository{Name: "Org", URL: url, Credential: Credential{App: "sample-org"}})
	if err != nil || r.Credential != (Credential{App: "sample-org"}) {
		t.Fatalf("%+v %v", r, err)
	}
	key := Credential{Key: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeSampleKeyFakeSampleKeyFakeSampleKeyFake"}
	if _, err := s.SetBackupRepositoryCredential(ctx, r.ID, "https://git.example.invalid/example-org/other.git", key); !errors.Is(err, ErrBackupRepositoryChanged) {
		t.Fatalf("another URL: %v", err)
	}
	if got, _ := s.BackupRepository(ctx, r.ID); got.Credential != (Credential{App: "sample-org"}) {
		t.Fatalf("changed at another URL: %+v", got)
	}
	if _, err := s.SetBackupRepositoryCredential(ctx, "absent", url, key); !errors.Is(err, ErrNoBackupRepository) {
		t.Fatalf("absent: %v", err)
	}
	changed, err := s.SetBackupRepositoryCredential(ctx, r.ID, url, key)
	if err != nil || changed.Credential != key {
		t.Fatalf("%+v %v", changed, err)
	}
	listed, err := s.BackupRepositories(ctx)
	if err != nil || len(listed) != 1 || listed[0].Credential != key {
		t.Fatalf("%+v %v", listed, err)
	}
	if cleared, err := s.SetBackupRepositoryCredential(ctx, r.ID, url, Credential{}); err != nil || !cleared.Credential.IsZero() {
		t.Fatalf("%+v %v", cleared, err)
	}
	// The data refuses an App and a key together.
	err = s.Update(ctx, func(tx *Tx) error {
		_, err := tx.exec(`UPDATE backup_repositories SET credential_app = 'a', credential_key = 'k' WHERE id = ?`, r.ID)
		return err
	})
	if err == nil {
		t.Fatal("an App and a key were stored together")
	}
}

// A database of schema 6, which a release with backup repositories and no
// credentials wrote, upgrades with each registration kept and naming no
// credential, so its URL keeps choosing one.
func TestSchemaSixUpgradesKeepingBackupRepositoriesWithNoCredential(t *testing.T) {
	path := filepath.Join(t.TempDir(), "menagerie.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:6] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 6`,
		`INSERT INTO backup_repositories (id, name, url) VALUES ('backups', 'Backups', 'git@git.example.invalid:example-org/backups.git')`,
		`INSERT INTO workspaces (name, backup_repository) VALUES ('alpha', 'backups')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	s := openOlder(t, path)
	r, ok, err := s.WorkspaceBackupRepository(context.Background(), "alpha")
	if err != nil || !ok || r.ID != "backups" || !r.Credential.IsZero() {
		t.Fatalf("%+v %v %v", r, ok, err)
	}
}
