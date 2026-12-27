// ---
// relationships:
//   implements: [menagerie, choose-a-backup-repository-per-workspace, choose-a-credential-per-backup-repository]
//   references: [workspace-api, configuration]
// ---

// Package backups reaches a backup repository from the host of a workspace, with the
// credential it names. It checks one that is to be registered, and backs up a
// workspace to the one its assignment names.
package backups

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/credential"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
)

// DefaultCheckWait bounds a registration's write check.
const DefaultCheckWait = agentsession.BackupWriteWait

// The checks a registration runs, as a CheckError names them.
const (
	CheckURL        = "url"
	CheckCredential = "credential"
	CheckWrite      = "write"
)

// CheckError refuses a repository that failed a registration check. Check
// is CheckURL, CheckCredential or CheckWrite; the message names what
// failed and no secret.
type CheckError struct {
	Check   string
	Message string
}

func (e *CheckError) Error() string { return e.Message }

// NoRepositoryError says that a workspace has no backup repository, so it
// cannot be backed up.
type NoRepositoryError struct{ Workspace string }

func (e *NoRepositoryError) Error() string {
	return fmt.Sprintf("workspace %s has no backup repository; register one and move the workspace's backups to it", e.Workspace)
}

// Credentials gives a credential its transfers' authentication, and
// checks that a credential fits a URL. *gitcreds.Source satisfies it.
type Credentials interface {
	Auth(c credential.Credential) backup.Auth
	// Fit refuses, with a *gitcreds.FitError, a credential a new
	// registration of url cannot have.
	Fit(ctx context.Context, url string, c credential.Credential) error
}

// Repositories reaches backup repositories, each with its own credential.
type Repositories struct {
	Credentials Credentials
	// Assigned is the assignment that this host has of a workspace, which the
	// commits that the agent starts itself are backed up by.
	Assigned func(ctx context.Context, workspace string) (agentprotocol.Assignment, error)
	// CheckWait bounds a registration's write check; zero is
	// DefaultCheckWait.
	CheckWait time.Duration
}

// Remote is the repository repo, reached with its credential.
func (r *Repositories) Remote(repo agentprotocol.BackupRepository) *backup.Remote {
	return &backup.Remote{URL: repo.URL, Auth: r.Credentials.Auth(gitcreds.Assigned(repo.Credential))}
}

// Of is the repository that an assignment's workspace backs up to, or a
// *NoRepositoryError.
func (r *Repositories) Of(assignment agentprotocol.Assignment) (*backup.Remote, error) {
	if assignment.BackupRepository == nil {
		return nil, &NoRepositoryError{Workspace: assignment.Workspace}
	}
	return r.Remote(*assignment.BackupRepository), nil
}

// Check runs a registration's credential and write checks on this host.
func (r *Repositories) Check(ctx context.Context, repo agentprotocol.BackupRepository) error {
	c := gitcreds.Assigned(repo.Credential)
	if err := r.Credentials.Fit(ctx, repo.URL, c); err != nil {
		var fit *gitcreds.FitError
		if errors.As(err, &fit) {
			return &CheckError{Check: CheckCredential, Message: fit.Message}
		}
		return err
	}
	wait := r.CheckWait
	if wait == 0 {
		wait = DefaultCheckWait
	}
	checkCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if err := r.Remote(repo).CheckWrite(checkCtx, io.Discard); err != nil {
		if checkCtx.Err() != nil && ctx.Err() == nil {
			return &CheckError{Check: CheckWrite, Message: fmt.Sprintf("the repository did not answer within %s%s", wait, gitcreds.Phrase(c))}
		}
		return &CheckError{Check: CheckWrite, Message: "Menagerie could not write to the repository" + gitcreds.Phrase(c) + ": " + strings.TrimPrefix(err.Error(), "write check: ")}
	}
	return nil
}

// Push backs a workspace's branch up to the repository that this host has for it as
// the push begins; see backup.Remote.Push.
func (r *Repositories) Push(ctx context.Context, folder, workspace string, progress io.Writer) (bool, error) {
	assignment, err := r.Assigned(ctx, workspace)
	if err != nil {
		return false, err
	}
	return r.For(assignment).Push(ctx, folder, workspace, progress)
}

// For backs up to the repository that a command's assignment names.
func (r *Repositories) For(assignment agentprotocol.Assignment) Commanded {
	return Commanded{r, assignment}
}

// Commanded is the backup of a command's workspace.
type Commanded struct {
	repositories *Repositories
	assignment   agentprotocol.Assignment
}

// Push backs the workspace branch up; see backup.Remote.Push.
func (c Commanded) Push(ctx context.Context, folder, workspace string, progress io.Writer) (bool, error) {
	remote, err := c.repositories.Of(c.assignment)
	if err != nil {
		return false, err
	}
	return remote.Push(ctx, folder, workspace, progress)
}
