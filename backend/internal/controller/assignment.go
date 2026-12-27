// ---
// relationships:
//   implements: controller-and-agents
//   references: agent-protocol
// ---

package controller

import (
	"context"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// Assignment is what the agent of a workspace's host needs to know about it, as it
// is in the data now.
func Assignment(ctx context.Context, data *store.Store, workspace string) (out agentprotocol.Assignment, err error) {
	err = data.Update(ctx, func(tx *store.Tx) error {
		out, err = assignment(tx, workspace)
		return err
	})
	return out, err
}

// assignment is what the agent of a workspace's host needs to know about it. A
// workspace with no data has a name alone.
func assignment(tx *store.Tx, workspace string) (agentprotocol.Assignment, error) {
	out := agentprotocol.Assignment{Workspace: workspace, Role: agentprotocol.RoleActive}
	exists, err := tx.Exists(workspace)
	if err != nil || !exists {
		return out, err
	}
	id, err := tx.WorkspaceTemplate(workspace)
	if err != nil {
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
	repository, ok, err := tx.WorkspaceBackupRepository(workspace)
	if err != nil {
		return out, err
	}
	if ok {
		backups := BackupRepository(repository)
		out.BackupRepository = &backups
	}
	selection, err := tx.Selection(workspace)
	if err != nil {
		return out, err
	}
	out.SelectionImported, out.SelectionRevision, out.Values = selection.Imported, selection.Revision, selection.Values
	if selection.Imported {
		out.Policies = selection.Policies
	}
	if selection.Key != nil {
		out.XolotlKey = optional(selection.Key.String())
	}
	applied, err := tx.AppliedVersion(workspace)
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
