package backups

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	git "github.com/go-git/go-git/v5"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/credential"
)

// keyless authenticates to nothing: a local repository asks for none.
type keyless struct{ Credentials }

func (keyless) Auth(credential.Credential) backup.Auth { return nil }

// A workspace backs up to the repository its assignment names, and one with
// none fails before any transfer. A command's assignment decides over the stored one.
func TestAWorkspaceIsBackedUpToTheRepositoryOfItsAssignment(t *testing.T) {
	base := t.TempDir()
	repository := func(name string) *agentprotocol.BackupRepository {
		path := filepath.Join(base, name+".git")
		if _, err := git.PlainInit(path, true); err != nil {
			t.Fatal(err)
		}
		return &agentprotocol.BackupRepository{ID: name, Name: name, URL: path}
	}
	stored, commanded := repository("stored"), repository("commanded")
	folder := filepath.Join(base, "alpha")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := backup.Init(folder, "alpha"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, backup.RecordName), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := backup.CommitRoot(folder, "alpha", backup.Output{Record: backup.RecordName}, "a commit", t.Output()); err != nil {
		t.Fatal(err)
	}
	r := &Repositories{Credentials: keyless{}, Assigned: func(_ context.Context, workspace string) (agentprotocol.Assignment, error) {
		out := agentprotocol.Assignment{Workspace: workspace}
		if workspace == "alpha" {
			out.BackupRepository = stored
		}
		return out, nil
	}}
	has := func(repo *agentprotocol.BackupRepository) bool {
		_, found, err := r.Remote(*repo).BranchCommit(t.Context(), "alpha")
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if _, err := r.For(agentprotocol.Assignment{Workspace: "alpha", BackupRepository: commanded}).Push(t.Context(), folder, "alpha", t.Output()); err != nil || has(stored) || !has(commanded) {
		t.Fatalf("a command's backup: %v", err)
	}
	if _, err := r.Push(t.Context(), folder, "alpha", t.Output()); err != nil || !has(stored) {
		t.Fatalf("the agent's own backup: %v", err)
	}
	_, err := r.Push(t.Context(), t.TempDir(), "beta", t.Output())
	var none *NoRepositoryError
	if !errors.As(err, &none) || none.Workspace != "beta" {
		t.Fatalf("%v", err)
	}
}
