// ---
// relationships:
//   implements: [controller-and-agents, menagerie]
//   references: workspace
// ---

package agentstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// Name is a container name Menagerie bound for a workspace.
type Name struct {
	Name string
	// Agent is the Wyrwood agent it was bound on, or "" for a name imported
	// with no provisioning.wyrwood, which no job binds or unbinds until a start
	// with that section records the agent.
	Agent string
	// Current says that it is the workspace's current container name.
	Current bool
	// BindingID is the last resolved Wyrwood ID; a missing ID is resolved by name.
	BindingID string
}

// Key is a Xolotl client key Menagerie issued for a workspace.
type Key struct {
	Policy string
	Name   string
}

func (k Key) String() string { return k.Policy + "/" + k.Name }

// Held is what a workspace holds: the container names bound and the keys
// issued for it, each in name order.
type Held struct {
	Names []Name
	Keys  []Key
}

// Empty says that the workspace holds no name and no key.
func (h Held) Empty() bool { return len(h.Names) == 0 && len(h.Keys) == 0 }

// Current is the workspace's current container name, or "".
func (h Held) Current() string {
	for _, n := range h.Names {
		if n.Current {
			return n.Name
		}
	}
	return ""
}

// ErrTaken means a container name or a Xolotl key belongs to another
// workspace. A *TakenError carries it.
var ErrTaken = errors.New("taken by another workspace")

// TakenError says which workspace holds a container name or a key.
type TakenError struct {
	// What is "container name <name>" or "Xolotl key <policy>/<name>".
	What string
	// Holder is the workspace that holds it.
	Holder string
}

func (e *TakenError) Error() string {
	return fmt.Sprintf("%s belongs to workspace %s in Menagerie's data", e.What, e.Holder)
}

// Is makes errors.Is match ErrTaken.
func (e *TakenError) Is(target error) bool { return target == ErrTaken }

// ErrAgentDiffers means a container name is recorded on another Wyrwood agent.
// An *AgentError carries it.
var ErrAgentDiffers = errors.New("recorded on another Wyrwood agent")

// AgentError says that a container name's binding is recorded on another
// agent than the one a change names. The recorded binding has to be confirmed
// gone, and the name forgotten, before the name can be recorded on another
// agent.
type AgentError struct {
	Name string
	// Recorded is the agent the name's binding is recorded on.
	Recorded string
	// Agent is the agent the change named, "" for none.
	Agent string
}

func (e *AgentError) Error() string {
	return fmt.Sprintf("the binding of container name %s is recorded on Wyrwood agent %s, not %q", e.Name, e.Recorded, e.Agent)
}

// Is makes errors.Is match ErrAgentDiffers.
func (e *AgentError) Is(target error) bool { return target == ErrAgentDiffers }

// AddWorkspace gives a workspace its data on this host, unless it has some.
func (t *Tx) AddWorkspace(name string) error {
	_, err := t.exec(`INSERT INTO workspaces (name) VALUES (?) ON CONFLICT (name) DO NOTHING`, name)
	return err
}

// Held reads what a workspace holds.
func (t *Tx) Held(workspace string) (out Held, err error) {
	if err := t.rows(`SELECT name, coalesce(agent, ''), current, coalesce(binding_id, '') FROM container_names WHERE workspace = ? ORDER BY name`, []any{workspace}, func(r *sql.Rows) error {
		var n Name
		err := r.Scan(&n.Name, &n.Agent, &n.Current, &n.BindingID)
		out.Names = append(out.Names, n)
		return err
	}); err != nil {
		return Held{}, err
	}
	err = t.rows(`SELECT policy, name FROM xolotl_keys WHERE workspace = ? ORDER BY policy, name`, []any{workspace}, func(r *sql.Rows) error {
		var k Key
		err := r.Scan(&k.Policy, &k.Name)
		out.Keys = append(out.Keys, k)
		return err
	})
	return out, err
}

