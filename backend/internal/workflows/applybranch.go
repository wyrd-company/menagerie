// ---
// relationships:
//   implements: menagerie
//   references: [workspace-api, backup-force-push-overwrites-branch]
// ---

package workflows

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

// Job error kinds of the apply-branch operation, beside backup-failed and
// the container operations' kinds.
const (
	KindBranchNotFound = "branch-not-found"
	KindFetchFailed    = "fetch-failed"
	KindNotApplicable  = "not-applicable"
	KindApplyFailed    = "apply-failed"
)

// applyBranch checks an apply-branch. It changes nothing.
func (w *Workflows) applyBranch(_ context.Context, command agentprotocol.StartJob) (jobsRunner, error) {
	name := command.Assignment.Workspace
	if _, err := w.named(name); err != nil {
		return nil, err
	}
	parameters, err := parametersOf[agentprotocol.ApplyBranchParameters](command)
	if err != nil {
		return nil, err
	}
	if _, err := backup.ApplyBranch(parameters.Branch); err != nil {
		return nil, &agentprotocol.Error{Kind: "invalid-branch", Message: err.Error()}
	}
	folder, err := agent.ExistingFolder(w.opts.Root, name)
	if err != nil {
		return nil, err
	}
	a := &applying{w: w, runtime: w.opts.Runtime(command.Assignment), name: name, folder: folder, branch: parameters.Branch, remote: w.backups(command.Assignment), applied: appliedOf(command.Assignment)}
	if known := parameters.Template; known != nil {
		tpl := templateOf(command.Assignment, agentprotocol.PinnedVersion{Version: known.CurrentVersion})
		for _, v := range known.Versions {
			a.versions = append(a.versions, applied.Version{Version: v.Version, Tag: v.Tag, Commit: given(v.Commit)})
		}
		a.template, a.moved = &tpl, known.CurrentMoved
	}
	return a.run, nil
}

// applying is one apply-branch job.
//
// Its messages name the branch, the workspace and commits, never the
// workspace repository's address or a transport error, which may carry
// it.
type applying struct {
	w       *Workflows
	runtime Runtime
	name    string
	folder  string
	// own is the folder for what the job does itself.
	own    string
	branch string
	remote backupOf
	// template is the workspace's registered template at its current version, nil
	// for none, versions are those its checks found, and moved says that the tag of
	// the current one has moved.
	template *template
	versions []applied.Version
	moved    bool
	// applied is the version last applied before the job.
	applied applied.State
	// running is whether the devcontainer ran before the apply stopped
	// it; stopped is whether the apply has left it stopped.
	running, stopped bool
	// record is the version that the applied record gives after the planned merge, nil
	// when the merge does not touch it.
	record *applied.State
}

