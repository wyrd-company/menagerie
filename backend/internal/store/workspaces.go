// ---
// relationships:
//   implements: [menagerie, controller-and-agents]
//   references: workspace
// ---

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// AddWorkspace gives a workspace its data on a host, unless a host has the name.
func (t *Tx) AddWorkspace(name, host string) error {
	_, err := t.exec(`INSERT INTO workspaces (name, host) VALUES (?, ?) ON CONFLICT (name) DO NOTHING`, name, host)
	return err
}

// AddFoundWorkspace gives a workspace that its host has already its data, unless a host has the
// name. It keeps the ID by which the host knows it, so that this database and any other that has
// the workspace mean the same one. An ID that a workspace has here is not the host's to give: the
// one that is found gets a new one then, as it does for "", which is that of a folder of which its
// host does not know the workspace.
func (t *Tx) AddFoundWorkspace(name, host, id string) error {
	_, err := t.exec(`INSERT INTO workspaces (name, host, id) SELECT ?1, ?2,
		CASE WHEN ?3 = '' OR EXISTS (SELECT 1 FROM workspaces WHERE id = ?3) THEN lower(hex(randomblob(16))) ELSE ?3 END
		WHERE true ON CONFLICT (name) DO NOTHING`, name, host, id)
	return err
}

// Exists says that a host has a workspace of that name, one being created included.
func (t *Tx) Exists(name string) (bool, error) {
	host, err := t.Host(name)
	return host != "", err
}

// Host is the host of a workspace, "" for a name that none has.
func (t *Tx) Host(name string) (string, error) {
	return t.holder(`SELECT host FROM workspaces WHERE name = ?`, name)
}

// WorkspaceID is what a workspace is known by, also where another gets its name later, ""
// for a name that no host has.
func (t *Tx) WorkspaceID(name string) (string, error) {
	return t.holder(`SELECT id FROM workspaces WHERE name = ?`, name)
}

func (t *Tx) holder(query string, args ...any) (string, error) {
	var holder string
	err := t.tx.QueryRowContext(t.ctx, query, args...).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("Menagerie's data: %w", err)
	}
	return holder, nil
}

// RemoveWorkspace removes a workspace's data, so that its name is free.
func (t *Tx) RemoveWorkspace(name string) error {
	_, err := t.exec(`DELETE FROM workspaces WHERE name = ?`, name)
	return err
}

// Workspaces lists the workspaces Menagerie's data holds, in name order.
func (t *Tx) Workspaces() ([]string, error) {
	return t.names(`SELECT name FROM workspaces ORDER BY name`)
}

// WorkspacesOf lists the workspaces of a host, in name order.
func (t *Tx) WorkspacesOf(host string) ([]string, error) {
	return t.names(`SELECT name FROM workspaces WHERE host = ? ORDER BY name`, host)
}

// Create is what the data of a workspace that is being created says of its create.
type Create struct {
	// Workspace is its name, and Host where it is being made.
	Workspace, Host string
	// Job is the create's job, and Process the agent's process that it was for. Both
	// are "" for a create of an earlier release, whose process is gone.
	Job, Process string
}

// BeginCreate gives a workspace its data on the create's host, marked as being
// created. It is of the registered template and backs up to the registered backup
// repository, so that neither can be removed while the create runs; "" names none. A
// name that any host has is ErrExists, read in the transaction that takes it.
func (t *Tx) BeginCreate(c Create, template, backups string) error {
	exists, err := t.Exists(c.Workspace)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("%w: %s", ErrExists, c.Workspace)
	}
	// A repository removed since the caller read it is refused here, in
	// the transaction that records it: its row stays, so the foreign key
	// alone would take it.
	if backups != "" {
		if _, err := t.BackupRepository(backups); err != nil {
			return err
		}
	}
	_, err = t.exec(`INSERT INTO workspaces (name, host, creating, created_by, created_process, template, backup_repository) VALUES (?, ?, 1, ?, ?, ?, ?)`,
		c.Workspace, c.Host, nullable(c.Job), nullable(c.Process), nullable(template), nullable(backups))
	return err
}

// Creating says whether a workspace is being created, and by what.
func (t *Tx) Creating(name string) (c Create, creating bool, err error) {
	creates, err := t.creates(`name = ?`, name)
	if err != nil || len(creates) == 0 {
		return c, false, err
	}
	return creates[0], true, nil
}

// Creates are the creates that have a workspace's data.
func (s *Store) Creates(ctx context.Context) (creates []Create, err error) {
	err = s.Update(ctx, func(t *Tx) error { creates, err = t.creates(`1`); return err })
	return creates, err
}

func (t *Tx) creates(which string, args ...any) (creates []Create, err error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT name, host, coalesce(created_by, ''), coalesce(created_process, '') FROM workspaces WHERE creating = 1 AND `+which+` ORDER BY name`, args...)
	if err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var c Create
		if err := rows.Scan(&c.Workspace, &c.Host, &c.Job, &c.Process); err != nil {
			return nil, fmt.Errorf("Menagerie's data: %w", err)
		}
		creates = append(creates, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	return creates, nil
}

// EndCreate ends the mark that a workspace is being created. The workspace stays.
func (t *Tx) EndCreate(name string) error {
	_, err := t.exec(`UPDATE workspaces SET creating = 0, created_by = NULL, created_process = NULL WHERE name = ?`, name)
	return err
}

// The Store's methods below are each one transaction.

// Exists says that a host has a workspace of that name, one being created included.
func (s *Store) Exists(ctx context.Context, name string) (exists bool, err error) {
	err = s.Update(ctx, func(t *Tx) error { exists, err = t.Exists(name); return err })
	return exists, err
}

// Host is the host of a workspace, "" for a name that none has.
func (s *Store) Host(ctx context.Context, name string) (host string, err error) {
	err = s.Update(ctx, func(t *Tx) error { host, err = t.Host(name); return err })
	return host, err
}

func (t *Tx) names(query string, args ...any) ([]string, error) {
	rows, err := t.tx.QueryContext(t.ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("Menagerie's data: %w", err)
		}
		out = append(out, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	return out, nil
}