// NameHolder is the workspace that holds a container name, or "".
func (t *Tx) NameHolder(name string) (holder string, err error) {
	_, err = t.row(`SELECT workspace FROM container_names WHERE name = ?`, []any{name}, &holder)
	return holder, err
}

// KeyHolder is the workspace that holds a Xolotl key, or "".
func (t *Tx) KeyHolder(key Key) (holder string, err error) {
	_, err = t.row(`SELECT workspace FROM xolotl_keys WHERE policy = ? AND name = ?`, []any{key.Policy, key.Name}, &holder)
	return holder, err
}

// HoldName records a container name as the workspace's, on agent ("" for
// none), and as its current one when current is true, which ends any other
// name's being current. A name another workspace holds is a *TakenError. A name
// already recorded on another agent is an *AgentError: the binding on that
// agent stays recorded until Wyrwood confirms it gone, so only a name with no
// agent, imported without provisioning.wyrwood, takes one here. The workspace
// gets its data when it has none.
func (t *Tx) HoldName(workspace, name, agent string, current bool) error {
	holder, err := t.NameHolder(name)
	if err != nil {
		return err
	}
	if holder != "" && holder != workspace {
		return &TakenError{What: "container name " + name, Holder: holder}
	}
	var recorded string
	if _, err := t.row(`SELECT coalesce(agent, '') FROM container_names WHERE name = ?`, []any{name}, &recorded); err != nil {
		return err
	}
	if recorded != "" && recorded != agent {
		return &AgentError{Name: name, Recorded: recorded, Agent: agent}
	}
	if err := t.AddWorkspace(workspace); err != nil {
		return err
	}
	if current {
		// An applied observation belongs to the old current name and agent.
		// Invalidate atomically before publishing a different binding identity.
		if _, err := t.exec(`UPDATE workspaces SET applied_revision = NULL WHERE name = ?
			AND NOT EXISTS (SELECT 1 FROM container_names WHERE workspace = ? AND name = ? AND coalesce(agent, '') = ? AND current = 1)`, workspace, workspace, name, agent); err != nil {
			return err
		}
		if _, err := t.exec(`UPDATE container_names SET current = 0 WHERE workspace = ? AND name != ?`, workspace, name); err != nil {
			return err
		}
	}
	_, err = t.exec(`INSERT INTO container_names (name, workspace, agent, current) VALUES (?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET agent = excluded.agent, current = excluded.current`,
		name, workspace, nullable(agent), current)
	return err
}

// HoldKey records a Xolotl key as the workspace's. A key another workspace
// holds is a *TakenError. The workspace gets its data when it has none.
func (t *Tx) HoldKey(workspace string, key Key) error {
	holder, err := t.KeyHolder(key)
	if err != nil {
		return err
	}
	if holder != "" && holder != workspace {
		return &TakenError{What: "Xolotl key " + key.String(), Holder: holder}
	}
	if err := t.AddWorkspace(workspace); err != nil {
		return err
	}
	_, err = t.exec(`INSERT INTO xolotl_keys (policy, name, workspace) VALUES (?, ?, ?) ON CONFLICT (policy, name) DO NOTHING`,
		key.Policy, key.Name, workspace)
	return err
}

// SetRemoving records the folder, by its device and inode, that a delete of
// the workspace began to remove; "" ends the state.
func (t *Tx) SetRemoving(workspace, folder string) error {
	if folder != "" {
		if err := t.AddWorkspace(workspace); err != nil {
			return err
		}
	}
	_, err := t.exec(`UPDATE workspaces SET removing = ? WHERE name = ?`, nullable(folder), workspace)
	return err
}

// The Store's methods below are each one transaction.

// Held reads what a workspace holds.
func (s *Store) Held(ctx context.Context, workspace string) (held Held, err error) {
	err = s.Update(ctx, func(t *Tx) error { held, err = t.Held(workspace); return err })
	return held, err
}