func (a *applying) run(ctx context.Context, run *jobs.Run) error {
	if err := run.Phase("fetch"); err != nil {
		return fmt.Errorf("%w; nothing was changed", err)
	}
	a.own = run.Own(a.folder)
	defer func() {
		if err := backup.RemoveFetched(a.own, a.name); err != nil {
			fmt.Fprintf(run.Log(""), "could not delete %s; the next apply replaces it\n", backup.FetchedRef)
		}
	}()
	r, err := a.remote.remote(run)
	if err != nil {
		return &jobs.Failure{Kind: KindFetchFailed, Err: fmt.Errorf("the workspace has no backup repository to fetch branch %s from; nothing was changed", a.branch)}
	}
	fetched, err := r.Fetch(ctx, a.own, a.name, a.branch, run.Log("fetch: "))
	if errors.Is(err, backup.ErrBranchNotFound) {
		return &jobs.Failure{Kind: KindBranchNotFound, Err: fmt.Errorf("the workspace repository has no branch %s; nothing was changed", a.branch)}
	}
	var shallow *backup.NotApplicableError
	if errors.As(err, &shallow) {
		return &jobs.Failure{Kind: KindNotApplicable, Err: fmt.Errorf("branch %s cannot be applied: %s; nothing was changed", a.branch, shallow.Reason)}
	}
	if err != nil {
		return &jobs.Failure{Kind: KindFetchFailed, Err: fmt.Errorf("fetching branch %s from the workspace repository failed; nothing was changed", a.branch)}
	}
	fmt.Fprintf(run.Log(""), "fetched branch %s at %s\n", a.branch, fetched)

	before, failure := a.backUp(ctx, run, false)
	if failure != nil {
		return failure
	}
	plan, failure := a.plan(ctx, run, fetched, before.Hash)
	if failure != nil {
		return failure
	}
	if plan.Outcome == backup.AlreadyApplied {
		fmt.Fprintf(run.Log(""), "branch %s at %s is already applied; nothing changed and the devcontainer was not rebuilt\n", a.branch, fetched)
		// The workspace's own branch then contains the remote's commit, so
		// the push only moves the remote forward.
		if a.branch == a.name {
			if err := run.Phase("backup"); err != nil {
				return fmt.Errorf("%w; branch %s is already applied, and is not backed up", err, a.branch)
			}
			if err := push(ctx, a.remote, a.folder, a.name, run); err != nil {
				return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("branch %s is already applied, but the backup of the workspace failed", a.branch)}
			}
		}
		return nil
	}

	// Nothing in the devcontainer writes to the folder while the apply
	// does. What it wrote before it stopped is committed, and the merge is
	// planned again on top of it. A refusal returns the devcontainer to
	// its state before the stop.
	status, err := a.runtime.Status(ctx, a.folder)
	if err != nil {
		return agent.ContainerFailure(fmt.Errorf("reading the devcontainer's state failed: %w; nothing was applied", err))
	}
	a.running = status.State == devcontainer.StateRunning
	if err := run.Phase("stop"); err != nil {
		return fmt.Errorf("%w; nothing was applied", err)
	}
	a.stopped = true
	// Written as a console line, so it stays when a time limit replaces
	// the job's error.
	defer func() {
		if a.stopped {
			fmt.Fprintln(run.Log(""), StoppedNotice)
		}
	}()
	if err := a.runtime.Stop(ctx, a.folder, run); err != nil {
		return agent.ContainerFailure(fmt.Errorf("the devcontainer did not stop: %w; nothing was applied", err))
	}
	again, failure := a.backUp(ctx, run, true)
	if failure != nil {
		return a.resume(ctx, run, failure)
	}
	if again.Changed {
		before = again
		if plan, failure = a.plan(ctx, run, fetched, before.Hash); failure != nil {
			return a.resume(ctx, run, failure)
		}
	}

	kept := "backed up"
	if a.branch == a.name {
		kept = "committed but not backed up"
	}
	if err := run.Phase("apply"); err != nil {
		return fmt.Errorf("%w; nothing was applied", err)
	}
	if failure := a.unmounted(ctx, run); failure != nil {
		return a.resume(ctx, run, failure)
	}
	if err := run.Here(); err != nil {
		return fmt.Errorf("%w; nothing was applied", err)
	}
	applied, err := plan.Write(a.own, run.Log("apply: "))
	var refused *backup.NotApplicableError
	var failed *backup.ApplyError
	switch {
	case errors.As(err, &refused):
		return a.resume(ctx, run, a.refusal(run, refused, fetched, before.Hash))
	case errors.As(err, &failed):
		return &jobs.Failure{Kind: KindApplyFailed, Err: fmt.Errorf("applying branch %s failed: %w; files written before the failure remain in %s; the state before the apply is %s as %s; the devcontainer is stopped; recovery is manual", a.branch, failed, a.folder, kept, before.Hash)}
	case err != nil:
		return a.resume(ctx, run, &jobs.Failure{Kind: KindApplyFailed, Err: fmt.Errorf("applying branch %s failed: %w; nothing was applied", a.branch, err)})
	}
	fmt.Fprintf(run.Log(""), "applied branch %s (%s): the workspace branch moved from %s to %s\n", a.branch, applied.Outcome, applied.Before, applied.Hash)
	if record := a.record; record != nil {
		fmt.Fprintf(run.Log(""), "the workspace's applied version is now %s, at commit %q\n", record.Version, record.Commit)
	}

	if err := run.Phase("backup"); err != nil {
		return fmt.Errorf("%w; branch %s was applied as %s, and is not backed up", err, a.branch, applied.Hash)
	}
	if err := push(ctx, a.remote, a.folder, a.name, run); err != nil {
		return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("branch %s was applied as %s, but its backup failed; the devcontainer was not rebuilt", a.branch, applied.Hash)}
	}
	if err := a.runtime.Rebuild(ctx, a.folder, run); err != nil {
		if started(err) {
			a.stopped = false
			return agent.ContainerFailure(fmt.Errorf("branch %s was applied and backed up as %s: %w", a.branch, applied.Hash, err))
		}
		return agent.ContainerFailure(fmt.Errorf("branch %s was applied and backed up as %s, but the devcontainer did not rebuild: %w", a.branch, applied.Hash, err))
	}
	a.stopped = false
	return nil
}

