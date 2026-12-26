// ---
// relationships:
//   implements: [menagerie, choose-a-backup-repository-per-workspace]
//   references: workspace-api
// ---

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// BackupRepository is a registered backup repository: its permanent id, its
// display name, its Git URL, which holds one backup branch per workspace
// that backs up to it, and the credential its transfers use.
type BackupRepository struct {
	ID         string
	Name       string
	URL        string
	Credential Credential
	// Workspaces are the workspaces that back up to it, in name order.
	Workspaces []string
}

// Credential is what a backup repository's transfers authenticate with: a
// GitHub App by its configured name, or an SSH key by its public key in
// authorized-keys form with no comment. The zero Credential is a
// registration from an earlier release, whose URL chooses its credential.
type Credential struct {
	App string
	Key string
}

// IsZero reports whether c names no credential.
func (c Credential) IsZero() bool { return c == Credential{} }

// ErrNoBackupRepository means no backup repository has that id.
var ErrNoBackupRepository = errors.New("no registered backup repository has this id")

// ErrBackupRepositoryExists means a backup repository of that URL is
// registered. A *BackupRepositoryExistsError carries it.
var ErrBackupRepositoryExists = errors.New("a backup repository of this URL is registered")

// BackupRepositoryExistsError names the registration a URL has.
type BackupRepositoryExistsError struct{ ID, Name string }

func (e *BackupRepositoryExistsError) Error() string {
	return fmt.Sprintf("this repository is registered already, as %s (%s)", e.Name, e.ID)
}

// Is makes errors.Is match ErrBackupRepositoryExists.
func (e *BackupRepositoryExistsError) Is(target error) bool {
	return target == ErrBackupRepositoryExists
}

// ErrBackupRepositoryInUse means workspaces back up to a repository. A
// *BackupRepositoryInUseError carries it.
var ErrBackupRepositoryInUse = errors.New("workspaces back up to this repository")

// BackupRepositoryInUseError names the workspaces that back up to a
// repository.
type BackupRepositoryInUseError struct{ Workspaces []string }

func (e *BackupRepositoryInUseError) Error() string {
	return "workspace " + strings.Join(e.Workspaces, ", ") + " backs up to this repository"
}

// Is makes errors.Is match ErrBackupRepositoryInUse.
func (e *BackupRepositoryInUseError) Is(target error) bool {
	return target == ErrBackupRepositoryInUse
}

// BackupRepositoryID makes a backup repository's permanent id from its name,
// as TemplateID does, or "backups" when the name has no letter or digit.
func BackupRepositoryID(name string) string {
	if id := slug(name); id != "" {
		return id
	}
	return "backups"
}

// BackupRepository reads one registered backup repository, or
// ErrNoBackupRepository.
func (t *Tx) BackupRepository(id string) (BackupRepository, error) {
	var r BackupRepository
	var app, key sql.NullString
	err := t.tx.QueryRowContext(t.ctx, `SELECT id, name, url, credential_app, credential_key FROM backup_repositories WHERE id = ? AND removed_at IS NULL`, id).Scan(&r.ID, &r.Name, &r.URL, &app, &key)
	r.Credential = Credential{App: app.String, Key: key.String}
	if errors.Is(err, sql.ErrNoRows) {
		return BackupRepository{}, fmt.Errorf("%w: %s", ErrNoBackupRepository, id)
	}
	if err != nil {
		return BackupRepository{}, fmt.Errorf("Menagerie's data: %w", err)
	}
	if r.Workspaces, err = t.names(`SELECT name FROM workspaces WHERE backup_repository = ? ORDER BY name`, id); err != nil {
		return BackupRepository{}, err
	}
	if r.Workspaces == nil {
		r.Workspaces = []string{}
	}
	return r, nil
}