// HoldName records a container name as the workspace's; see Tx.HoldName.
func (s *Store) HoldName(ctx context.Context, workspace, name, agent string, current bool) error {
	return s.Update(ctx, func(t *Tx) error { return t.HoldName(workspace, name, agent, current) })
}

// ForgetName removes a container name of the workspace, once Wyrwood confirmed
// its binding gone.
func (s *Store) ForgetName(ctx context.Context, workspace, name string) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`DELETE FROM container_names WHERE workspace = ? AND name = ?`, workspace, name)
		return err
	})
}

// HoldKey records a Xolotl key as the workspace's; see Tx.HoldKey.
func (s *Store) HoldKey(ctx context.Context, workspace string, key Key) error {
	return s.Update(ctx, func(t *Tx) error { return t.HoldKey(workspace, key) })
}

// ForgetKey removes a Xolotl key of the workspace, once Xolotl confirmed it
// gone.
func (s *Store) ForgetKey(ctx context.Context, workspace string, key Key) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`DELETE FROM xolotl_keys WHERE workspace = ? AND policy = ? AND name = ?`, workspace, key.Policy, key.Name)
		return err
	})
}

// NameHolder is the workspace that holds a container name, or "".
func (s *Store) NameHolder(ctx context.Context, name string) (holder string, err error) {
	err = s.Update(ctx, func(t *Tx) error { holder, err = t.NameHolder(name); return err })
	return holder, err
}

// KeyHolder is the workspace that holds a Xolotl key, or "".
func (s *Store) KeyHolder(ctx context.Context, key Key) (holder string, err error) {
	err = s.Update(ctx, func(t *Tx) error { holder, err = t.KeyHolder(key); return err })
	return holder, err
}

// BindingID records the ID resolved for this workspace's container name, "" for none.
func (s *Store) BindingID(ctx context.Context, workspace, name, id string) error {
	return s.Update(ctx, func(t *Tx) error { return t.BindingID(workspace, name, id) })
}

// BindingID records the ID resolved for a container name; see Store.BindingID.
func (t *Tx) BindingID(workspace, name, id string) error {
	_, err := t.exec(`UPDATE container_names SET binding_id = ? WHERE workspace = ? AND name = ?`, nullable(id), workspace, name)
	return err
}

// SetRemoving records the folder a delete began to remove; see Tx.SetRemoving.
func (s *Store) SetRemoving(ctx context.Context, workspace, folder string) error {
	return s.Update(ctx, func(t *Tx) error { return t.SetRemoving(workspace, folder) })
}

// Removing is the folder a delete of the workspace began to remove, or "".
func (s *Store) Removing(ctx context.Context, workspace string) (folder string, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		_, err := t.row(`SELECT coalesce(removing, '') FROM workspaces WHERE name = ?`, []any{workspace}, &folder)
		return err
	})
	return folder, err
}

// RemoveWorkspace removes all this host has for a workspace whose folder a delete has
// removed, so that a later one of its name takes nothing over. It refuses while the
// workspace holds a container name or a key, because the foreign keys do.
func (s *Store) RemoveWorkspace(ctx context.Context, name string) error {
	return s.Update(ctx, func(t *Tx) error {
		folder, err := t.Folder(name)
		if err != nil {
			return err
		}
		if err := t.gone(name, folder); err != nil {
			return err
		}
		_, err = t.exec(`DELETE FROM workspaces WHERE name = ?`, name)
		return err
	})
}

// RecordAgent records agent on each container name that has none, as the
// first start with provisioning.wyrwood does for names imported without it.
// It returns how many it recorded.
func (s *Store) RecordAgent(ctx context.Context, agent string) (recorded int64, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		result, err := t.exec(`UPDATE container_names SET agent = ? WHERE agent IS NULL`, agent)
		if err != nil {
			return err
		}
		recorded, err = result.RowsAffected()
		return failed(err)
	})
	return recorded, err
}