// StoppedNotice is the console line of every apply-branch exit that
// leaves the devcontainer stopped.
const StoppedNotice = "the devcontainer is stopped; start or rebuild it"

// MountedReason refuses an apply while another container can write to
// the workspace folder.
const MountedReason = "a running container mounts the workspace folder"

// unmounted refuses the apply while a running container other than
// Menagerie's own has a bind mount of the workspace folder, of a path
// inside it, or of a folder that contains it. The console names each by
// its short id.
func (a *applying) unmounted(ctx context.Context, run *jobs.Run) error {
	ids, err := a.runtime.Mounting(ctx, a.folder)
	if err != nil {
		return &jobs.Failure{Kind: KindApplyFailed, Err: fmt.Errorf("listing the running containers failed: %w; nothing was applied", err)}
	}
	if len(ids) == 0 {
		return nil
	}
	for _, id := range ids {
		fmt.Fprintf(run.Log(""), "running container %s mounts the workspace folder\n", id)
	}
	return &jobs.Failure{Kind: KindNotApplicable, Err: fmt.Errorf("branch %s cannot be applied: %s; nothing was applied", a.branch, MountedReason)}
}

// backUp commits every local change and, unless the branch to apply is
// the workspace's own, backs the workspace branch up: always, or with
// onlyChanged only when the commit changed something. The workspace's own
// branch is not pushed before the apply: the push would replace the
// commits about to be applied on the remote.
func (a *applying) backUp(ctx context.Context, run *jobs.Run, onlyChanged bool) (backup.Commit, error) {
	if err := run.Phase("backup-local-changes"); err != nil {
		return backup.Commit{}, fmt.Errorf("%w; nothing was applied", err)
	}
	c, err := backup.CommitAll(a.own, a.name, fmt.Sprintf("Back up local changes before applying %s", a.branch), run.Log("commit: "))
	if err != nil {
		return c, &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("committing local changes failed: %w; nothing was applied", err)}
	}
	if c.Changed {
		fmt.Fprintf(run.Log(""), "committed local changes as %s\n", c.Hash)
	} else {
		fmt.Fprintf(run.Log(""), "no local changes; branch %s is at %s\n", a.name, c.Hash)
	}
	switch {
	case a.branch == a.name:
		fmt.Fprintf(run.Log(""), "the workspace's own branch %s is not pushed before the apply, so that its commits stay on the workspace repository\n", a.name)
	case onlyChanged && !c.Changed:
	default:
		if err := run.Phase("backup"); err != nil {
			return c, fmt.Errorf("%w; nothing was applied", err)
		}
		if err := push(ctx, a.remote, a.folder, a.name, run); err != nil {
			return c, &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("backing up the workspace before applying %s failed; nothing was applied", a.branch)}
		}
	}
	return c, nil
}

