// ---
// relationships:
//   implements: [menagerie, keep-menagerie-data-in-sqlite]
//   references: menagerie-data-loss
// ---

// Package store keeps the controller's data in one SQLite database that only the
// controller opens: the hosts with their last reports, the registered templates with
// their versions and checks, the backup repositories, the policy settings, and each
// workspace with its host, template, backup repository, policy selection, values, the
// name of its Xolotl key and the version last applied. What a host holds is in its
// agent's own database, and the controller has only what the agent reports of it.
//
// Every change is one transaction and foreign keys are enforced, so a constraint, not a
// scan of files, keeps a name with one workspace on one host, one registration per
// template source, and a template that a workspace uses in place. The schema's version
// is the database's user_version: an open upgrades an older schema in one transaction
// and refuses a newer one. The database holds no secret.
//
// Up to schema version 9 the database also held what the agent's has now. Such a
// database is an Undivided one: the imports of earlier releases run on it, and then it
// is divided, which this package does and the package firststart drives.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// DefaultPath is the database in Menagerie's data volume, in a folder private
// to the services' user, which no devcontainer and no throwaway container
// reaches.
const DefaultPath = "/var/lib/menagerie/state/menagerie.db"

// migrations bring the schema from the version of their index to the next. A
// later task appends its own; none is ever changed once released.
var migrations = []string{
	// 1: the workspaces, with the being-created mark and the folder a delete
	// began to remove; the container names and Xolotl keys provisioned for
	// them; and the marks of the first-start imports.
	`CREATE TABLE workspaces (
		name TEXT PRIMARY KEY CHECK (name != ''),
		creating INTEGER NOT NULL DEFAULT 0 CHECK (creating IN (0, 1)),
		removing TEXT CHECK (removing != '')
	);
	CREATE TABLE container_names (
		name TEXT PRIMARY KEY CHECK (name != ''),
		workspace TEXT NOT NULL REFERENCES workspaces(name),
		agent TEXT CHECK (agent != ''),
		current INTEGER NOT NULL DEFAULT 0 CHECK (current IN (0, 1))
	);
	CREATE INDEX container_names_workspace ON container_names(workspace);
	CREATE UNIQUE INDEX container_names_current ON container_names(workspace) WHERE current = 1;
	CREATE TABLE xolotl_keys (
		policy TEXT NOT NULL CHECK (policy != ''),
		name TEXT NOT NULL CHECK (name != ''),
		workspace TEXT NOT NULL REFERENCES workspaces(name),
		PRIMARY KEY (policy, name)
	);
	CREATE INDEX xolotl_keys_workspace ON xolotl_keys(workspace);
	CREATE TABLE imports (
		id INTEGER PRIMARY KEY,
		done_at TEXT NOT NULL
	);`,
	// 2: policy settings and workspace selections, with separate revisions.
	`CREATE TABLE policy_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		document TEXT NOT NULL,
		next_group_id INTEGER NOT NULL DEFAULT 1
	);
	INSERT INTO policy_settings (id, document) VALUES (1, '{"required":[],"groups":[],"revision":0}');
	ALTER TABLE workspaces ADD COLUMN selection_revision INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE workspace_policies (
		workspace TEXT NOT NULL REFERENCES workspaces(name) ON DELETE CASCADE,
		policy TEXT NOT NULL,
		PRIMARY KEY (workspace, policy)
	);
	CREATE TRIGGER workspace_required_policies AFTER INSERT ON workspaces BEGIN
		INSERT INTO workspace_policies (workspace, policy)
		SELECT NEW.name, value FROM policy_settings, json_each(document, '$.required');
		UPDATE workspaces SET selection_revision = 1 WHERE name = NEW.name
		AND EXISTS (SELECT 1 FROM workspace_policies WHERE workspace = NEW.name);
	END;`,
	// 3: policy application, immutable provisioning identity and binding IDs.
	`ALTER TABLE container_names ADD COLUMN binding_id TEXT;
	ALTER TABLE workspaces ADD COLUMN applied_revision INTEGER;
	ALTER TABLE workspaces ADD COLUMN apply_failure TEXT;
	ALTER TABLE workspaces ADD COLUMN selection_imported INTEGER NOT NULL DEFAULT 1 CHECK (selection_imported IN (0, 1));
	UPDATE workspaces SET selection_imported = 0;
	ALTER TABLE workspaces ADD COLUMN policy_values TEXT NOT NULL DEFAULT '{}';
	ALTER TABLE workspaces ADD COLUMN xolotl_identity TEXT;
	ALTER TABLE workspaces ADD COLUMN selection_import_fallback TEXT NOT NULL DEFAULT '{}';`,
	// 4: the registered templates, each with its current version, the tag
	// that gives it and its commit, null for an imported template until a
	// check records it; and each workspace's template, which a template
	// that a workspace uses cannot be removed from under.
	`CREATE TABLE templates (
		id TEXT PRIMARY KEY CHECK (id != ''),
		name TEXT NOT NULL CHECK (name != ''),
		address TEXT NOT NULL CHECK (address != ''),
		source TEXT NOT NULL UNIQUE CHECK (source != ''),
		runner_image TEXT CHECK (runner_image != ''),
		current_version TEXT NOT NULL CHECK (current_version != ''),
		current_tag TEXT NOT NULL CHECK (current_tag != ''),
		current_commit TEXT CHECK (current_commit != '')
	);
	ALTER TABLE workspaces ADD COLUMN template TEXT REFERENCES templates(id);
	CREATE INDEX workspaces_template ON workspaces(template);`,
	// 5: each template's found versions, in ascending order, and the time
	// and failure of its last version check; and each workspace's applied
	// version, null while unknown, and its applied commit.
	`CREATE TABLE template_versions (
		template TEXT NOT NULL REFERENCES templates(id) ON DELETE CASCADE,
		position INTEGER NOT NULL,
		version TEXT NOT NULL CHECK (version != ''),
		tag TEXT NOT NULL CHECK (tag != ''),
		commit_id TEXT NOT NULL CHECK (commit_id != ''),
		PRIMARY KEY (template, version),
		UNIQUE (template, position)
	);
	ALTER TABLE templates ADD COLUMN checked_at TEXT CHECK (checked_at != '');
	ALTER TABLE templates ADD COLUMN check_failure TEXT CHECK (check_failure IN
		('template-not-found', 'template-resolve-failed', 'invalid-address', 'template-service-unavailable'));
	ALTER TABLE workspaces ADD COLUMN applied_version TEXT CHECK (applied_version != '');
	ALTER TABLE workspaces ADD COLUMN applied_commit TEXT CHECK (applied_commit != '');`,
	// 6: the registered backup repositories, and the one each workspace
	// backs up to, which cannot be removed from under it. A removed
	// repository keeps its row, marked removed, so its id is never given to
	// another; one URL has one registration that is not removed.
	`CREATE TABLE backup_repositories (
		id TEXT PRIMARY KEY CHECK (id != ''),
		name TEXT NOT NULL CHECK (name != ''),
		url TEXT NOT NULL CHECK (url != ''),
		removed_at TEXT CHECK (removed_at != '')
	);
	CREATE UNIQUE INDEX backup_repositories_url ON backup_repositories(url) WHERE removed_at IS NULL;
	ALTER TABLE workspaces ADD COLUMN backup_repository TEXT REFERENCES backup_repositories(id);
	CREATE INDEX workspaces_backup_repository ON workspaces(backup_repository);`,
	// 7: each backup repository's credential: the name of a GitHub App, or
	// an SSH key's public key, or neither for a registration an earlier
	// release made, whose credential its URL chooses.
	`ALTER TABLE backup_repositories ADD COLUMN credential_app TEXT CHECK (credential_app != '');
	ALTER TABLE backup_repositories ADD COLUMN credential_key TEXT CHECK (credential_key IS NULL OR (credential_key != '' AND credential_app IS NULL));`,
	// 8: each template's credential, as a backup repository's: the name of
	// a GitHub App, or an SSH key's public key, or neither for a template
	// an earlier release registered or imported, whose credential its URL
	// chooses; and how many times it changed, so a version check that
	// started before a change records nothing.
	`ALTER TABLE templates ADD COLUMN credential_app TEXT CHECK (credential_app != '');
	ALTER TABLE templates ADD COLUMN credential_key TEXT CHECK (credential_key IS NULL OR (credential_key != '' AND credential_app IS NULL));
	ALTER TABLE templates ADD COLUMN credential_changes INTEGER NOT NULL DEFAULT 0;`,
	// 9: the job of the create that made a workspace's data, whose end alone
	// removes them again; and the alerts whose delivery was attempted for the
	// jobs that the agents' processes still know, so that a controller that
	// restarted, and gets the jobs' events again, does not send them again.
	`ALTER TABLE workspaces ADD COLUMN created_by TEXT CHECK (created_by != '');
	CREATE TABLE job_alerts (
		host TEXT NOT NULL CHECK (host != ''),
		job TEXT NOT NULL CHECK (job != ''),
		event TEXT NOT NULL CHECK (event != ''),
		PRIMARY KEY (host, job, event)
	);`,
	// 10: what the agent of the host holds goes to its own database, which is written
	// before this commits. The hosts, of which own is that of the agent in this
	// process and was_own the one that was it until it got an agent of its own, with the fingerprint of the key that was approved for each other one, the
	// version of the protocol that its agent spoke when it was refused for that, what it
	// last said that it is, when it last reported something, and why its workspace root
	// cannot be used; each workspace's ID, which no
	// later workspace of its name has, its host, the applied record its applied version
	// was read from, and the agent's process that its create was for; what each host last
	// reported of a workspace; what became of the jobs that asked for another
	// backup repository; and what became of what a host offered that was an install of its
	// own. A host's name is changed in one place. It runs with foreign
	// keys off, because it replaces a table that others refer to.
	`CREATE TABLE hosts (
		name TEXT PRIMARY KEY CHECK (name != ''),
		own INTEGER NOT NULL DEFAULT 0 CHECK (own IN (0, 1)),
		was_own INTEGER NOT NULL DEFAULT 0 CHECK (was_own IN (0, 1) AND NOT (was_own = 1 AND own = 1)),
		key TEXT CHECK (key IS NULL OR key != '' AND own = 0),
		protocol INTEGER,
		described TEXT,
		reported_at TEXT,
		assignment_revision INTEGER NOT NULL DEFAULT 0,
		root_problem TEXT CHECK (root_problem != '')
	);
	CREATE UNIQUE INDEX hosts_own ON hosts(own) WHERE own = 1;
	INSERT INTO hosts (name, own) SELECT 'local', 1 WHERE EXISTS (SELECT 1 FROM workspaces);
	DROP TABLE container_names;
	DROP TABLE xolotl_keys;
	DROP TRIGGER workspace_required_policies;
	CREATE TABLE divided_workspaces (
		name TEXT PRIMARY KEY CHECK (name != ''),
		id TEXT NOT NULL UNIQUE DEFAULT (lower(hex(randomblob(16)))),
		host TEXT NOT NULL REFERENCES hosts(name) ON UPDATE CASCADE,
		creating INTEGER NOT NULL DEFAULT 0 CHECK (creating IN (0, 1)),
		created_by TEXT CHECK (created_by != ''),
		created_process TEXT CHECK (created_process != ''),
		template TEXT REFERENCES templates(id),
		backup_repository TEXT REFERENCES backup_repositories(id),
		selection_revision INTEGER NOT NULL DEFAULT 0,
		selection_imported INTEGER NOT NULL DEFAULT 1 CHECK (selection_imported IN (0, 1)),
		policy_values TEXT NOT NULL DEFAULT '{}',
		xolotl_key TEXT CHECK (xolotl_key != ''),
		applied_version TEXT CHECK (applied_version != ''),
		applied_commit TEXT CHECK (applied_commit != ''),
		record_source TEXT CHECK (record_source != ''),
		record_ref TEXT,
		record_commit TEXT
	);
	INSERT INTO divided_workspaces (name, host, creating, created_by, template, backup_repository, selection_revision,
			selection_imported, policy_values, xolotl_key, applied_version, applied_commit)
		SELECT name, 'local', creating, created_by, template, backup_repository, selection_revision,
			selection_imported, policy_values,
			json_extract(xolotl_identity, '$.Policy') || '/' || json_extract(xolotl_identity, '$.Name'), applied_version, applied_commit
		FROM workspaces;
	DROP TABLE workspaces;
	ALTER TABLE divided_workspaces RENAME TO workspaces;
	CREATE INDEX workspaces_host ON workspaces(host);
	CREATE INDEX workspaces_template ON workspaces(template);
	CREATE INDEX workspaces_backup_repository ON workspaces(backup_repository);
	CREATE TRIGGER workspace_required_policies AFTER INSERT ON workspaces BEGIN
		INSERT INTO workspace_policies (workspace, policy)
		SELECT NEW.name, value FROM policy_settings, json_each(document, '$.required');
		UPDATE workspaces SET selection_revision = 1 WHERE name = NEW.name
		AND EXISTS (SELECT 1 FROM workspace_policies WHERE workspace = NEW.name);
	END;
	CREATE TABLE reports (
		host TEXT NOT NULL REFERENCES hosts(name) ON UPDATE CASCADE ON DELETE CASCADE,
		workspace TEXT NOT NULL CHECK (workspace != ''),
		document TEXT NOT NULL,
		PRIMARY KEY (host, workspace)
	);
	CREATE INDEX reports_workspace ON reports(workspace);
	CREATE TABLE recorded_jobs (
		host TEXT NOT NULL REFERENCES hosts(name) ON UPDATE CASCADE ON DELETE CASCADE,
		job TEXT NOT NULL CHECK (job != ''),
		process TEXT NOT NULL,
		workspace TEXT NOT NULL CHECK (workspace != ''),
		refusal TEXT,
		PRIMARY KEY (host, job)
	);
	CREATE TABLE takeovers (
		host TEXT PRIMARY KEY REFERENCES hosts(name) ON UPDATE CASCADE ON DELETE CASCADE,
		offer TEXT NOT NULL CHECK (offer != ''),
		document TEXT NOT NULL
	);
	ALTER TABLE job_alerts RENAME TO undivided_alerts;
	CREATE TABLE job_alerts (
		host TEXT NOT NULL REFERENCES hosts(name) ON UPDATE CASCADE ON DELETE CASCADE,
		job TEXT NOT NULL CHECK (job != ''),
		process TEXT NOT NULL,
		event TEXT NOT NULL CHECK (event != ''),
		PRIMARY KEY (host, job, event)
	);
	INSERT INTO job_alerts SELECT host, job, '', event FROM undivided_alerts WHERE host IN (SELECT name FROM hosts);
	DROP TABLE undivided_alerts;`,
	// 11: the moves of workspaces between hosts, in the order in which they were asked for. An
	// unfinished one has no ended_at, and a workspace has at most one. state is the rest of what
	// the controller has to know to go on with it, as JSON.
	`CREATE TABLE moves (
		number INTEGER PRIMARY KEY AUTOINCREMENT,
		id TEXT NOT NULL UNIQUE CHECK (id != ''),
		workspace TEXT NOT NULL CHECK (workspace != ''),
		source TEXT NOT NULL REFERENCES hosts(name) ON UPDATE CASCADE ON DELETE CASCADE,
		destination TEXT NOT NULL REFERENCES hosts(name) ON UPDATE CASCADE ON DELETE CASCADE,
		step TEXT NOT NULL CHECK (step IN ('check', 'build', 'stop', 'copy', 'start', 'switch', 'release', 'undo')),
		state TEXT NOT NULL,
		owes_undo INTEGER NOT NULL DEFAULT 0 CHECK (owes_undo IN (0, 1)),
		created_at TEXT NOT NULL,
		ended_at TEXT,
		CHECK (source != destination)
	);
	CREATE UNIQUE INDEX moves_unfinished ON moves(workspace) WHERE ended_at IS NULL;
	CREATE INDEX moves_source ON moves(source);
	CREATE INDEX moves_destination ON moves(destination);`,
}