// ApplyFailure is why a selection could not be applied to a binding.
type ApplyFailure struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// Applied records the selection revision that the workspace's binding was seen to
// hold. It ends the failure of the attempt before: a workspace has one job at a time.
func (s *Store) Applied(ctx context.Context, workspace string, revision int64) error {
	return s.Update(ctx, func(t *Tx) error { return t.applied(workspace, revision) })
}

func (t *Tx) applied(workspace string, revision int64) error {
	if err := t.AddWorkspace(workspace); err != nil {
		return err
	}
	_, err := t.exec(`UPDATE workspaces SET applied_revision = ?, apply_failure = NULL, failed_revision = NULL WHERE name = ?`, revision, workspace)
	return err
}

// AppliedWithoutName records a selection revision as applied while the workspace has no
// current container name: its next provisioning job binds the selection. The look at
// the name and the record are one transaction, so a binding that still needs applying
// is not covered.
func (s *Store) AppliedWithoutName(ctx context.Context, workspace string, revision int64) error {
	return s.Update(ctx, func(t *Tx) error {
		held, err := t.Held(workspace)
		if err != nil || held.Current() != "" {
			return err
		}
		return t.applied(workspace, revision)
	})
}

// Applying clears an observation at this revision before a binding mutation.
// A crash before the confirming read must leave the selection retryable.
func (s *Store) Applying(ctx context.Context, workspace string, revision int64) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`UPDATE workspaces SET applied_revision = NULL WHERE name = ? AND applied_revision = ?`, workspace, revision)
		return err
	})
}

// ApplyFailed records why the last attempt could not apply a selection revision, which
// the binding then does not have.
func (s *Store) ApplyFailed(ctx context.Context, workspace string, revision int64, failure ApplyFailure) error {
	raw, err := encode(failure)
	if err != nil {
		return err
	}
	return s.Update(ctx, func(t *Tx) error {
		if err := t.AddWorkspace(workspace); err != nil {
			return err
		}
		_, err := t.exec(`UPDATE workspaces SET apply_failure = ?, failed_revision = ?,
			applied_revision = CASE WHEN applied_revision = ? THEN NULL ELSE applied_revision END WHERE name = ?`, raw, revision, revision, workspace)
		return err
	})
}

// Declared are the policies and values that a workspace's definition declared to an
// earlier release, which its selection is taken from when Wyrwood shows no binding.
type Declared struct {
	Policies []string          `json:"policies"`
	Values   map[string]string `json:"values"`
}

// Holding is what this host has of its own for a workspace, as a report has it.
type Holding struct {
	// Folder is the folder as this host last found it, and Ended the workspace that the
	// assignments give the name when that one has ended here, "" otherwise.
	Folder Folder
	Ended  string
	Held   Held
	Named  Named
	// Removing says that a delete began to remove the folder.
	Removing bool
	// HeldFor is the move for which this host, its source, holds the workspace, "" for none, and
	// Copy the copy that the folder is, nil for none.
	HeldFor string
	Copy    *Copy
	// AppliedRevision is the selection revision the binding has, nil for none known,
	// and Failure is why FailedRevision could not be applied.
	AppliedRevision *int64
	Failure         *ApplyFailure
	FailedRevision  *int64
	Declared        Declared
	// Assigned says that the controller assigned the workspace to this host, Imported
	// that it has the workspace's selection, and SelectionRevision which.
	Assigned, Imported bool
	SelectionRevision  int64
}