// plan works out the apply against the workspace branch at head, and
// refuses a merge that would move the workspace's applied record backward
// (see forward).
func (a *applying) plan(ctx context.Context, run *jobs.Run, fetched, head plumbing.Hash) (*backup.Plan, error) {
	if err := run.Phase("plan"); err != nil {
		return nil, fmt.Errorf("%w; nothing was applied", err)
	}
	plan, err := backup.PlanApply(a.own, a.name, a.branch, run.Log("apply: "))
	var refused *backup.NotApplicableError
	switch {
	case errors.As(err, &refused):
		return nil, a.refusal(run, refused, fetched, head)
	case err != nil:
		return nil, &jobs.Failure{Kind: KindApplyFailed, Err: fmt.Errorf("applying branch %s failed: %w; nothing was applied", a.branch, err)}
	}
	if a.record, err = a.forward(ctx, plan); err != nil {
		var refused *backup.NotApplicableError
		if errors.As(err, &refused) {
			return nil, a.refusal(run, refused, fetched, head)
		}
		return nil, err
	}
	return plan, nil
}

// forward reads, before anything is written, only the applied record a
// planned merge would leave, when it changes the record. The workspace
// must have a registered template; the record must be a file of at most
// recordLimit bytes that Toha can read; the one rule (applied.VersionOf)
// must give it a version: of the template's source, at a full object id,
// the found version whose tag is at that commit, the ref's when the ref is
// a version; that version must not be the current version while its tag
// has moved; and it must be no older than the workspace's applied version,
// or, while that version is unknown, its found tag's commit must be the
// record's and descend from the applied commit, as an upgrade checks.
// Anything else refuses the apply as not-applicable, naming both versions
// or commits, quoted. It returns the version that the record gives, or nil when
// the merge leaves the record as it is.
func (a *applying) forward(ctx context.Context, plan *backup.Plan) (*applied.State, error) {
	change, err := plan.Change(a.own, applied.FileName, recordLimit)
	if err != nil {
		return nil, &jobs.Failure{Kind: KindApplyFailed, Err: fmt.Errorf("reading the applied record branch %s would write failed: %w; nothing was applied", a.branch, err)}
	}
	if !change.Changed {
		return nil, nil
	}
	refuse := func(format string, args ...any) error {
		return &backup.NotApplicableError{Reason: fmt.Sprintf(format, args...), Paths: []string{applied.FileName}}
	}
	if a.template == nil {
		return nil, refuse("the branch changes the applied record of workspace %s, which has no registered template to check it against", a.name)
	}
	tpl, previous := *a.template, a.applied
	was := "version " + previous.Version
	if previous.Version == "" {
		was = fmt.Sprintf("an unknown version at commit %q", previous.Commit)
	}
	switch {
	case !change.After.Present:
		return nil, refuse("the branch removes the applied record, where the workspace has %s", was)
	case !change.After.Regular:
		return nil, refuse("the branch leaves an applied record that is not a file, where the workspace has %s", was)
	case change.After.TooLarge:
		return nil, refuse("the branch leaves an applied record larger than %d bytes, where the workspace has %s", recordLimit, was)
	}
	record, err := applied.Parse(change.After.Data)
	if err != nil {
		return nil, refuse("the branch leaves an applied record Toha cannot read (%v), where the workspace has %s", err, was)
	}
	// One rule gives every applied version taken from a record: the found
	// version whose tag is at the record's commit, the ref's when the ref
	// is a version.
	found, err := applied.VersionOf(record, applied.Template{ID: tpl.ID, Source: tpl.Source, Versions: a.versions})
	if err != nil {
		return nil, refuse("the branch's applied record gives no version: %v; the workspace has %s", err, was)
	}
	if found.Version == tpl.Version.Version && a.moved {
		return nil, refuse("the branch's applied record names version %s, whose tag has moved since Menagerie recorded it; upgrade the template to that version again first", found.Version)
	}
	out := &applied.State{Version: found.Version, Commit: record.Commit}
	if previous.Version != "" {
		if applied.Newer(previous.Version, found.Version) {
			return nil, refuse("the branch's applied record names version %s, older than the workspace's version %s", found.Version, previous.Version)
		}
		return out, nil
	}
	// An unknown applied version moves only to a record whose commit
	// descends from the applied commit.
	if previous.Commit == "" {
		return nil, refuse("the branch's applied record names version %s at commit %q, and the workspace's applied version and commit are not known, so it cannot be told to move forward", found.Version, record.Commit)
	}
	checked, err := a.w.opts.Templates.CheckSince(ctx, tpl.Address, found.Tag, previous.Commit, templates.CredentialOf(tpl.Credential.App, tpl.Credential.Key))
	var unavailable *templates.UnavailableError
	switch {
	case errors.As(err, &unavailable):
		return nil, &jobs.Failure{Kind: KindTemplateUnavailable, Err: fmt.Errorf("the template service could not say whether version %s descends from the applied commit %q: %w; nothing was applied", found.Version, previous.Commit, err)}
	case err != nil:
		return nil, refuse("the template service refused to check version %s against the applied commit %q%s (%s)", found.Version, previous.Commit, gitcreds.Phrase(tpl.Credential), refusalKind(err))
	case checked.Commit != record.Commit:
		return nil, refuse("the branch's applied record names version %s at commit %q, but its tag is now at commit %q", found.Version, record.Commit, checked.Commit)
	case !*checked.Descends:
		return nil, refuse("the branch's applied record names version %s at commit %q, which does not descend from the workspace's applied commit %q", found.Version, record.Commit, previous.Commit)
	}
	return out, nil
}

