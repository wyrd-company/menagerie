// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
// ---

package agentstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// ErrNotAssigned means that the controller has not assigned a workspace to this host:
// its folder is not discovered yet, or another host has its name.
var ErrNotAssigned = errors.New("the controller has not assigned the workspace to this host")

// ErrUndecided means that an earlier process of the agent stopped while it asked the
// controller to record another backup repository for a workspace. Until the next
// assignments nobody here knows which one it has.
var ErrUndecided = errors.New("the agent does not know yet which backup repository the workspace has")

// Revision is that of the assignments the agent has, 0 for none.
func (s *Store) Revision(ctx context.Context) (revision int64, err error) {
	err = s.Update(ctx, func(t *Tx) error { revision, err = t.revision(); return err })
	return revision, err
}

func (t *Tx) revision() (revision int64, err error) {
	_, err = t.row(`SELECT assignment_revision FROM host`, nil, &revision)
	return revision, err
}

// Assign stores a document of the controller in place of the one before, and returns
// the workspaces to look at again: those that it assigns for the first time, and those
// whose folder is another workspace now, or not the one it says. A revision that is not
// above the stored one changes nothing. The first document of a database that is made anew also
// says which folders have to be there. process is this process of the agent: what an
// earlier one asked the controller to record is decided by a document that comes after
// it, and what this one asks is decided by the answer.
func (s *Store) Assign(ctx context.Context, revision int64, assignments []agentprotocol.Assignment, process string) (stored int64, added []string, err error) {
	err = s.Update(ctx, func(t *Tx) error { stored, added, err = t.assign(revision, assignments, process); return err })
	return stored, added, err
}

func (t *Tx) assign(revision int64, assignments []agentprotocol.Assignment, process string) (stored int64, added []string, err error) {
	if stored, err = t.revision(); err != nil || revision <= stored {
		return stored, nil, err
	}
	if err := t.tell(assignments); err != nil {
		return stored, nil, err
	}
	before := map[string]string{}
	if err := t.rows(`SELECT workspace, workspace_id FROM assignments`, nil, func(r *sql.Rows) error {
		var name, id string
		err := r.Scan(&name, &id)
		before[name] = id
		return err
	}); err != nil {
		return stored, nil, err
	}
	if _, err := t.exec(`DELETE FROM assignments`); err != nil {
		return stored, nil, err
	}
	for _, a := range assignments {
		raw, err := encode(a)
		if err != nil {
			return stored, nil, err
		}
		if _, err := t.exec(`INSERT INTO assignments (workspace, workspace_id, role, document) VALUES (?, ?, ?, ?)`, a.Workspace, a.WorkspaceID, a.Role, raw); err != nil {
			return stored, nil, err
		}
		copied := false
		if a.Role != agentprotocol.RoleCreating {
			// No folder that is there is one that is being created.
			if copied, err = t.become(a.Workspace); err != nil {
				return stored, nil, err
			}
		}
		taken, err := t.Take(a.Workspace, a.WorkspaceID, a.Role)
		if err != nil {
			return stored, nil, err
		}
		if copied || taken || before[a.Workspace] != a.WorkspaceID {
			added = append(added, a.Workspace)
		}
	}
	if _, err := t.exec(`UPDATE workspaces SET recording_job = NULL, recording_process = NULL WHERE recording_process IS NOT ?`, process); err != nil {
		return stored, nil, err
	}
	_, err = t.exec(`UPDATE host SET assignment_revision = ?`, revision)
	return revision, added, err
}

// Assignment is what this host knows of a workspace that the controller assigned to
// it: the stored assignment, with the key and the values that a job here has named
// since. It is ErrNotAssigned for another one, and for a folder that is not the workspace
// that the assignment is of.
func (s *Store) Assignment(ctx context.Context, workspace string) (out agentprotocol.Assignment, err error) {
	err = s.Update(ctx, func(t *Tx) error { out, err = t.Assignment(workspace); return err })
	return out, err
}

// Assignment is what this host knows of a workspace; see Store.Assignment.
func (t *Tx) Assignment(workspace string) (out agentprotocol.Assignment, err error) {
	var id, raw string
	found, err := t.row(`SELECT workspace_id, document FROM assignments WHERE workspace = ?`, []any{workspace}, &id, &raw)
	if err != nil {
		return out, err
	}
	folder, err := t.Folder(workspace)
	if err != nil {
		return out, err
	}
	if !found || folder.ID == "" || folder.ID != id {
		return out, ErrNotAssigned
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return out, failed(err)
	}
	named, err := t.Named(workspace)
	if err != nil {
		return out, err
	}
	return named.With(out), nil
}

