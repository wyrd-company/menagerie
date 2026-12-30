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
	"reflect"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Folder is the folder of a workspace's name as this host last found it.
type Folder struct {
	// There says that it is there.
	There bool
	// ID is the workspace that it is, "" while neither a create nor an assignment has said
	// which.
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

// assigned is the workspace that the stored assignments give a name, "" for none, and its
// role there.
func (t *Tx) assigned(name string) (id, role string, err error) {
	_, err = t.row(`SELECT workspace_id, role FROM assignments WHERE workspace = ?`, []any{name}, &id, &role)
	return id, role, err
}

// Take has the folder that is there be the workspace with this ID, which an assignment or a
// command names, unless that one has ended. One that it was before ends: the controller
// that says so knows it no more.
//
// A workspace that is being created is no folder's yet. Its create makes the folder, and
// that alone says which one it is; see Place.Make. A folder of the name that is there without
// it is someone else's.
func (t *Tx) Take(name, id, role string) (taken bool, err error) {
	f, err := t.Folder(name)
	if err != nil || !f.There || f.ID == id || id == "" || role == agentprotocol.RoleCreating {
		return false, err
	}
	if ended, err := t.Ended(id); err != nil || ended {
		return false, err
	}
	return true, t.is(name, id, f.ID)
}

// is records which workspace a folder is, and that the one that it was has ended, "" for none.
func (t *Tx) is(name, id, was string) error {
	if err := t.end(name, was); err != nil {
		return err
	}
	_, err := t.exec(`UPDATE folders SET workspace_id = ? WHERE name = ?`, id, name)
	return err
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

// HasFolders records which workspaces the host has, as the start that took them over knows, or
// the first assignments, and the workspace root in which that start found them, "" when it
// looked at none. Without it a later look has to know the root by them.
func (t *Tx) HasFolders(names []string, root string) error {
	for _, name := range names {
		if err := t.HasFolder(name); err != nil {
			return err
		}
	}
	if _, err := t.exec(`UPDATE host SET told = 1`); err != nil {
		return err
	}
	if root == "" {
		return nil
	}
	_, err := t.exec(`UPDATE host SET root_identity = ?`, root)
	return err
}

// Told says that this database has heard which workspaces the host has. Until then, that a
// folder is not there says nothing: nobody knows whether it should be.
func (s *Store) Told(ctx context.Context) (told bool, err error) {
	err = s.Update(ctx, func(t *Tx) error { told, err = t.told(); return err })
	return told, err
}

func (t *Tx) told() (told bool, err error) {
	_, err = t.row(`SELECT told FROM host`, nil, &told)
	return told, err
}

// tell has the first assignments say which workspaces the host has, unless that is known. The
// root that was taken until now was taken for want of any workspace. When there are some, it
// has to have the repository of one of them, or an operator has to accept it, as any root that
// is another folder than before. What else is in it proves nothing, and is found again then.
// Nobody has made the folder of one that is being created.
//
// A file with which an operator accepts a root, and which is being taken now, was made before
// anybody named these workspaces, so it gives none of them up. When the root was last seen
// stays, so that no file from before that counts.
func (t *Tx) tell(assignments []agentprotocol.Assignment) error {
	if told, err := t.told(); err != nil || told {
		return err
	}
	var names []string
	for _, a := range assignments {
		if a.Role != agentprotocol.RoleCreating {
			names = append(names, a.Workspace)
		}
	}
	if len(names) > 0 {
		if _, err := t.exec(`DELETE FROM folders`); err != nil {
			return err
		}
		if _, err := t.exec(`UPDATE host SET root_identity = NULL, accepting_root = NULL`); err != nil {
			return err
		}
	}
	return t.HasFolders(names, "")
}

// hosts says that a folder is the workspace root of this host, which it is while Open has
// taken no other one since. What was found or made in another one says nothing.
func (t *Tx) hosts(root string) (bool, error) {
	known, err := t.Known()
	return err == nil && root != "" && known.Identity == root, err
}

// Found records that a workspace's folder is there, in the root with the identity in, and
// that it is the workspace that the stored assignments give the name, unless that one has
// ended or is still being created. It is false, and records nothing, when that is not the host's root.
func (s *Store) Found(ctx context.Context, name, in string) (recorded bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		if recorded, err = t.hosts(in); err != nil || !recorded {
			return err
		}
		if err := t.HasFolder(name); err != nil {
			return err
		}
		id, role, err := t.assigned(name)
		if err != nil {
			return err
		}
		_, err = t.Take(name, id, role)
		return err
	})
	return recorded && err == nil, err
}

