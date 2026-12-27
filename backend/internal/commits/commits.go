// ---
// relationships:
//   implements: menagerie
//   references: [workspace-api, workspace, workspace-fills-its-backup-branch]
// ---

// Package commits runs the commit operation: a job that commits every
// change of a workspace on its branch, as git add --all and a commit would,
// and backs the branch up. Scheduled commits start it on each idle
// workspace that has changes; a workspace's socket starts it for its own
// workspace.
package commits

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Job error kinds of the commit operation.
const (
	KindCommitFailed = "commit-failed"
	KindBackupFailed = "backup-failed"
)

// Commit messages of the commits an agent starts itself.
const (
	// AutomaticMessage is the message of a scheduled commit.
	AutomaticMessage = "chore(menagerie): automatic commit"
)

// Remote backs up a workspace branch. *backup.Remote satisfies it.
type Remote interface {
	Push(ctx context.Context, folder, workspace string, progress io.Writer) (bool, error)
}

// ErrNotBackedUp means that a workspace is not committed now: this host does not know
// where its backups go, knows that they are not this folder's, or cannot use its workspace
// root.
var ErrNotBackedUp = errors.New("the workspace has no known place for its backups, so it is not committed")

// Options compose the commit operation.
type Options struct {
	Root *workspace.Root
	// Assigned is the assignment that this host has of a workspace, by which it backs up
	// the commits it starts itself. An error means that the workspace is not to be
	// committed now.
	Assigned func(ctx context.Context, workspace string) (agentprotocol.Assignment, error)
	// Remote backs up to the repository that an assignment names.
	Remote func(agentprotocol.Assignment) Remote
	Jobs   *jobs.Manager
}

// Commits starts commit jobs.
type Commits struct{ opts Options }

// New returns the commit operation.
func New(opts Options) *Commits { return &Commits{opts: opts} }

// Outcome is what a commit job did. It is complete once the job has ended.
type Outcome struct {
	mu      sync.Mutex
	commit  string
	changed bool
	pushed  bool
}

// Result returns the workspace branch's commit after the commit phase, or
// "" when that phase failed; whether the phase made a commit; and whether
// the backup changed the workspace repository's branch.
func (o *Outcome) Result() (commit string, changed, pushed bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.commit, o.changed, o.pushed
}

// Operation is the commit operation of a start-job.
func (c *Commits) Operation() agent.Operation {
	return func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
		name := command.Assignment.Workspace
		folder, err := agent.ExistingFolder(c.opts.Root, name)
		if err != nil {
			return nil, err
		}
		parameters, ok := command.Parameters.(agentprotocol.CommitParameters)
		if !ok {
			return nil, errors.New("a commit with parameters of another operation")
		}
		return c.runner(folder, name, parameters.Message, func(context.Context) (Remote, error) { return c.opts.Remote(command.Assignment), nil }, &Outcome{}), nil
	}
}

// Start starts a commit job on the workspace with message. It returns a
// *jobs.BusyError when the workspace has an unfinished job, an error
// matching workspace.ErrNotFound when it has no folder, and one matching
// ErrNotBackedUp when it is not to be committed. The job looks at that again, once
// it has the workspace's slot, so the repository it finds is the workspace's until it
// ends.
func (c *Commits) Start(name, message string) (*jobs.Job, *Outcome, error) {
	assigned := func(ctx context.Context) (Remote, error) {
		assignment, err := c.opts.Assigned(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrNotBackedUp, err)
		}
		return c.opts.Remote(assignment), nil
	}
	if _, err := assigned(context.Background()); err != nil {
		return nil, nil, err
	}
	folder, err := c.opts.Root.Folder(name)
	if err != nil {
		return nil, nil, err
	}
	outcome := &Outcome{}
	job, err := c.opts.Jobs.Start(name, agentprotocol.OperationCommit, c.runner(folder, name, message, assigned, outcome))
	if err != nil {
		return nil, nil, err
	}
	return job, outcome, nil
}

// runner commits the workspace's changes, then force-pushes its branch.
// The push runs even when nothing changed, so a backup that failed before
// is retried.
func (c *Commits) runner(folder, name, message string, remoteOf func(context.Context) (Remote, error), outcome *Outcome) jobs.Runner {
	return func(ctx context.Context, run *jobs.Run) error {
		// A job started as Menagerie shuts down, or cancelled before it
		// ran, writes nothing.
		if ctx.Err() != nil {
			return &jobs.Failure{Kind: KindCommitFailed, Err: errors.New("the job was cancelled before its commit phase; nothing was committed or backed up")}
		}
		if err := run.Phase("commit"); err != nil {
			return fmt.Errorf("%w; nothing was committed or backed up", err)
		}
		own := run.Own(folder)
		remote, err := remoteOf(ctx)
		if err != nil {
			return &jobs.Failure{Kind: KindCommitFailed, Err: fmt.Errorf("%w; nothing was committed or backed up", err)}
		}
		commit, err := backup.CommitAll(own, name, message, run.Log("commit: "))
		if err != nil {
			return &jobs.Failure{Kind: KindCommitFailed, Err: fmt.Errorf("committing the workspace's changes failed: %w; nothing was backed up", err)}
		}
		outcome.mu.Lock()
		outcome.commit, outcome.changed = commit.Hash.String(), commit.Changed
		outcome.mu.Unlock()
		if commit.Changed {
			fmt.Fprintf(run.Log(""), "committed %s on branch %s\n", commit.Hash, name)
		} else {
			fmt.Fprintf(run.Log(""), "nothing to commit; branch %s is at %s\n", name, commit.Hash)
		}

		if err := run.Phase("backup"); err != nil {
			return fmt.Errorf("%w; branch %s is at %s, and is not backed up", err, name, commit.Hash)
		}
		pushed, err := remote.Push(ctx, own, name, run.Log("backup: "))
		if err != nil {
			return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("branch %s is at %s, but its backup failed: %w; the next commit job pushes it again", name, commit.Hash, err)}
		}
		outcome.mu.Lock()
		outcome.pushed = pushed
		outcome.mu.Unlock()
		if pushed {
			fmt.Fprintf(run.Log(""), "pushed branch %s to the workspace repository\n", name)
		} else {
			fmt.Fprintf(run.Log(""), "branch %s in the workspace repository is already up to date\n", name)
		}
		return nil
	}
}
