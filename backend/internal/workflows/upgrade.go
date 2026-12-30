// ---
// relationships:
//   implements: menagerie
//   references: [template-service-api, workspace-api]
// ---

package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
)

// upgrading is one upgrade or change-answers job: it applies the version of the
// workspace's template that its command pins, which a change-answers keeps.
type upgrading struct {
	w        *Workflows
	runtime  Runtime
	name     string
	folder   string
	template template
	remote   backupOf
	// previous is the version last applied before the job.
	previous applied.State
	// reanswer asks every question again, with the recorded answers as
	// the defaults.
	reanswer bool
	// keeps is that the workspace keeps the version it has: only its answers change.
	keeps bool
}

// job names the job in its messages, and done what it does to the workspace.
func (u *upgrading) job() string {
	if u.keeps {
		return "change of answers"
	}
	return "upgrade"
}

func (u *upgrading) done() string {
	if u.keeps {
		return "changed"
	}
	return "upgraded"
}

func (u *upgrading) run(ctx context.Context, run *jobs.Run) error {
	tpl := u.template
	// A tag that moved after the request was checked is the template
	// service's template-stale-revision: the job names the recorded commit.
	from, approved, failure := u.forward(ctx, run, tpl)
	if failure != nil {
		return failure
	}
	if tpl.Version.Commit == "" && approved != "" {
		// No commit is recorded for the current version yet: the job pins
		// the one the descent check approved, so the template service
		// refuses a tag moved since.
		tpl.Version.Commit = approved
	}
	if u.keeps {
		fmt.Fprintf(run.Log(""), "changing the answers of template %s, version %s\n", tpl.ID, tpl.Version.Version)
	} else {
		fmt.Fprintf(run.Log(""), "upgrading from %s to template %s, version %s\n", from, tpl.ID, tpl.Version.Version)
	}
	target := tpl.ID + " " + tpl.Version.Version
	if err := run.Phase("backup-local-changes"); err != nil {
		return fmt.Errorf("%w; nothing was "+u.done(), err)
	}
	own := run.Own(u.folder)
	beforehand, message := "Back up local changes before upgrading to "+target, fmt.Sprintf("Upgrade workspace %s to %s", u.name, target)
	if u.keeps {
		beforehand, message = "Back up local changes before changing the answers of "+target, fmt.Sprintf("Change the answers of workspace %s, %s", u.name, target)
	}
	before, err := backup.CommitTracked(own, u.name, beforehand)
	if err != nil {
		return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("committing local changes failed: %w; nothing was "+u.done(), err)}
	}
	if before.Changed {
		fmt.Fprintf(run.Log(""), "committed local changes to tracked files as %s\n", before.Hash)
	} else {
		fmt.Fprintf(run.Log(""), "no local changes to tracked files; branch %s is at %s\n", u.name, before.Hash)
	}
	if err := run.Phase("backup"); err != nil {
		return fmt.Errorf("%w; nothing was "+u.done(), err)
	}
	if err := push(ctx, u.remote, u.folder, u.name, run); err != nil {
		return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("backing up the workspace before the "+u.job()+" failed: %w; nothing was "+u.done(), err)}
	}

	t := u.w.opts.Templates
	sel := u.w.selector(u.name, u.folder, tpl)
	if u.reanswer {
		fmt.Fprintln(run.Log(""), "asking every question again, with the recorded answers as the defaults")
	}
	reply, err := u.w.interview(ctx, run, interviewSteps{
		start: func(ctx context.Context) (*templates.Reply, error) { return t.StartUpgrade(ctx, sel, u.reanswer) },
		answer: func(ctx context.Context, session, submission json.RawMessage) (*templates.Reply, error) {
			return t.AnswerUpgrade(ctx, sel, session, submission)
		},
	})
	if err != nil {
		return err
	}

	if err := run.Phase("apply"); err != nil {
		return fmt.Errorf("%w; nothing was "+u.done(), err)
	}
	grant, err := u.w.grantHooks(ctx, run, u.folder, tpl, throwaway.TargetCandidate)
	if err != nil {
		return fmt.Errorf("%w; nothing was "+u.done(), err)
	}
	result, err := t.ApplyUpgrade(ctx, sel, reply.Session, grant.token())
	grant.revoke()
	if err != nil {
		return &jobs.Failure{Kind: grant.kind(KindUpgradeFailed), Err: fmt.Errorf("%s; files written before the failure remain in %s; the state before the "+u.job()+" is backed up as %s; recovery is manual", u.applyError(err), u.folder, before.Hash)}
	}
	if err := run.Here(); err != nil {
		return fmt.Errorf("%w; the "+u.job()+" was written at the path of the workspace folder %s meanwhile; the state before it is backed up as %s", err, u.folder, before.Hash)
	}
	if err := run.SetApply(result.Raw); err != nil {
		return err
	}
	reportApplied(run.Log(""), result)
	switch result.Outcome {
	case templates.AlreadyCurrent:
		fmt.Fprintln(run.Log(""), "the workspace is already current; nothing was written and the devcontainer was not rebuilt")
		return nil
	case templates.NeedsTrust, templates.Planned:
		return &jobs.Failure{Kind: KindNotApplied, Err: fmt.Errorf("the "+u.job()+" reported %s and wrote nothing; the workspace is unchanged", result.Outcome)}
	}

	if err := run.Phase("commit"); err != nil {
		return fmt.Errorf("%w; the "+u.job()+" was written and is not committed", err)
	}
	commit, err := backup.CommitUpgrade(own, u.name, output(result), message, run.Log("commit: "))
	if err != nil {
		return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("the "+u.job()+" was written, but committing it failed: %w; the devcontainer was not rebuilt", err)}
	}
	if commit.Changed {
		fmt.Fprintf(run.Log(""), "committed the "+u.job()+" as %s\n", commit.Hash)
	} else {
		fmt.Fprintln(run.Log(""), "the "+u.job()+" changed no tracked file")
	}

	if err := run.Phase("backup"); err != nil {
		return fmt.Errorf("%w; the "+u.job()+" was written and committed as %s, and is not backed up", err, commit.Hash)
	}
	if err := push(ctx, u.remote, u.folder, u.name, run); err != nil {
		return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("the "+u.job()+" was written and committed as %s, but its backup failed: %w; the devcontainer was not rebuilt", commit.Hash, err)}
	}

	if result.Outcome == templates.Conflicted {
		return &jobs.Failure{Kind: KindMergeConflicted, Err: fmt.Errorf("the "+u.job()+" is not complete: it wrote merge conflict markers into %s, which need manual resolution; the conflicted files are committed and backed up as %s, and the state before the "+u.job()+" as %s; the devcontainer was not rebuilt: resolve the conflicts, then rebuild", strings.Join(result.Conflicts, ", "), commit.Hash, before.Hash)}
	}
	if err := u.runtime.Rebuild(ctx, u.folder, run); err != nil {
		if started(err) {
			return agent.ContainerFailure(fmt.Errorf("the workspace was "+u.done()+" and backed up as %s: %w", commit.Hash, err))
		}
		return agent.ContainerFailure(fmt.Errorf("the workspace was "+u.done()+" and backed up as %s, but its devcontainer did not rebuild: %w", commit.Hash, err))
	}
	return nil
}