// undividedVersion is the last version of the schema that held the agent's data too.
const undividedVersion = 9

// SchemaVersion is the version of the schema this Menagerie reads and writes.
var SchemaVersion = len(migrations)

// ErrNewer means the database was written by a newer Menagerie.
var ErrNewer = errors.New("Menagerie's data is newer than this Menagerie")

// ErrUndivided means that the database still holds what the agent's own database has
// now, so that it has to be divided before the controller opens it.
var ErrUndivided = errors.New("Menagerie's data is that of an earlier release and is not divided between the controller and its agent yet")

// ErrExists means the data holds a workspace of that name.
var ErrExists = errors.New("the workspace exists in Menagerie's data")

// Store is Menagerie's data.
type Store struct {
	db   *sql.DB
	path string

	mu sync.Mutex
	// changes counts the rows the last change left changed, and changed is called
	// after each change of them.
	changes int64
	changed func()
}

// Open opens the database at path, and creates it with its folder when there
// is none. It upgrades an older schema in one transaction, refuses one written by
// a newer Menagerie, and returns ErrUndivided for one that is to be divided first. A database
// that it creates has the marks of the imports nothing, in the transaction that creates it: where
// it is made, there is nothing of an earlier release that they could take over.
func Open(path string, nothing ...int) (*Store, error) {
	version, err := versionOf(path)
	if err != nil {
		return nil, err
	}
	if version > 0 && version <= undividedVersion {
		return nil, fmt.Errorf("%w: %s", ErrUndivided, path)
	}
	return openAt(path, len(migrations), version == 0, nothing...)
}

