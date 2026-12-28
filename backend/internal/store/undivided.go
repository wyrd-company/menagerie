// ---
// relationships:
//   implements: [controller-and-agents, menagerie]
//   references: menagerie-data-loss
// ---

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// Undivided is a database of the time before the agent had its own: it holds what the
// controller decided and what its host holds. The imports of earlier releases run on
// it, and Divide ends it. Nothing else opens one.
type Undivided struct{ *Store }

// Stage is how far a database is.
type Stage int

const (
	// Missing is a database that is not there, or in which nothing is: a start that made it
	// stopped before it had a schema.
	Missing Stage = iota
	// NotDivided is one of an earlier release, or of a start that has not divided it yet.
	NotDivided
	// IsDivided is the controller's.
	IsDivided
)

// StageOf is how far the database at path is.
func StageOf(path string) (Stage, error) {
	switch version, err := versionOf(path); {
	case err != nil:
		return Missing, err
	case version == 0:
		return Missing, nil
	case version <= undividedVersion:
		return NotDivided, nil
	}
	return IsDivided, nil
}

// OpenUndivided opens a database that is not divided, and creates one when there is none.
func OpenUndivided(path string) (*Undivided, error) {
	version, err := versionOf(path)
	if err != nil {
		return nil, err
	}
	if version > undividedVersion {
		return nil, fmt.Errorf("Menagerie's data %s is divided already", path)
	}
	s, err := openAt(path, undividedVersion, false)
	if err != nil {
		return nil, err
	}
	return &Undivided{s}, nil
}

// CopyUndivided writes a consistent copy of a database that is not divided beside it, as
// it is, for a return to the release that wrote it. It returns the copy's path, or ""
// when there is no database or a copy of it stands already. A copy is never replaced:
// one that says something else, as after a return, keeps its name, and the new one
// gets a number.
func CopyUndivided(ctx context.Context, path string) (made string, err error) {
	version, err := versionOf(path)
	if err != nil || version == 0 || version > releasedUndivided {
		// Only this release raised the version above that, after it had made the copy.
		return "", err
	}
	db, err := connect(path, true)
	if err != nil {
		return "", err
	}
	defer db.Close()
	unfinished := path + copySuffix + ".new"
	if err := os.Remove(unfinished); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("Menagerie's data: %w", err)
	}
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, unfinished); err != nil {
		return "", fmt.Errorf("Menagerie's data: copy %s: %w", path, err)
	}
	if err := os.Chmod(unfinished, 0o600); err != nil {
		return "", fmt.Errorf("Menagerie's data: %w", err)
	}
	fresh, err := os.ReadFile(unfinished)
	if err != nil {
		return "", fmt.Errorf("Menagerie's data: %w", err)
	}
	for n := 1; ; n++ {
		to := path + copySuffix
		if n > 1 {
			to = fmt.Sprintf("%s-%d", to, n)
		}
		stands, err := os.ReadFile(to)
		if errors.Is(err, os.ErrNotExist) {
			return to, Settle(unfinished, to)
		}
		if err != nil {
			return "", fmt.Errorf("Menagerie's data: %w", err)
		}
		if slices.Equal(stands, fresh) {
			return "", os.Remove(unfinished)
		}
	}
}

// copySuffix ends the name of the copy of an undivided database.
const copySuffix = ".before-split"

// releasedUndivided is the last version of the schema that a release wrote and that was
// not divided.
const releasedUndivided = 8

// Settle gives a file that was written whole its name, so that a stop at any point leaves
// it whole or not there. It returns once both are on the disk.
func Settle(from, to string) error {
	file, err := os.Open(from)
	if err != nil {
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	folder, err := os.Open(filepath.Dir(to))
	if err != nil {
		return err
	}
	return errors.Join(folder.Sync(), folder.Close())
}

// UndividedTx is one transaction on an undivided database.
type UndividedTx struct{ *Tx }

// Update runs fn in one transaction; see Store.Update.
func (u *Undivided) Update(ctx context.Context, fn func(UndividedTx) error) error {
	return u.Store.Update(ctx, func(t *Tx) error { return fn(UndividedTx{t}) })
}

// Lacks says that one of these imports has not run.
func (s *Store) Lacks(ctx context.Context, ids ...int) (lacks bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		lacks = false
		for _, id := range ids {
			done, err := t.holder(`SELECT done_at FROM imports WHERE id = ?`, id)
			if err != nil {
				return err
			}
			lacks = lacks || done == ""
		}
		return nil
	})
	return lacks, err
}

// Import runs fn once; see Store.Import.
func (u *Undivided) Import(ctx context.Context, id int, fn func(UndividedTx) error) (bool, error) {
	return u.Store.Import(ctx, id, func(t *Tx) error { return fn(UndividedTx{t}) })
}

// AddWorkspace gives a workspace its data, unless it has some.
func (t UndividedTx) AddWorkspace(name string) error {
	_, err := t.exec(`INSERT INTO workspaces (name) VALUES (?) ON CONFLICT (name) DO NOTHING`, name)
	return err
}