// BackedUp is the assignment by which the agent backs a workspace up in a commit that it
// starts itself. It is ErrUndecided while nobody here knows the repository.
func (s *Store) BackedUp(ctx context.Context, workspace string) (out agentprotocol.Assignment, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		if undecided, err := t.Undecided(workspace); err != nil {
			return err
		} else if undecided {
			return ErrUndecided
		}
		out, err = t.Assignment(workspace)
		return err
	})
	return out, err
}

// Undecided says that the controller was asked to record a repository for the workspace
// and that its answer is not known.
func (t *Tx) Undecided(workspace string) (bool, error) {
	job, err := t.RecordingJob(workspace)
	return job != "", err
}

// RecordingJob names the job whose repository decision is still to be recorded here.
func (t *Tx) RecordingJob(workspace string) (job string, err error) {
	_, err = t.row(`SELECT coalesce(recording_job, '') FROM workspaces WHERE name = ?`, []any{workspace}, &job)
	return job, err
}

// Recording stores that a job of this process asks the controller to record another
// backup repository for a workspace. It is stored before the first request.
func (s *Store) Recording(ctx context.Context, workspace, job, process string) error {
	return s.Update(ctx, func(t *Tx) error {
		if err := t.AddWorkspace(workspace); err != nil {
			return err
		}
		_, err := t.exec(`UPDATE workspaces SET recording_job = ?, recording_process = ? WHERE name = ?`, job, process, workspace)
		return err
	})
}

// Recorded stores that the controller answered the job's request. The assignments that
// it sent before have the repository.
func (s *Store) Recorded(ctx context.Context, workspace, job string) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`UPDATE workspaces SET recording_job = NULL, recording_process = NULL WHERE name = ? AND recording_job = ?`, workspace, job)
		return err
	})
}

// Named are the parts of an assignment that the jobs of this host name: once given,
// neither changes.
type Named struct {
	// Key is the name of the workspace's Xolotl key as policy/name, "" for none.
	Key    string
	Values map[string]string
}

// Named reads what the jobs of this host named for a workspace.
func (t *Tx) Named(workspace string) (out Named, err error) {
	raw := "{}"
	if _, err = t.row(`SELECT coalesce(xolotl_key, ''), policy_values FROM workspaces WHERE name = ?`, []any{workspace}, &out.Key, &raw); err != nil {
		return out, err
	}
	return out, failed(json.Unmarshal([]byte(raw), &out.Values))
}

// Named reads what the jobs of this host named for a workspace.
func (s *Store) Named(ctx context.Context, workspace string) (out Named, err error) {
	err = s.Update(ctx, func(t *Tx) error { out, err = t.Named(workspace); return err })
	return out, err
}

// With is an assignment with what is named here added. The controller owns these parts,
// so what it has stays.
func (n Named) With(a agentprotocol.Assignment) agentprotocol.Assignment {
	if a.XolotlKey == nil && n.Key != "" {
		a.XolotlKey = &n.Key
	}
	values := maps.Clone(n.Values)
	if values == nil {
		values = map[string]string{}
	}
	maps.Copy(values, a.Values)
	a.Values = values
	return a
}

// Lacks says that an assignment does not have what a job of this host named.
func (n Named) Lacks(a agentprotocol.Assignment) (key, value bool) {
	for name := range n.Values {
		if _, ok := a.Values[name]; !ok {
			value = true
		}
	}
	return n.Key != "" && a.XolotlKey == nil, value
}

// NameFor gives a workspace a key and each of the values that names lists, unless it has
// them in the command's assignment or here, and returns the assignment with them. A
// new value is the workspace's name.
func (s *Store) NameFor(ctx context.Context, a agentprotocol.Assignment, names []string, key string) (out agentprotocol.Assignment, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		if err := t.AddWorkspace(a.Workspace); err != nil {
			return err
		}
		named, err := t.Named(a.Workspace)
		if err != nil {
			return err
		}
		out = named.With(a)
		for _, name := range names {
			if _, ok := out.Values[name]; !ok {
				out.Values[name] = a.Workspace
			}
		}
		if out.XolotlKey == nil && key != "" {
			out.XolotlKey = &key
		}
		return t.SetNamed(a.Workspace, Named{Key: value(out.XolotlKey), Values: out.Values})
	})
	return out, err
}

// SetNamed stores what is named for a workspace that has its data.
func (t *Tx) SetNamed(workspace string, n Named) error {
	if n.Values == nil {
		n.Values = map[string]string{}
	}
	raw, err := encode(n.Values)
	if err != nil {
		return err
	}
	_, err = t.exec(`UPDATE workspaces SET xolotl_key = ?, policy_values = ? WHERE name = ?`, nullable(n.Key), raw, workspace)
	return err
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