// RegisterBackupRepository records r, whose ID is empty, under
// BackupRepositoryID of its name with -2, -3 and on added while that id is
// taken, by a registration or by one that was removed, so an id never
// names two repositories. A URL that is registered is a *BackupRepositoryExistsError.
func (t *Tx) RegisterBackupRepository(r BackupRepository) (BackupRepository, error) {
	var existing, existingName string
	err := t.tx.QueryRowContext(t.ctx, `SELECT id, name FROM backup_repositories WHERE url = ? AND removed_at IS NULL`, r.URL).Scan(&existing, &existingName)
	switch {
	case err == nil:
		return BackupRepository{}, &BackupRepositoryExistsError{ID: existing, Name: existingName}
	case !errors.Is(err, sql.ErrNoRows):
		return BackupRepository{}, fmt.Errorf("Menagerie's data: %w", err)
	}
	base := BackupRepositoryID(r.Name)
	r.ID = base
	for n := 2; ; n++ {
		var taken int
		if err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM backup_repositories WHERE id = ?`, r.ID).Scan(&taken); err != nil {
			return BackupRepository{}, fmt.Errorf("Menagerie's data: %w", err)
		}
		if taken == 0 {
			break
		}
		r.ID = fmt.Sprintf("%s-%d", base, n)
	}
	if _, err := t.exec(`INSERT INTO backup_repositories (id, name, url, credential_app, credential_key) VALUES (?, ?, ?, ?, ?)`, r.ID, r.Name, r.URL, nullable(r.Credential.App), nullable(r.Credential.Key)); err != nil {
		return BackupRepository{}, err
	}
	return t.BackupRepository(r.ID)
}

// RegisterBackupRepository records a backup repository; see
// Tx.RegisterBackupRepository.
func (s *Store) RegisterBackupRepository(ctx context.Context, r BackupRepository) (recorded BackupRepository, err error) {
	err = s.Update(ctx, func(t *Tx) error { recorded, err = t.RegisterBackupRepository(r); return err })
	return recorded, err
}

// TryRegisterBackupRepository answers what RegisterBackupRepository would
// record, its id included, and its refusals, and stores nothing.
func (s *Store) TryRegisterBackupRepository(ctx context.Context, r BackupRepository) (recorded BackupRepository, err error) {
	err = s.Dry(ctx, func(t *Tx) error { recorded, err = t.RegisterBackupRepository(r); return err })
	return recorded, err
}

// SetBackupRepositoryCredential records the credential of the registered
// backup repository id, only while it is still registered at url, read in
// the same transaction; otherwise it is ErrBackupRepositoryChanged, or
// ErrNoBackupRepository for an id none has, and changes nothing. It
// returns the repository as recorded.
func (s *Store) SetBackupRepositoryCredential(ctx context.Context, id, url string, c Credential) (recorded BackupRepository, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		r, err := t.BackupRepository(id)
		if err != nil {
			return err
		}
		if r.URL != url {
			return fmt.Errorf("%w: %s", ErrBackupRepositoryChanged, id)
		}
		if _, err := t.exec(`UPDATE backup_repositories SET credential_app = ?, credential_key = ? WHERE id = ?`, nullable(c.App), nullable(c.Key), id); err != nil {
			return err
		}
		recorded, err = t.BackupRepository(id)
		return err
	})
	return recorded, err
}

// BackupRepositories lists the registered backup repositories by name
// without regard to case, then by name and id, each with the workspaces
// that back up to it.
func (s *Store) BackupRepositories(ctx context.Context) (out []BackupRepository, err error) {
	err = s.Update(ctx, func(t *Tx) error { out, err = t.BackupRepositories(); return err })
	return out, err
}

// BackupRepositories lists the registered backup repositories; see
// Store.BackupRepositories.
func (t *Tx) BackupRepositories() ([]BackupRepository, error) {
	ids, err := t.names(`SELECT id FROM backup_repositories WHERE removed_at IS NULL ORDER BY name COLLATE NOCASE, name, id`)
	if err != nil {
		return nil, err
	}
	out := make([]BackupRepository, 0, len(ids))
	for _, id := range ids {
		r, err := t.BackupRepository(id)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// BackupRepository reads one registered backup repository, or
// ErrNoBackupRepository.
func (s *Store) BackupRepository(ctx context.Context, id string) (r BackupRepository, err error) {
	err = s.Update(ctx, func(t *Tx) error { r, err = t.BackupRepository(id); return err })
	return r, err
}

// RemoveBackupRepository removes a backup repository no workspace backs up
// to; one that workspaces back up to is a *BackupRepositoryInUseError
// naming them, and the foreign key refuses its row's deletion too. Its row
// stays, marked removed, so its id is never registered again. The repository itself,
// and the branches it holds, are left as they are.
func (s *Store) RemoveBackupRepository(ctx context.Context, id string) error {
	return s.Update(ctx, func(t *Tx) error {
		r, err := t.BackupRepository(id)
		if err != nil {
			return err
		}
		if len(r.Workspaces) > 0 {
			return &BackupRepositoryInUseError{Workspaces: r.Workspaces}
		}
		_, err = t.exec(`UPDATE backup_repositories SET removed_at = ? WHERE id = ?`, time.Now().UTC().Format(time.RFC3339Nano), id)
		return err
	})
}

// WorkspaceBackupRepository is the backup repository a workspace backs up
// to, and false when the data holds none for it.
func (s *Store) WorkspaceBackupRepository(ctx context.Context, workspace string) (r BackupRepository, ok bool, err error) {
	err = s.Update(ctx, func(t *Tx) error { r, ok, err = t.WorkspaceBackupRepository(workspace); return err })
	return r, ok, err
}

// WorkspaceBackupRepository is the backup repository a workspace backs up
// to, and false when the data holds none for it.
func (t *Tx) WorkspaceBackupRepository(workspace string) (r BackupRepository, ok bool, err error) {
	id, err := t.holder(`SELECT coalesce(backup_repository, '') FROM workspaces WHERE name = ?`, workspace)
	if err != nil || id == "" {
		return r, false, err
	}
	r, err = t.BackupRepository(id)
	return r, err == nil, err
}

// WorkspaceBackupRepositories maps each workspace that has a backup
// repository to it.
func (s *Store) WorkspaceBackupRepositories(ctx context.Context) (map[string]BackupRepository, error) {
	repositories, err := s.BackupRepositories(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]BackupRepository{}
	for _, r := range repositories {
		for _, name := range r.Workspaces {
			out[name] = r
		}
	}
	return out, nil
}

// SetWorkspaceBackupRepository makes the registered backup repository id
// the one a workspace backs up to, giving the workspace its data when it has
// none.
func (s *Store) SetWorkspaceBackupRepository(ctx context.Context, workspace, id string) error {
	return s.Update(ctx, func(t *Tx) error {
		if _, err := t.BackupRepository(id); err != nil {
			return err
		}
		if err := t.AddWorkspace(workspace); err != nil {
			return err
		}
		_, err := t.exec(`UPDATE workspaces SET backup_repository = ? WHERE name = ?`, id, workspace)
		return err
	})
}

// ErrBackupRepositoryChanged means the registered backup repository of an id
// no longer has the URL a caller checked: it was removed, and another
// registration took its id.
var ErrBackupRepositoryChanged = errors.New("the backup repository is no longer registered at the URL that was checked")

// SwitchWorkspaceBackupRepository makes the registered backup repository id
// the one a workspace backs up to, as SetWorkspaceBackupRepository does,
// only while id is still registered at url, read in the same transaction.
// Otherwise it is ErrBackupRepositoryChanged, or ErrNoBackupRepository for
// an id none has, and changes nothing.
func (s *Store) SwitchWorkspaceBackupRepository(ctx context.Context, workspace, id, url string) error {
	return s.Update(ctx, func(t *Tx) error {
		r, err := t.BackupRepository(id)
		if err != nil {
			return err
		}
		if r.URL != url {
			return fmt.Errorf("%w: %s", ErrBackupRepositoryChanged, id)
		}
		if err := t.AddWorkspace(workspace); err != nil {
			return err
		}
		_, err = t.exec(`UPDATE workspaces SET backup_repository = ? WHERE name = ?`, id, workspace)
		return err
	})
}

// AdoptBackupRepository gives every workspace that has no backup repository
// the registered backup repository id, and returns how many it gave it.
func (t *Tx) AdoptBackupRepository(id string) (int64, error) {
	result, err := t.exec(`UPDATE workspaces SET backup_repository = ? WHERE backup_repository IS NULL`, id)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("Menagerie's data: %w", err)
	}
	return n, nil
}
