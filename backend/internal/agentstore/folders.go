// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
//   references: [menagerie-data-loss, workspace-root]
// ---

package agentstore

import (
	"context"
	"database/sql"
	"errors"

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

// HasFolders records the workspaces that a first start took over, and the workspace root in
// which it found them, "" when it looked at none. Without it a later look has to know the root
// by them.
func (t *Tx) HasFolders(names []string, root string) error {
	for _, name := range names {
		if err := t.HasFolder(name); err != nil {
			return err
		}
	}
	if root == "" {
		return nil
	}
	_, err := t.exec(`UPDATE host SET root_identity = ?`, root)
	return err
}

// hosts says that a folder is the workspace root of this host, which it is while Open has
// taken no other one since. What was found or made in another one says nothing.
func (t *Tx) hosts(root string) (bool, error) {
	known, err := t.Known()
	return err == nil && root != "" && known.Identity == root, err
}

// Found records that a workspace's folder is there, in the root with the identity in, and
// that it is the workspace that the stored assignments give the name, unless that one has
// ended. It is false, and records nothing, when that is not the host's root.
func (s *Store) Found(ctx context.Context, name, in string) (recorded bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		if recorded, err = t.hosts(in); err != nil || !recorded {
			return err
		}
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
	return recorded && err == nil, err
}

// Gone records that a workspace's folder is not in the root with the identity in, where it
// was looked for after the data said was of it. The workspace that it was ends, and so does
// the one that the stored assignments give the name: a folder that comes there later is of
// another one, unless a create makes it. What only a workspace has goes with it. The
// container names and keys that the host still holds stay, until each is released.
//
// It is false, and records nothing, when that is not the host's root, and when the data say
// something else of the folder by now: a create has made it since.
func (s *Store) Gone(ctx context.Context, name string, was Folder, in string) (recorded bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		if recorded, err = t.hosts(in); err != nil || !recorded {
			return err
		}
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

// made records that a create has made the folder of its workspace in the root with the
// identity in, and is false when that is not the host's. The host can have looked for the
// folder before, and found that it is not there.
func (s *Store) made(ctx context.Context, name, id, in string) (recorded bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		if recorded, err = t.hosts(in); err != nil || !recorded {
			return err
		}
		if _, err := t.exec(`DELETE FROM ended_workspaces WHERE id = ?`, id); err != nil {
			return err
		}
		if err := t.HasFolder(name); err != nil {
			return err
		}
		_, err := t.Take(name, id)
		return err
	})
	return recorded && err == nil, err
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

// Open opens the workspace root, and refuses, with a *workspace.Unusable, one that cannot be
// read or that is not this host's. It remembers another folder that is.
//
// An operator can say that another folder is the root from now on, with a file in it. That
// file is taken in three steps: the data say of which folder it is being taken, it is
// removed, and the data have that folder as the root. A stop after any of them loses
// nothing, because the next look goes on from what the data say, and the file counts for no
// other folder and not twice.
func (s *Store) Open(ctx context.Context, root *workspace.Root) (*workspace.Opened, error) {
	opened, err := root.Open()
	if err != nil {
		return nil, &workspace.Unusable{Message: err.Error()}
	}
	if err := s.accept(ctx, root, opened); err != nil {
		return nil, errors.Join(err, opened.Close())
	}
	return opened, nil
}

func (s *Store) accept(ctx context.Context, root *workspace.Root, opened *workspace.Opened) error {
	is := opened.Identity()
	taking := func(identity string) error {
		return s.Update(ctx, func(t *Tx) error {
			_, err := t.exec(`UPDATE host SET accepting_root = ?`, nullable(identity))
			return err
		})
	}
	var known workspace.Known
	var accepting string
	if err := s.Update(ctx, func(t *Tx) (err error) {
		if known, err = t.Known(); err != nil {
			return err
		}
		_, err = t.row(`SELECT coalesce(accepting_root, '') FROM host`, nil, &accepting)
		return err
	}); err != nil {
		return err
	}
	said := opened.Accepted()
	switch {
	case known.Is(opened):
		if said {
			// It says nothing that is not so already, and must not count later.
			_ = opened.Accept()
		}
		if known.Identity == is && accepting == "" {
			return nil
		}
	case said:
		if accepting != is {
			if err := taking(is); err != nil {
				return err
			}
		}
		if err := opened.Accept(); err != nil {
			return errors.Join(err, taking(""))
		}
	case accepting == is:
		// Its file was removed, and this process stopped before it said what follows.
	default:
		return known.NotTheHosts(root.Path())
	}
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`UPDATE host SET root_identity = ?, accepting_root = NULL`, is)
		return err
	})
}

// See lists the workspace root; see Open.
func (s *Store) See(ctx context.Context, root *workspace.Root) (seen workspace.Sight, err error) {
	opened, err := s.Open(ctx, root)
	if err != nil {
		return seen, err
	}
	defer opened.Close()
	names, err := opened.Names()
	if err != nil {
		return seen, &workspace.Unusable{Message: err.Error()}
	}
	return workspace.Sight{Identity: opened.Identity(), Names: names}, nil
}

// SeeFolder says whether a workspace's folder is in the workspace root; see Open.
func (s *Store) SeeFolder(ctx context.Context, root *workspace.Root, name string) (there bool, err error) {
	opened, err := s.Open(ctx, root)
	if err != nil {
		return false, err
	}
	defer opened.Close()
	folder, err := opened.Folder(name)
	if err != nil {
		return false, &workspace.Unusable{Message: err.Error()}
	}
	return folder != "", nil
}