// forward checks that the upgrade moves the workspace forward, before
// anything is backed up or asked: a known applied version must be older
// than the template's current version; an unknown one, whose applied
// commit has no version tag, goes on only when the template service
// answers that the current version's commit descends from that commit. It
// says what the workspace is upgraded from, and the commit a descent check
// approved, if one ran. A change of answers stays at the version the workspace has.
func (u *upgrading) forward(ctx context.Context, run *jobs.Run, tpl template) (string, string, error) {
	previous := u.previous
	switch {
	case u.keeps:
		if tpl.Version.Version != previous.Version {
			return "", "", &jobs.Failure{Kind: KindTemplateRefused, Err: fmt.Errorf("the workspace has version %q, and its answers were to change for version %s; nothing was changed", previous.Version, tpl.Version.Version)}
		}
		return "version " + previous.Version, "", nil
	case previous.Version != "":
		if !applied.Newer(tpl.Version.Version, previous.Version) {
			return "", "", &jobs.Failure{Kind: KindTemplateRefused, Err: fmt.Errorf("the workspace already has version %s, and template %s's current version is %s; nothing was upgraded", previous.Version, tpl.ID, tpl.Version.Version)}
		}
		return "version " + previous.Version, "", nil
	case previous.Commit == "":
		return "", "", &jobs.Failure{Kind: KindTemplateRefused, Err: fmt.Errorf("neither the version nor the commit last applied to the workspace is known, so the upgrade cannot tell that version %s moves it forward; nothing was upgraded", tpl.Version.Version)}
	}
	fmt.Fprintf(run.Log(""), "the workspace's applied version is unknown; asking whether version %s's commit descends from its applied commit %q\n", tpl.Version.Version, previous.Commit)
	checked, err := u.w.opts.Templates.CheckSince(ctx, tpl.Address, tpl.Version.Tag, previous.Commit, templates.CredentialOf(tpl.Credential.App, tpl.Credential.Key))
	var unavailable *templates.UnavailableError
	switch {
	case errors.As(err, &unavailable):
		return "", "", &jobs.Failure{Kind: KindTemplateUnavailable, Err: fmt.Errorf("the template service could not say whether version %s descends from the applied commit %q: %w; nothing was upgraded", tpl.Version.Version, previous.Commit, err)}
	case err != nil:
		return "", "", &jobs.Failure{Kind: KindTemplateRefused, Err: fmt.Errorf("the template service refused to check version %s against the applied commit %q%s (%s); nothing was upgraded", tpl.Version.Version, previous.Commit, gitcreds.Phrase(tpl.Credential), refusalKind(err))}
	case tpl.Version.Commit != "" && checked.Commit != tpl.Version.Commit:
		return "", "", &jobs.Failure{Kind: KindTemplateRefused, Err: fmt.Errorf("version %s's tag is at commit %q, not the recorded %q; nothing was upgraded", tpl.Version.Version, checked.Commit, tpl.Version.Commit)}
	case !*checked.Descends:
		return "", "", &jobs.Failure{Kind: KindTemplateRefused, Err: fmt.Errorf("version %s's commit %q does not descend from the workspace's applied commit %q, so the upgrade would not move it forward; nothing was upgraded", tpl.Version.Version, checked.Commit, previous.Commit)}
	}
	return "commit " + previous.Commit, checked.Commit, nil
}

// refusalKind names a template service refusal by its kind alone.
func refusalKind(err error) string {
	var refused *templates.Error
	if errors.As(err, &refused) {
		return refused.Kind
	}
	return "no reply"
}

// applyError describes a failed apply.
func (u *upgrading) applyError(err error) string {
	var refusal *templates.Error
	if errors.As(err, &refusal) {
		msg := fmt.Sprintf("the "+u.job()+" failed (%s): %s", refusal.Kind, refusal.Message)
		if len(refusal.Paths) > 0 {
			msg += " [paths: " + strings.Join(refusal.Paths, ", ") + "]"
		}
		return msg
	}
	return "the " + u.job() + " failed: " + err.Error()
}