// Holding reads what this host has for a workspace, all of one moment.
func (s *Store) Holding(ctx context.Context, workspace string) (out Holding, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		out = Holding{}
		if out.Folder, err = t.Folder(workspace); err != nil {
			return err
		}
		if out.Ended, _, err = t.assigned(workspace); err != nil {
			return err
		}
		if ended, err := t.Ended(out.Ended); err != nil {
			return err
		} else if !ended {
			out.Ended = ""
		}
		if out.Held, err = t.Held(workspace); err != nil {
			return err
		}
		if out.Named, err = t.Named(workspace); err != nil {
			return err
		}
		if out.Copy, err = t.Copy(workspace); err != nil {
			return err
		}
		if move, err := t.Move(workspace); err != nil {
			return err
		} else if move != nil && move.Side == agentprotocol.SideSource {
			out.HeldFor = move.ID
		}
		var applied, failedAt sql.NullInt64
		var failure, declared sql.NullString
		if _, err := t.row(`SELECT removing IS NOT NULL, applied_revision, apply_failure, failed_revision, declared FROM workspaces WHERE name = ?`,
			[]any{workspace}, &out.Removing, &applied, &failure, &failedAt, &declared); err != nil {
			return err
		}
		if applied.Valid {
			out.AppliedRevision = &applied.Int64
		}
		if failure.Valid {
			out.FailedRevision = &failedAt.Int64
			if err := json.Unmarshal([]byte(failure.String), &out.Failure); err != nil {
				return failed(err)
			}
		}
		if declared.Valid {
			if err := json.Unmarshal([]byte(declared.String), &out.Declared); err != nil {
				return failed(err)
			}
		}
		assignment, err := t.Assignment(workspace)
		switch {
		case err == nil:
			out.Assigned, out.Imported, out.SelectionRevision = true, assignment.SelectionImported, assignment.SelectionRevision
			out.Named = Named{Key: value(assignment.XolotlKey), Values: assignment.Values}
		case !errors.Is(err, ErrNotAssigned):
			return err
		}
		return nil
	})
	return out, err
}

// Holders lists the workspaces whose folder was there when it was last looked for, and those
// that hold a container name or a key, in name order.
func (s *Store) Holders(ctx context.Context) (names []string, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		names = nil
		return t.rows(`SELECT name FROM folders UNION SELECT workspace FROM container_names UNION SELECT workspace FROM xolotl_keys ORDER BY 1`, nil, func(r *sql.Rows) error {
			var name string
			err := r.Scan(&name)
			names = append(names, name)
			return err
		})
	})
	return names, err
}

// Workspace is what an undivided database of an earlier release has for a workspace
// and an agent keeps.
type Workspace struct {
	Name     string
	Held     Held
	Named    Named
	Removing string
	// AppliedRevision and Failure are as a Holding's, and SelectionRevision is the
	// revision that Failure is of.
	AppliedRevision   *int64
	Failure           *ApplyFailure
	SelectionRevision int64
	Declared          *Declared
}

// Add stores a workspace of an undivided database.
func (t *Tx) Add(w Workspace) error {
	if err := t.AddWorkspace(w.Name); err != nil {
		return err
	}
	for _, n := range w.Held.Names {
		if err := t.HoldName(w.Name, n.Name, n.Agent, n.Current); err != nil {
			return err
		}
		if err := t.BindingID(w.Name, n.Name, n.BindingID); err != nil {
			return err
		}
	}
	for _, k := range w.Held.Keys {
		if err := t.HoldKey(w.Name, k); err != nil {
			return err
		}
	}
	if err := t.SetRemoving(w.Name, w.Removing); err != nil {
		return err
	}
	if err := t.SetNamed(w.Name, w.Named); err != nil {
		return err
	}
	var failure, failedAt, declared any
	if w.Failure != nil {
		raw, err := encode(w.Failure)
		if err != nil {
			return err
		}
		failure, failedAt = raw, w.SelectionRevision
	}
	if w.Declared != nil {
		raw, err := encode(w.Declared)
		if err != nil {
			return err
		}
		declared = raw
	}
	_, err := t.exec(`UPDATE workspaces SET applied_revision = ?, apply_failure = ?, failed_revision = ?, declared = ? WHERE name = ?`,
		w.AppliedRevision, failure, failedAt, declared, w.Name)
	return err
}