// recordLimit bounds the applied record Apply branch reads.
var recordLimit int64 = applied.MaxRecord

// refusal lists a refused apply's paths in the console and is its job
// failure.
func (a *applying) refusal(run *jobs.Run, refused *backup.NotApplicableError, fetched, head plumbing.Hash) error {
	for _, p := range refused.Paths {
		fmt.Fprintf(run.Log(""), "not applicable: %s\n", p)
	}
	return &jobs.Failure{Kind: KindNotApplicable, Err: fmt.Errorf("branch %s at %s cannot be applied: %s; nothing was applied; the workspace branch is at %s", a.branch, fetched, refusal(refused), head)}
}

// resume starts the devcontainer again after a failure that left the
// folder as it was when the devcontainer stopped, and returns failure.
// When the start fails, the start's failure is the job's error and
// failure's message stays in the console.
func (a *applying) resume(ctx context.Context, run *jobs.Run, failure error) error {
	if !a.running {
		fmt.Fprintln(run.Log(""), "nothing was applied; the devcontainer was not running before the apply, so it stays stopped")
		return failure
	}
	fmt.Fprintln(run.Log(""), "nothing was applied; starting the devcontainer again")
	// The start runs even after the job was cancelled, within its own
	// bound.
	limit := a.w.opts.RestartLimit
	if limit <= 0 {
		limit = DefaultRestartLimit
	}
	start, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	defer cancel()
	if err := a.runtime.Start(start, a.folder, run); started(err) {
		fmt.Fprintln(run.Log(""), err)
	} else if err != nil {
		fmt.Fprintf(run.Log(""), "starting the devcontainer again failed: %v\n", err)
		fmt.Fprintln(run.Log(""), failure)
		return agent.ContainerFailure(fmt.Errorf("nothing was applied, and the devcontainer did not start again: %w", err))
	}
	a.stopped = false
	return failure
}

// DefaultRestartLimit bounds the start after a refusal when the start
// operation has no time limit.
const DefaultRestartLimit = 10 * time.Minute

// refusal describes a refused apply for the job's error.
func refusal(e *backup.NotApplicableError) string {
	if len(e.Paths) == 0 {
		return e.Reason
	}
	return e.Reason + " [paths: " + strings.Join(e.Paths, ", ") + "]"
}
