// ---
// relationships:
//   implements: [controller-and-agents, menagerie, keep-menagerie-data-in-sqlite]
//   references: menagerie-data-loss
// ---

// Package agentstore keeps an agent's own data in one SQLite database that only the
// agent opens. It has three parts that never write over each other:
//
//   - The assignments: the last numbered document of the controller, as it came. The
//     next one replaces it whole, and an older one that is still on its way changes
//     nothing.
//   - The workspace root as it was last seen: which folder it is and when that was, the workspaces whose
//     folders are in it, and which workspace each of them is. A database that is made anew
//     beside no other knows none of it. Somebody then has to tell which workspaces the host
//     has before anything can be missing: the start that takes them over, or the first
//     assignments, whose workspaces are taken for folders that were there. So an agent that
//     lost its data, or one that took the place of another, does not take the folder that it
//     finds for the host's root because it knows of no workspace.
//   - What this host holds: the container names bound and the Xolotl keys issued here,
//     the folder a delete began to remove, the name of a workspace's key and the
//     values its bindings read, once a job named them, the selection revision applied
//     to its binding or that failed, and a repository that the controller is being
//     asked to record. Only this host's jobs change it.
//
// An install that becomes the agent of another controller also has an offer of what managers
// had registered there. Until the controller has settled it, the assignments are the ones that
// this host made of its own data; see Offer.
//
// A name of a key and a value never change once they are given. So what a job named is
// known here at once, whatever assignment is stored or comes after it, and an
// assignment that lacks it is older.
//
// What an assignment gives is for one workspace, which it names by an ID, and not for
// whatever folder has the name. A folder is a workspace from the moment an assignment, a
// command or the create that made it says which. When the folder is found gone, that
// workspace has ended here: this is remembered, so that no assignment gives anything to a
// folder that comes there later, however late it is. What a job named goes with the
// workspace. What the host holds for it stays until it is released.
//
// Every change is one transaction, and foreign keys are enforced, so a container name
// or a key belongs to one workspace of this host at a time. The database holds no
// secret.
package agentstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// DefaultPath is the database in Menagerie's data volume, beside the controller's when
// one process has both roles.
const DefaultPath = "/var/lib/menagerie/state/agent.db"

