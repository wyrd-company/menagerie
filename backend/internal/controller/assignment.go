// ---
// relationships:
//   implements: controller-and-agents
//   references: agent-protocol
// ---

package controller

import (
	"context"
	"fmt"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Assignment is what the agent of a workspace's host needs to know about it, as it
// is in the data now, or workspace.ErrNotFound for a name that no host has.
func Assignment(ctx context.Context, data *store.Store, workspace string) (out agentprotocol.Assignment, err error) {
	err = data.Update(ctx, func(tx *store.Tx) error {
		out, err = assignment(tx, workspace)
		return err
	})
	return out, err
}

// Assignments are those of all workspaces of a host with their number, which is above
// every one before it and above the one its agent has.
func Assignments(tx *store.Tx, host string, above int64) (revision int64, out []agentprotocol.Assignment, err error) {
	if out, err = assignments(tx, host); err != nil {
		return 0, nil, err
	}
	revision, err = tx.NextRevision(host, above)
	return revision, out, err
}

func assignments(tx *store.Tx, host string) ([]agentprotocol.Assignment, error) {
	names, err := tx.WorkspacesOf(host)
	if err != nil {
		return nil, err
	}
	out := make([]agentprotocol.Assignment, 0, len(names))
	for _, name := range names {
		a, err := assignment(tx, name)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// assignment is what the agent of a workspace's host needs to know about it, or
// workspace.ErrNotFound for a name that no host has.
func assignment(tx *store.Tx, name string) (agentprotocol.Assignment, error) {
	out := agentprotocol.Assignment{Workspace: name, Role: agentprotocol.RoleActive}
	id, err := tx.WorkspaceID(name)
	if err != nil {
		return out, err
	}
	if id == "" {
		return out, fmt.Errorf("%w: %s", workspace.ErrNotFound, name)
	}
	out.WorkspaceID = id
	// A create of an earlier release has no job here. Its process is gone, and nothing says
	// which folder it made, so the one of its name counts for it.
	if create, creating, err := tx.Creating(name); err != nil {
		return out, err
	} else if creating && create.Job != "" {
		out.Role = agentprotocol.RoleCreating
	}
	if id, err = tx.WorkspaceTemplate(name); err != nil {
		return out, err
	}
	if id != "" {
		template, err := tx.Template(id)
		if err != nil {
			return out, err
		}
		out.Template = &agentprotocol.Template{ID: template.ID, Source: template.Source, Address: template.Address,
			RunnerImage: optional(template.RunnerImage), Credential: credential(template.Credential)}
	}
	repository, ok, err := tx.WorkspaceBackupRepository(name)
	if err != nil {
		return out, err
	}
	if ok {
		backups := BackupRepository(repository)
		out.BackupRepository = &backups
	}
	selection, err := tx.Selection(name)
	if err != nil {
		return out, err
	}
	out.SelectionImported, out.SelectionRevision, out.Values = selection.Imported, selection.Revision, selection.Values
	if selection.Imported {
		out.Policies = selection.Policies
	}
	out.XolotlKey = optional(selection.Key)
	applied, err := tx.AppliedVersion(name)
	if err != nil {
		return out, err
	}
	if applied != (store.AppliedVersion{}) {
		out.Applied = &agentprotocol.AppliedVersion{Version: optional(applied.Version), Commit: optional(applied.Commit)}
	}
	return out, nil
}

// BackupRepository is a registered backup repository as an agent is told of it.
func BackupRepository(r store.BackupRepository) agentprotocol.BackupRepository {
	return agentprotocol.BackupRepository{ID: r.ID, Name: r.Name, URL: r.URL, Credential: credential(r.Credential)}
}

func credential(c store.Credential) *agentprotocol.Credential {
	if c.IsZero() {
		return nil
	}
	return &agentprotocol.Credential{GitHubApp: c.App, SSHKey: c.Key}
}

// optional is s, or nil for "".
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