// openAt opens the database and brings its schema to a version. The division of a
// database replaces a table that others refer to, so a new one, which goes through it
// with nothing in it, does so with the foreign keys off.
func openAt(path string, to int, fresh bool, marks ...int) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	if fresh && to > undividedVersion {
		db, err := connect(path, false)
		if err != nil {
			return nil, err
		}
		err = (&Store{db: db, path: path}).migrate(to, marks...)
		if err := errors.Join(err, db.Close()); err != nil {
			return nil, err
		}
	}
	db, err := connect(path, true)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, path: path}
	if err := s.migrate(to); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("Menagerie's data %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("Menagerie's data %s: %w", path, err)
	}
	return s, nil
}

// connect opens a connection to the database. There is one: every change is
// serialized, and foreign keys, which SQLite sets per connection, hold for all of them.
func connect(path string, foreignKeys bool) (*sql.DB, error) {
	keys := 0
	if foreignKeys {
		keys = 1
	}
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(%d)&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)&_txlock=immediate", path, keys))
	if err != nil {
		return nil, fmt.Errorf("Menagerie's data %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// versionOf is the schema's version of the database at path, 0 for none. It refuses one
// that a newer Menagerie wrote.
func versionOf(path string) (version int, err error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("Menagerie's data: %w", err)
	}
	db, err := connect(path, true)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	return (&Store{db: db, path: path}).version()
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Path is the database's file.
func (s *Store) Path() string { return s.path }

func (s *Store) version() (version int, err error) {
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return 0, fmt.Errorf("Menagerie's data %s: read the schema version: %w", s.path, err)
	}
	if version > SchemaVersion {
		return 0, fmt.Errorf("%w: %s has schema version %d, and this Menagerie reads up to %d; run the newer Menagerie, or restore the data volume from a backup this release wrote", ErrNewer, s.path, version, SchemaVersion)
	}
	return version, nil
}

// migrate brings the schema to a version in one transaction, in which it also adds the marks of
// imports.
func (s *Store) migrate(to int, marks ...int) error {
	version, err := s.version()
	if err != nil || version >= to {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("Menagerie's data %s: %w", s.path, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := upgrade(tx, version, to); err != nil {
		return fmt.Errorf("Menagerie's data %s: %w", s.path, err)
	}
	for _, id := range marks {
		if _, err := tx.Exec(marked, id, time.Now().UTC().Format(time.RFC3339)); err != nil {
			return fmt.Errorf("Menagerie's data %s: %w", s.path, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("Menagerie's data %s: upgrade the schema: %w", s.path, err)
	}
	return nil
}

func upgrade(tx *sql.Tx, from, to int) error {
	for v := from; v < to; v++ {
		if _, err := tx.Exec(migrations[v]); err != nil {
			return fmt.Errorf("upgrade the schema to version %d: %w", v+1, err)
		}
	}
	// PRAGMA takes no parameter; the version is this package's own number.
	_, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, to))
	return err
}

// Watch has changed called after each transaction that changed something, by whoever
// made it, so it must not wait. It replaces an earlier call's.
func (s *Store) Watch(changed func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changed = changed
}

// Tx is one transaction on the data.
type Tx struct {
	ctx context.Context
	tx  *sql.Tx
}

// Update runs fn in one transaction, which commits when fn returns nil and
// changes nothing otherwise. fn must not call the Store: the transaction holds
// its only connection. A transaction that changed something is ErrRetired, and changes
// nothing, when it relies on the answer of an agent whose key is not its host's any more;
// see Relying.
func (s *Store) Update(ctx context.Context, fn func(*Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("Menagerie's data: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	t := &Tx{ctx: ctx, tx: tx}
	// The connection counts the rows of all its transactions, also of those that were
	// rolled back since: then this one is taken for a change below without being one.
	count := func() (changes int64, err error) {
		if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&changes); err != nil {
			return 0, fmt.Errorf("Menagerie's data: %w", err)
		}
		return changes, nil
	}
	before, err := count()
	if err != nil {
		return err
	}
	if err := fn(t); err != nil {
		return err
	}
	changes, err := count()
	if err != nil {
		return err
	}
	if changes != before {
		if err := t.relied(); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("Menagerie's data: %w", err)
	}
	s.mu.Lock()
	var changed func()
	if changes != s.changes {
		s.changes, changed = changes, s.changed
	}
	s.mu.Unlock()
	if changed != nil {
		changed()
	}
	return nil
}

// Dry runs fn in a transaction it always rolls back: what fn writes, fn
// alone sees, and nothing is stored.
func (s *Store) Dry(ctx context.Context, fn func(*Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("Menagerie's data: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return fn(&Tx{ctx: ctx, tx: tx})
}

func (t *Tx) exec(query string, args ...any) (sql.Result, error) {
	result, err := t.tx.ExecContext(t.ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	return result, nil
}

// marked records that an import has run.
const marked = `INSERT INTO imports (id, done_at) VALUES (?, ?)`

// Import runs fn and records the import's mark in one transaction, unless the
// mark is already there. It says whether fn ran.
func (s *Store) Import(ctx context.Context, id int, fn func(*Tx) error) (bool, error) {
	ran := false
	err := s.Update(ctx, func(tx *Tx) error {
		var done int
		if err := tx.tx.QueryRowContext(ctx, `SELECT count(*) FROM imports WHERE id = ?`, id).Scan(&done); err != nil {
			return fmt.Errorf("Menagerie's data: %w", err)
		}
		if done > 0 {
			return nil
		}
		if err := fn(tx); err != nil {
			return err
		}
		ran = true
		_, err := tx.exec(marked, id, time.Now().UTC().Format(time.RFC3339))
		return err
	})
	return ran && err == nil, err
}

// Imported says that the import's mark is in the data.
func (s *Store) Imported(ctx context.Context, id int) (done bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		var n int
		if err := t.tx.QueryRowContext(ctx, `SELECT count(*) FROM imports WHERE id = ?`, id).Scan(&n); err != nil {
			return fmt.Errorf("Menagerie's data: %w", err)
		}
		done = n > 0
		return nil
	})
	return done, err
}

// nullable stores "" as NULL.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