// Exists says that the data holds a workspace of that name.
func (t UndividedTx) Exists(name string) (bool, error) {
	found, err := t.holder(`SELECT name FROM workspaces WHERE name = ?`, name)
	return found != "", err
}

// SetWorkspaceTemplate makes a registered template the workspace's.
func (t UndividedTx) SetWorkspaceTemplate(workspace, id string) error {
	_, err := t.exec(`UPDATE workspaces SET template = ? WHERE name = ?`, id, workspace)
	return err
}

// HeldName is a container name that is bound for a workspace, with the Wyrwood agent it
// is bound on, "" for none known, and the ID of its binding.
type HeldName struct {
	Name, Agent, BindingID string
	Current                bool
}

// HeldKey is a Xolotl key that was issued for a workspace.
type HeldKey struct{ Policy, Name string }

func (k HeldKey) String() string { return k.Policy + "/" + k.Name }

// HoldName records a container name that no other workspace holds as the workspace's, on
// agent ("" for none), and as its current one when current is true.
func (t UndividedTx) HoldName(workspace, name, agent string, current bool) error {
	if err := t.AddWorkspace(workspace); err != nil {
		return err
	}
	if current {
		if _, err := t.exec(`UPDATE container_names SET current = 0 WHERE workspace = ? AND name != ?`, workspace, name); err != nil {
			return err
		}
	}
	_, err := t.exec(`INSERT INTO container_names (name, workspace, agent, current) VALUES (?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET agent = excluded.agent, current = excluded.current`,
		name, workspace, nullable(agent), current)
	return err
}

// HoldKey records a Xolotl key that no other workspace holds as the workspace's.
func (t UndividedTx) HoldKey(workspace string, key HeldKey) error {
	if err := t.AddWorkspace(workspace); err != nil {
		return err
	}
	_, err := t.exec(`INSERT INTO xolotl_keys (policy, name, workspace) VALUES (?, ?, ?) ON CONFLICT (policy, name) DO NOTHING`,
		key.Policy, key.Name, workspace)
	return err
}

// SetRemoving records the folder, by its device and inode, that a delete of the
// workspace began to remove.
func (t UndividedTx) SetRemoving(workspace, folder string) error {
	_, err := t.exec(`UPDATE workspaces SET removing = ? WHERE name = ?`, nullable(folder), workspace)
	return err
}

// Declared are the policies, values and key that a workspace's definition declares to an
// earlier release.
type Declared struct {
	Policies []string          `json:"policies"`
	Values   map[string]string `json:"values"`
	Key      *HeldKey          `json:"-"`
}