// migrations bring the schema from the version of their index to the next. A later
// task appends its own; none is ever changed once released.
var migrations = []string{
	// 1: the host's name, its workspace root and the assignments the controller sent; the
	// folders that are there, each with the workspace that it is, and the workspaces whose
	// folder has gone; and what the host holds for each workspace. told says that somebody
	// has said which workspaces the host has, or that it has none. offer is what it hands
	// over to its controller, and offer_settled that this has answered.
	`CREATE TABLE host (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		name TEXT CHECK (name != ''),
		root_identity TEXT CHECK (root_identity != ''),
		accepting_root TEXT CHECK (accepting_root != ''),
		root_seen_at INTEGER,
		told INTEGER NOT NULL DEFAULT 0 CHECK (told IN (0, 1)),
		assignment_revision INTEGER NOT NULL DEFAULT 0,
		offer TEXT CHECK (offer != ''),
		offer_settled INTEGER NOT NULL DEFAULT 0 CHECK (offer_settled = 0 OR offer_settled = 1 AND offer IS NOT NULL)
	);
	INSERT INTO host (id) VALUES (1);
	CREATE TABLE assignments (
		workspace TEXT PRIMARY KEY CHECK (workspace != ''),
		workspace_id TEXT NOT NULL,
		role TEXT NOT NULL,
		document TEXT NOT NULL
	);
	CREATE TABLE folders (
		name TEXT PRIMARY KEY CHECK (name != ''),
		workspace_id TEXT UNIQUE CHECK (workspace_id != '')
	);
	CREATE TABLE ended_workspaces (
		id TEXT PRIMARY KEY CHECK (id != ''),
		name TEXT NOT NULL
	);
	CREATE TABLE workspaces (
		name TEXT PRIMARY KEY CHECK (name != ''),
		removing TEXT CHECK (removing != ''),
		xolotl_key TEXT CHECK (xolotl_key != ''),
		policy_values TEXT NOT NULL DEFAULT '{}',
		applied_revision INTEGER,
		apply_failure TEXT,
		failed_revision INTEGER,
		declared TEXT,
		recording_job TEXT CHECK (recording_job != ''),
		recording_process TEXT CHECK ((recording_process IS NULL) = (recording_job IS NULL)),
		CHECK ((apply_failure IS NULL) = (failed_revision IS NULL))
	);
	CREATE TABLE container_names (
		name TEXT PRIMARY KEY CHECK (name != ''),
		workspace TEXT NOT NULL REFERENCES workspaces(name),
		agent TEXT CHECK (agent != ''),
		current INTEGER NOT NULL DEFAULT 0 CHECK (current IN (0, 1)),
		binding_id TEXT CHECK (binding_id != '')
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
	// 2: the moves that this host takes part in, with the containers whose restart policy each
	// changed, and the folders that are copies and no workspaces. volumes has when Docker made
	// each, by which another of its name is known, and whole
	// what its move has copied to the end. The moves that have ended here take no step.
	`CREATE TABLE moves (
		workspace TEXT PRIMARY KEY CHECK (workspace != ''),
		move_id TEXT NOT NULL CHECK (move_id != ''),
		side TEXT NOT NULL CHECK (side IN ('source', 'destination')),
		containers TEXT NOT NULL
	);
	CREATE TABLE copies (
		workspace TEXT PRIMARY KEY CHECK (workspace != ''),
		state TEXT NOT NULL CHECK (state IN ('old', 'incomplete')),
		move_id TEXT NOT NULL,
		bytes INTEGER NOT NULL,
		volumes TEXT NOT NULL,
		whole TEXT NOT NULL DEFAULT '[]',
		made_at INTEGER NOT NULL
	);
	CREATE TABLE ended_moves (
		id TEXT PRIMARY KEY CHECK (id != ''),
		how TEXT NOT NULL CHECK (how IN ('settled', 'left', 'undone'))
	);`,
}

// SchemaVersion is the version of the schema this Menagerie reads and writes.
var SchemaVersion = len(migrations)

// ErrNewer means the database was written by a newer Menagerie.
var ErrNewer = errors.New("the agent's data is newer than this Menagerie")

// Exists says that there is an agent's data at path. A database without a schema is none: a
// start that made it stopped before it had one.
func Exists(path string) (bool, error) {
	version, _, err := look(path)
	return version > 0, err
}

// ErrDamaged means that a file is no database that can be read, as one of which only a part
// was written.
var ErrDamaged = errors.New("it is not a whole database")

// Whole says that the database at path has all that a division wrote to it, which it
// does in one transaction, with the marks of the imports. It is ErrDamaged for a file that
// is no database.
func Whole(path string) (bool, error) {
	_, whole, err := look(path)
	var refused *sqlite.Error
	if errors.As(err, &refused) && (refused.Code()&0xff == sqlite3.SQLITE_NOTADB || refused.Code()&0xff == sqlite3.SQLITE_CORRUPT) {
		return false, fmt.Errorf("%w: %s: %w", ErrDamaged, path, err)
	}
	return whole, err
}

// look reads how far a database is, and changes nothing in it.
func look(path string) (version int, whole bool, err error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	} else if err != nil {
		return 0, false, failed(err)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return 0, false, failed(err)
	}
	defer db.Close()
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version == 0 {
		return 0, false, failed(err)
	}
	var marks int
	if err := db.QueryRow(`SELECT count(*) FROM imports`).Scan(&marks); err != nil {
		return version, false, failed(err)
	}
	return version, marks > 0, nil
}

// NameIn is the name of the host in the agent's database at path, "" for none and without a
// database. It changes nothing in it.
func NameIn(path string) (name string, err error) {
	if there, err := Exists(path); err != nil || !there {
		return "", err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return "", failed(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT coalesce(name, '') FROM host`).Scan(&name); err != nil {
		return "", failed(err)
	}
	return name, nil
}

// Store is an agent's data.
type Store struct {
	db   *sql.DB
	path string
	// deciding has one place for whoever decides about the workspace root.
	deciding chan struct{}
	// good says that this process last found the host's root there, and stored when.
	good atomic.Bool
	// refused is the file with which an operator accepts a root that was last refused, and in
	// which root, both "" once the host's was there again. Whoever decides has it.
	refused struct{ root, file string }

	// reached is called at each point of a decision about the root between which the data can
	// change: a test's hook, nil otherwise.
	reached func(point string)
}

