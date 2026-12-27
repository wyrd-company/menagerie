// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
//   references: [menagerie-data-loss, workspace-root]
// ---

package agentstore

import (
	"context"
	"database/sql"

	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Folder is the folder of a workspace's name as this host last found it.
type Folder struct {
	// There says that it is there.
	There bool
	// ID is the workspace that it is, "" while no assignment has said which.
	ID string
}

// Folder is the folder of a workspace's name as this host last found it.
func (t *Tx) Folder(name string) (f Folder, err error) {
	f.There, err = t.row(`SELECT coalesce(workspace_id, '') FROM folders WHERE name = ?`, []any{name}, &f.ID)
	return f, err
}

// Ended says that this host has found the folder of a workspace gone. No folder is that
// workspace any more, whatever an assignment says.
func (t *Tx) Ended(id string) (ended bool, err error) {
	return t.row(`SELECT 1 FROM ended_workspaces WHERE id = ?`, []any{id}, new(int))
}

// AssignedID is the workspace that the stored assignments give a name, "" for none.
func (t *Tx) AssignedID(name string) (id string, err error) {
	_, err = t.row(`SELECT workspace_id FROM assignments WHERE workspace = ?`, []any{name}, &id)
	return id, err
}

// Take has the folder that is there be the workspace with this ID, which an assignment or a
// command names, unless that one has ended. One that it was before ends: the controller
// that says so knows it no more.
func (t *Tx) Take(name, id string) (taken bool, err error) {
	f, err := t.Folder(name)
	if err != nil || !f.There || f.ID == id || id == "" {
		return false, err
	}
	if ended, err := t.Ended(id); err != nil || ended {
		return false, err
	}
	if err := t.end(name, f.ID); err != nil {
		return false, err
	}
	_, err = t.exec(`UPDATE folders SET workspace_id = ? WHERE name = ?`, id, name)
	return err == nil, err
}

func (t *Tx) end(name, id string) error {
	if id == "" {
		return nil
	}
	_, err := t.exec(`INSERT INTO ended_workspaces (id, name) VALUES (?, ?) ON CONFLICT DO NOTHING`, id, name)
	return err
}

// HasFolder records that a workspace's folder is there.
func (t *Tx) HasFolder(name string) error {
	_, err := t.exec(`INSERT INTO folders (name) VALUES (?) ON CONFLICT DO NOTHING`, name)
	return err
}

// Found records that a workspace's folder is there, and that it is the workspace that the
// stored assignments give the name, unless that one has ended.
func (s *Store) Found(ctx context.Context, name string) error {
	return s.Update(ctx, func(t *Tx) error {
		if err := t.HasFolder(name); err != nil {
			return err
		}
		id, err := t.AssignedID(name)
		if err != nil {
			return err
		}
		_, err = t.Take(name, id)
		return err
	})
}

// Gone records that a workspace's folder is not there, which was looked for after the data
// said was of it. The workspace that it was ends, and so does the one that the stored
// assignments give the name: a folder that comes there later is of another one, unless a
// create makes it. What only a workspace has goes with it. The container names and keys that
// the host still holds stay, until each is released.
//
// It is false, and records nothing, when the data say something else of the folder by now: a
// create has made it since.
func (s *Store) Gone(ctx context.Context, name string, was Folder) (recorded bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		now, err := t.Folder(name)
		if err != nil {
			return err
		}
		if recorded = now == was; !recorded {
			return nil
		}
		return t.gone(name, now)
	})
	return recorded && err == nil, err
}

func (t *Tx) gone(name string, folder Folder) error {
	assigned, err := t.AssignedID(name)
	if err != nil {
		return err
	}
	for _, id := range []string{folder.ID, assigned} {
		if err := t.end(name, id); err != nil {
			return err
		}
	}
	if _, err := t.exec(`DELETE FROM folders WHERE name = ?`, name); err != nil {
		return err
	}
	if _, err := t.exec(`UPDATE workspaces SET xolotl_key = NULL, policy_values = '{}', applied_revision = NULL, apply_failure = NULL, failed_revision = NULL,
		declared = NULL, recording_job = NULL, recording_process = NULL WHERE name = ?`, name); err != nil {
		return err
	}
	_, err = t.exec(`DELETE FROM workspaces WHERE name = ? AND removing IS NULL AND NOT EXISTS (SELECT 1 FROM container_names WHERE workspace = workspaces.name)
		AND NOT EXISTS (SELECT 1 FROM xolotl_keys WHERE workspace = workspaces.name)`, name)
	return err
}

// Made records that a create has made the folder of its workspace. The host can have
// looked for the folder before, and found that it is not there.
func (s *Store) Made(ctx context.Context, name, id string) error {
	return s.Update(ctx, func(t *Tx) error {
		if _, err := t.exec(`DELETE FROM ended_workspaces WHERE id = ?`, id); err != nil {
			return err
		}
		if err := t.HasFolder(name); err != nil {
			return err
		}
		_, err := t.Take(name, id)
		return err
	})
}

// Known is the workspace root as it was last seen to be this host's.
func (s *Store) Known(ctx context.Context) (known workspace.Known, err error) {
	err = s.Update(ctx, func(t *Tx) error { known, err = t.Known(); return err })
	return known, err
}

// Known is the workspace root as it was last seen; see Store.Known.
func (t *Tx) Known() (known workspace.Known, err error) {
	if _, err := t.row(`SELECT coalesce(root_identity, '') FROM host`, nil, &known.Identity); err != nil {
		return known, err
	}
	err = t.rows(`SELECT name FROM folders ORDER BY name`, nil, func(r *sql.Rows) error {
		var name string
		err := r.Scan(&name)
		known.Folders = append(known.Folders, name)
		return err
	})
	return known, err
}

// SeeFolder says whether a workspace's folder is in the workspace root, and refuses, with a
// *workspace.Unusable, a root that See does.
func (s *Store) SeeFolder(ctx context.Context, root *workspace.Root, name string) (there bool, err error) {
	seen, err := s.See(ctx, root)
	if err != nil {
		return false, err
	}
	there, in, err := root.SeeFolder(name)
	if err != nil {
		return false, &workspace.Unusable{Message: err.Error()}
	}
	if in != seen.Identity {
		return false, &workspace.Unusable{Message: "the workspace root " + root.Path() + " was replaced as it was looked at"}
	}
	return there, nil
}

// See looks at the workspace root, and refuses, with a *workspace.Unusable, one that cannot
// be listed or that is not this host's. It remembers another folder that is.
func (s *Store) See(ctx context.Context, root *workspace.Root) (seen workspace.Sight, err error) {
	if seen, err = root.See(); err != nil {
		return seen, &workspace.Unusable{Message: err.Error()}
	}
	return seen, s.Update(ctx, func(t *Tx) error {
		known, err := t.Known()
		switch {
		case err != nil:
			return err
		case !known.Is(seen):
			return known.NotTheHosts(root.Path())
		case known.Identity == seen.Identity:
			return nil
		}
		_, err = t.exec(`UPDATE host SET root_identity = ?`, seen.Identity)
		return err
	})
}
