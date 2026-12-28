package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "state", "menagerie.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	must(t, s.AddHost(t.Context(), "host-a"), s.AddHost(t.Context(), "host-b"))
	return s
}

func must(t *testing.T, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

// begin begins the create of a workspace on host-a.
func begin(t *testing.T, s *Store, workspace, template, backups string) {
	t.Helper()
	must(t, s.Update(t.Context(), func(tx *Tx) error {
		return tx.BeginCreate(Create{Workspace: workspace, Host: "host-a"}, template, backups)
	}))
}

// openOlder divides and opens a database that an earlier release wrote at path.
func openOlder(t *testing.T, path string) *Store {
	t.Helper()
	u, err := OpenUndivided(path)
	if err != nil {
		t.Fatal(err)
	}
	must(t, u.Divide(t.Context(), func(Divided) error { return nil }))
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenCreatesAPrivateDatabaseAtTheSchemaVersion(t *testing.T) {
	s := open(t)
	info, err := os.Stat(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("database mode %v", mode)
	}
	folder, err := os.Stat(filepath.Dir(s.Path()))
	if err != nil {
		t.Fatal(err)
	}
	if mode := folder.Mode().Perm(); mode != 0o700 {
		t.Errorf("folder mode %v", mode)
	}
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("version %d, %v", version, err)
	}
	var keys int
	if err := s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&keys); err != nil || keys != 1 {
		t.Fatalf("foreign keys %d, %v", keys, err)
	}
}

func TestDataOutlivesTheProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "menagerie.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	must(t, s.AddHost(ctx, "host-a"))
	begin(t, s, "alpha", "", "")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if host, err := s.Host(ctx, "alpha"); err != nil || host != "host-a" {
		t.Fatalf("host %q, %v", host, err)
	}
}

func TestANewerSchemaIsRefusedAndAnEmptyDatabaseTaken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "menagerie.db")
	// An empty database is version 0, as a release before the schema had.
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("an older schema: %v", err)
	}
	_ = s.Close()

	db, err = sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 999`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if _, err := Open(path); !errors.Is(err, ErrNewer) {
		t.Fatalf("a newer schema opened: %v", err)
	}
}

func TestAnImportRunsOnceAndWholeOrNotAtAll(t *testing.T) {
	s, ctx := open(t), context.Background()
	failed := errors.New("the import failed")
	ran, err := s.Import(ctx, 1, func(tx *Tx) error {
		if err := tx.AddWorkspace("alpha", "host-a"); err != nil {
			return err
		}
		return failed
	})
	if ran || !errors.Is(err, failed) {
		t.Fatalf("ran %t, %v", ran, err)
	}
	if exists, _ := s.Exists(ctx, "alpha"); exists {
		t.Fatal("a failed import kept a change")
	}
	calls := 0
	for start := range 2 {
		ran, err := s.Import(ctx, 1, func(tx *Tx) error { calls++; return tx.AddWorkspace("alpha", "host-a") })
		if err != nil || ran != (start == 0) {
			t.Fatalf("start %d ran %t, %v", start, ran, err)
		}
	}
	if calls != 1 {
		t.Fatalf("the import ran %d times", calls)
	}
}

// A new database has the marks that its maker gives it from the first on, or it is not made.
func TestANewDatabaseHasItsMarks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "menagerie.db")
	if s, err := Open(path, 6, 6); err == nil {
		t.Fatalf("a mark that is there twice is taken: %v", s.Close())
	}
	if stage, err := StageOf(path); err != nil || stage != Missing {
		t.Errorf("a database is left without its marks: %v, %v", stage, err)
	}
	for range 2 {
		s, err := Open(path, 6)
		if err != nil {
			t.Fatal(err)
		}
		for id, want := range map[int]bool{5: true, 6: false} {
			if lacks, err := s.Lacks(t.Context(), id); err != nil || lacks != want {
				t.Errorf("it lacks the mark %d: %t, %v", id, lacks, err)
			}
		}
		must(t, s.Close())
	}
	// One that is there already gets none.
	if s, err := Open(path, 5); err != nil {
		t.Error(err)
	} else if lacks, err := s.Lacks(t.Context(), 5); err != nil || !lacks {
		t.Errorf("a database that was there got a mark: %v", err)
	} else {
		must(t, s.Close())
	}
}