// Open opens the database at path, and creates it with its folder when there is none.
// It upgrades an older schema in one transaction and refuses a newer one.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("the agent's data: %w", err)
	}
	// One connection: every change is serialized, and foreign keys, which
	// SQLite sets per connection, hold for all of them.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("the agent's data %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path, deciding: make(chan struct{}, 1)}
	if err := s.open(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("the agent's data %s: %w", path, err)
	}
	return s, nil
}

func (s *Store) open() error {
	if err := s.migrate(); err != nil {
		return err
	}
	if _, err := s.db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		return err
	}
	return os.Chmod(s.path, 0o600)
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Path is the database's file.
func (s *Store) Path() string { return s.path }

func (s *Store) migrate() error {
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read the schema version: %w", err)
	}
	if version > SchemaVersion {
		return fmt.Errorf("%w: it has schema version %d, and this Menagerie reads up to %d; run the newer Menagerie, or restore the data volume from a backup this release wrote", ErrNewer, version, SchemaVersion)
	}
	if version == SchemaVersion {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for v := version; v < SchemaVersion; v++ {
		if _, err := tx.Exec(migrations[v]); err != nil {
			return fmt.Errorf("upgrade the schema to version %d: %w", v+1, err)
		}
	}
	// PRAGMA takes no parameter; the version is this package's own number.
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// Tx is one transaction on the data.
type Tx struct {
	ctx context.Context
	tx  *sql.Tx
}

// Update runs fn in one transaction, which commits when fn returns nil and
// changes nothing otherwise. fn must not call the Store: the transaction holds
// its only connection.
func (s *Store) Update(ctx context.Context, fn func(*Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return failed(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(&Tx{ctx: ctx, tx: tx}); err != nil {
		return err
	}
	return failed(tx.Commit())
}

// failed names the data in an error of the database.
func failed(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("the agent's data: %w", err)
}

func (t *Tx) exec(query string, args ...any) (sql.Result, error) {
	result, err := t.tx.ExecContext(t.ctx, query, args...)
	return result, failed(err)
}

// row scans one row into dest, and says whether there was one.
func (t *Tx) row(query string, args []any, dest ...any) (bool, error) {
	err := t.tx.QueryRowContext(t.ctx, query, args...).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, failed(err)
}

// rows calls scan for each row.
func (t *Tx) rows(query string, args []any, scan func(*sql.Rows) error) error {
	rows, err := t.tx.QueryContext(t.ctx, query, args...)
	if err != nil {
		return failed(err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return failed(err)
		}
	}
	return failed(errors.Join(rows.Err(), rows.Close()))
}

// Import runs fn and records the import's mark in one transaction, unless the
// mark is already there. It says whether fn ran.
func (s *Store) Import(ctx context.Context, id int, fn func(*Tx) error) (ran bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		var at string
		if done, err := t.row(`SELECT done_at FROM imports WHERE id = ?`, []any{id}, &at); err != nil || done {
			return err
		}
		if err := fn(t); err != nil {
			return err
		}
		ran = true
		return t.Imported(id)
	})
	return ran && err == nil, err
}

// Lacks says that an import has not run.
func (s *Store) Lacks(ctx context.Context, id int) (lacks bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		var at string
		done, err := t.row(`SELECT done_at FROM imports WHERE id = ?`, []any{id}, &at)
		lacks = !done
		return err
	})
	return lacks, err
}

// Imported records an import's mark.
func (t *Tx) Imported(id int) error {
	_, err := t.exec(`INSERT INTO imports (id, done_at) VALUES (?, ?) ON CONFLICT DO NOTHING`, id, time.Now().UTC().Format(time.RFC3339))
	return err
}

// Name is the name that Docker last gave the host, "" while it gave none.
func (s *Store) Name(ctx context.Context) (name string, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		_, err := t.row(`SELECT coalesce(name, '') FROM host`, nil, &name)
		return err
	})
	return name, err
}

// SetName records the name of the host.
func (s *Store) SetName(ctx context.Context, name string) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`UPDATE host SET name = ?`, name)
		return err
	})
}

// nullable stores "" as NULL.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func encode(v any) (string, error) {
	raw, err := json.Marshal(v)
	return string(raw), err
}