// ImportSelection takes over what an earlier release's definition declares. While the
// workspace's binding is still to be read, which bound says, the declared policies and
// values wait for the case that Wyrwood shows none, frozen before an upgrade can replace
// the files they come from. Otherwise they are the selection.
func (t UndividedTx) ImportSelection(name string, declared Declared, bound bool) error {
	var identity any
	if declared.Key != nil {
		raw, err := json.Marshal(declared.Key)
		if err != nil {
			return err
		}
		identity = string(raw)
	}
	fallback, err := json.Marshal(declared)
	if err != nil {
		return err
	}
	if _, err := t.exec(`UPDATE workspaces SET selection_imported = 0, xolotl_identity = ?, selection_import_fallback = ?, selection_revision = selection_revision + 1 WHERE name = ?`,
		identity, string(fallback), name); err != nil || bound {
		return err
	}
	settings, err := t.PolicySettings()
	if err != nil {
		return err
	}
	policies := slices.Concat(declared.Policies, settings.Required)
	slices.Sort(policies)
	if err := t.replacePolicies(name, slices.Compact(policies)); err != nil {
		return err
	}
	values := declared.Values
	if values == nil {
		values = map[string]string{}
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	_, err = t.exec(`UPDATE workspaces SET selection_revision = selection_revision + 1, selection_imported = 1, policy_values = ? WHERE name = ?`, string(raw), name)
	return err
}

// Holding is what an undivided database has for a workspace and the agent keeps.
type Holding struct {
	Workspace string
	Names     []HeldName
	Keys      []HeldKey
	// Key is the name of the workspace's key as policy/name, "" for none, and Values
	// are those its bindings read.
	Key      string
	Values   map[string]string
	Removing string
	// AppliedRevision is the selection revision its binding has, nil for none known, and
	// Failure is why SelectionRevision could not be applied.
	AppliedRevision   *int64
	Failure           *ApplyFailure
	SelectionRevision int64
	// Imported says that the data has the selection. Declared is what it is taken from
	// otherwise when Wyrwood shows no binding.
	Imported bool
	Declared Declared
}

// Holding reads what the agent keeps of a workspace.
func (t UndividedTx) Holding(workspace string) (out Holding, err error) {
	out.Workspace = workspace
	names, err := t.tx.QueryContext(t.ctx, `SELECT name, coalesce(agent, ''), coalesce(binding_id, ''), current FROM container_names WHERE workspace = ? ORDER BY name`, workspace)
	if err != nil {
		return out, fmt.Errorf("Menagerie's data: %w", err)
	}
	defer names.Close()
	for names.Next() {
		var n HeldName
		if err := names.Scan(&n.Name, &n.Agent, &n.BindingID, &n.Current); err != nil {
			return out, fmt.Errorf("Menagerie's data: %w", err)
		}
		out.Names = append(out.Names, n)
	}
	if err := errors.Join(names.Err(), names.Close()); err != nil {
		return out, fmt.Errorf("Menagerie's data: %w", err)
	}
	keys, err := t.tx.QueryContext(t.ctx, `SELECT policy, name FROM xolotl_keys WHERE workspace = ? ORDER BY policy, name`, workspace)
	if err != nil {
		return out, fmt.Errorf("Menagerie's data: %w", err)
	}
	defer keys.Close()
	for keys.Next() {
		var k HeldKey
		if err := keys.Scan(&k.Policy, &k.Name); err != nil {
			return out, fmt.Errorf("Menagerie's data: %w", err)
		}
		out.Keys = append(out.Keys, k)
	}
	if err := errors.Join(keys.Err(), keys.Close()); err != nil {
		return out, fmt.Errorf("Menagerie's data: %w", err)
	}
	var applied sql.NullInt64
	var removing, failure, identity sql.NullString
	var values, declared string
	if err := t.tx.QueryRowContext(t.ctx, `SELECT removing, applied_revision, apply_failure, selection_revision, selection_imported, policy_values, xolotl_identity, selection_import_fallback
		FROM workspaces WHERE name = ?`, workspace).Scan(&removing, &applied, &failure, &out.SelectionRevision, &out.Imported, &values, &identity, &declared); err != nil {
		return out, fmt.Errorf("Menagerie's data: %w", err)
	}
	out.Removing = removing.String
	if applied.Valid {
		out.AppliedRevision = &applied.Int64
	}
	if failure.Valid {
		if err := json.Unmarshal([]byte(failure.String), &out.Failure); err != nil {
			return out, fmt.Errorf("Menagerie's data: %w", err)
		}
	}
	if identity.Valid {
		var key HeldKey
		if err := json.Unmarshal([]byte(identity.String), &key); err != nil {
			return out, fmt.Errorf("Menagerie's data: %w", err)
		}
		out.Key = key.String()
	}
	return out, errors.Join(json.Unmarshal([]byte(values), &out.Values), json.Unmarshal([]byte(declared), &out.Declared))
}

// Divided is what Divide gives its caller: what the agent keeps, and the transaction, in
// which the data are the controller's alone by then.
type Divided struct {
	Holdings []Holding
	// Imports are the marks of the imports that ran.
	Imports []int
	Tx      *Tx
}

// Divide takes what the agent keeps out of the database, in one transaction. Before that
// commits, keep has to have written the agent's part where the next start finds it: it
// gets that part and the data that stay, both of one moment. When it fails, or
// the process stops before the commit, the database is undivided as before. It ends the
// Undivided: open the database with Open from then on.
func (u *Undivided) Divide(ctx context.Context, keep func(Divided) error) error {
	path := u.Path()
	if err := u.Close(); err != nil {
		return fmt.Errorf("Menagerie's data: %w", err)
	}
	db, err := connect(path, false)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("Menagerie's data: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	t := &Tx{ctx: ctx, tx: tx}
	out := Divided{Tx: t}
	names, err := t.Workspaces()
	if err != nil {
		return err
	}
	for _, name := range names {
		h, err := UndividedTx{t}.Holding(name)
		if err != nil {
			return err
		}
		out.Holdings = append(out.Holdings, h)
	}
	marks, err := tx.QueryContext(ctx, `SELECT id FROM imports ORDER BY id`)
	if err != nil {
		return fmt.Errorf("Menagerie's data: %w", err)
	}
	defer marks.Close()
	for marks.Next() {
		var id int
		if err := marks.Scan(&id); err != nil {
			return fmt.Errorf("Menagerie's data: %w", err)
		}
		out.Imports = append(out.Imports, id)
	}
	if err := errors.Join(marks.Err(), marks.Close()); err != nil {
		return fmt.Errorf("Menagerie's data: %w", err)
	}
	if err := upgrade(tx, undividedVersion, undividedVersion+1); err != nil {
		return fmt.Errorf("Menagerie's data %s: %w", path, err)
	}
	var table string
	if err := tx.QueryRowContext(ctx, `SELECT "table" FROM pragma_foreign_key_check LIMIT 1`).Scan(&table); err == nil {
		return fmt.Errorf("Menagerie's data %s: dividing it leaves a row of %s that refers to nothing", path, table)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("Menagerie's data: %w", err)
	}
	if err := keep(out); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("Menagerie's data %s: divide it: %w", path, err)
	}
	return nil
}