// Gone records that a workspace's folder is not in the root with the identity in, where it
// was looked for after the data said was of it. The workspace that it was ends, and so does
// the one that the stored assignments give the name, but for one that is still being created:
// a folder that comes there later is of another one. What only a workspace has goes with it. The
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
	assigned, role, err := t.assigned(name)
	if err != nil {
		return err
	}
	if role == agentprotocol.RoleCreating {
		assigned = ""
	}
	for _, id := range []string{folder.ID, assigned} {
		if err := t.end(name, id); err != nil {
			return err
		}
	}
	if _, err := t.exec(`DELETE FROM folders WHERE name = ?`, name); err != nil {
		return err
	}
	if _, err := t.exec(`DELETE FROM copies WHERE workspace = ?`, name); err != nil {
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
// identity in, and is false when that is not the host's. The host can still have the folder
// of that name that was there before, which is gone.
func (s *Store) made(ctx context.Context, name, id, in string) (recorded bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		if recorded, err = t.hosts(in); err != nil || !recorded {
			return err
		}
		before, err := t.Folder(name)
		if err != nil {
			return err
		}
		if before.There {
			if err := t.gone(name, before); err != nil {
				return err
			}
		}
		// Who made the folder knows better than any look or document before.
		if _, err := t.exec(`DELETE FROM ended_workspaces WHERE id = ?`, id); err != nil {
			return err
		}
		if err := t.HasFolder(name); err != nil {
			return err
		}
		return t.is(name, id, "")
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
	var seen sql.NullInt64
	if _, err := t.row(`SELECT coalesce(root_identity, ''), root_seen_at FROM host`, nil, &known.Identity, &seen); err != nil {
		return known, err
	}
	if seen.Valid {
		known.Seen = time.UnixMilli(seen.Int64)
	}
	err = t.rows(`SELECT name FROM folders ORDER BY name`, nil, func(r *sql.Rows) error {
		var name string
		err := r.Scan(&name)
		known.Folders = append(known.Folders, name)
		return err
	})
	return known, err
}

// SeenEvery is how old the time of the last good look at the workspace root may be in the data.
const SeenEvery = time.Minute

// Open opens the workspace root, and refuses, with a *workspace.Unusable, one that cannot be
// read or that is not this host's. It remembers another folder that is, and when it was last
// there.
//
// An operator can say that another folder is the root from now on, with a file in it. That
// file is taken in three steps: the data say of which folder it is being taken, it is
// removed, and the data have that folder as the root. A stop after any of them loses
// nothing, because the next look goes on from what the data say, and the file counts for no
// other folder and not twice. One caller at a time does this. In the root that is the host's
// already, the file is removed and says nothing.
//
// A file that is older than the last look at the host's root is refused; see
// workspace.Known.Accepts. Once this process has refused one, another in its place counts,
// whatever the clocks say, until the host's root is there again. That one cannot be read is not
// that none is there: the root is refused then, and what was refused before stays so.
func (s *Store) Open(ctx context.Context, root *workspace.Root) (*workspace.Opened, error) {
	opened, err := root.Open()
	if err != nil {
		s.good.Store(false)
		return nil, &workspace.Unusable{Message: err.Error()}
	}
	if err := s.decide(ctx, opened); err != nil {
		return nil, errors.Join(err, opened.Close())
	}
	return opened, nil
}

// lastRoot is the workspace root as the data have it, and the folder that is being accepted as
// the next, "" for none.
func (s *Store) lastRoot(ctx context.Context) (known workspace.Known, accepting string, err error) {
	err = s.Update(ctx, func(t *Tx) error { known, accepting, err = t.lastRoot(); return err })
	return known, accepting, err
}

func (t *Tx) lastRoot() (known workspace.Known, accepting string, err error) {
	if known, err = t.Known(); err != nil {
		return known, "", err
	}
	_, err = t.row(`SELECT coalesce(accepting_root, '') FROM host`, nil, &accepting)
	return known, accepting, err
}

// errDecidedAnew means that the data have something else of the root by now than what a
// decision was made from, so that nothing of it was stored.
var errDecidedAnew = errors.New("the data have another root by now")

// decide says whether an opened root is this host's, and stores it. It is nil for one that is.
func (s *Store) decide(ctx context.Context, opened *workspace.Opened) (err error) {
	defer func() {
		if err != nil {
			// The next good look is stored at once, so that no file from until then counts.
			s.good.Store(false)
		}
	}()
	is := opened.Identity()
	// A root that does not answer holds up nobody but who asks it.
	marked := opened.Marked()
	known, accepting, err := s.lastRoot(ctx)
	if err != nil {
		return err
	}
	if s.good.Load() && known.Is(opened) && known.Identity == is && accepting == "" && !marked && time.Since(known.Seen).Abs() < SeenEvery/2 {
		return nil
	}
	select {
	case s.deciding <- struct{}{}:
		defer func() { <-s.deciding }()
	case <-ctx.Done():
		return ctx.Err()
	}
	for {
		if err := s.decideFrom(ctx, opened); !errors.Is(err, errDecidedAnew) {
			return err
		}
	}
}

// decideFrom decides from what the data say now, and is errDecidedAnew when they say something
// else as it stores what it decided: the first assignments have come, or a workspace was found.
// The root is looked at between two transactions, because it can take long to answer.
func (s *Store) decideFrom(ctx context.Context, opened *workspace.Opened) error {
	is := opened.Identity()
	known, accepting, err := s.lastRoot(ctx)
	if err != nil {
		return err
	}
	s.reach("read")
	stores := func(query string, args ...any) error {
		return s.Update(ctx, func(t *Tx) error {
			if now, taken, err := t.lastRoot(); err != nil {
				return err
			} else if taken != accepting || !reflect.DeepEqual(now, known) {
				return errDecidedAnew
			}
			_, err := t.exec(query, args...)
			return err
		})
	}
	mark, unread := opened.Mark()
	switch {
	case known.Is(opened):
		// What cannot be read says nothing here, and is read again at the next look.
		if mark.File != "" {
			// One that cannot be removed is tried again at the next look, and is too old for
			// another root by then.
			_ = opened.Accept()
		}
	case unread != nil:
		return unread
	case known.Accepts(mark), mark.File != "" && s.refused.root == is && s.refused.file != mark.File:
		if err := stores(`UPDATE host SET accepting_root = ?`, is); err != nil {
			return err
		}
		accepting = is
		s.reach("taken")
		if err := opened.Accept(); err != nil {
			// The file is there still, whatever else has changed.
			return errors.Join(err, s.Update(ctx, func(t *Tx) error {
				_, err := t.exec(`UPDATE host SET accepting_root = NULL`)
				return err
			}))
		}
		s.reach("removed")
	case accepting == is:
		// Its file was removed, and this process stopped before it said what follows.
	default:
		if mark.File != "" {
			s.refused.root, s.refused.file = is, mark.File
		} else if s.refused.root == is && !mark.There {
			// Only once none is there does the next one count that looks the same.
			s.refused.file = ""
		}
		return known.NotTheHosts(opened, mark)
	}
	if err := stores(`UPDATE host SET root_identity = ?, accepting_root = NULL, root_seen_at = ?`, is, time.Now().UnixMilli()); err != nil {
		return err
	}
	s.good.Store(true)
	s.refused.root, s.refused.file = "", ""
	return nil
}

func (s *Store) reach(point string) {
	if s.reached != nil {
		s.reached(point)
	}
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
	return workspace.Sight{Identity: opened.Identity(), Marked: opened.Marked(), Names: names}, nil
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
