// ---
// relationships:
//   implements: menagerie
//   references: [template-service-api, workspace-api, workspace-root]
// ---

package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/wyrd-company/menagerie/backend/internal/api"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
)

// creation is one create job of a registered template, whose current
// version and commit the job pins for its whole run.
type creation struct {
	w        *Workflows
	name     string
	folder   string
	template string
	// backups is the registered backup repository the workspace backs up to.
	backups  string
	policies []string
}

func (c *creation) run(ctx context.Context, run *jobs.Run) (runErr error) {
	// The workspace's data, marked as being created, keeps the name from
	// another create and from discovery while the interview waits. A create
	// that ends before it made the folder removes it, also when the job's
	// context has ended.
	if _, err := os.Lstat(c.folder); !errors.Is(err, os.ErrNotExist) {
		return &jobs.Failure{Kind: KindWorkspaceExists, Err: fmt.Errorf("workspace %s was created before the job started; nothing was written", c.name)}
	}
	tpl, err := c.w.opts.Data.Template(ctx, c.template)
	if errors.Is(err, store.ErrNoTemplate) {
		return &jobs.Failure{Kind: KindTemplateRefused, Err: fmt.Errorf("template %s is no longer registered; nothing was written", c.template)}
	}
	if err != nil {
		return err
	}
	backups, err := c.w.opts.Data.BackupRepository(ctx, c.backups)
	if errors.Is(err, store.ErrNoBackupRepository) {
		return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("backup repository %s is no longer registered; nothing was written", c.backups)}
	}
	if err != nil {
		return err
	}
	if err := c.w.opts.Data.BeginCreateFrom(ctx, c.name, tpl.ID, backups.ID); err != nil {
		if errors.Is(err, store.ErrNoBackupRepository) {
			return &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("backup repository %s was removed as the create began; nothing was written", c.backups)}
		}
		if errors.Is(err, store.ErrExists) {
			return &jobs.Failure{Kind: KindWorkspaceExists, Err: fmt.Errorf("workspace %s already exists in Menagerie's data; nothing was written", c.name)}
		}
		return err
	}
	made := false
	defer func() {
		if made {
			return
		}
		if err := c.w.opts.Data.AbandonCreate(context.WithoutCancel(ctx), c.name); err != nil {
			fmt.Fprintf(run.Log(""), "removing the data of the create that ended failed: %v; the next start removes it\n", err)
			if errors.Is(runErr, jobs.ErrEnded) {
				runErr = fmt.Errorf("release the workspace name: %w", err)
			}
		}
	}()

	allowed := []string{}
	if c.w.opts.Policies != nil {
		_, policies, err := c.w.opts.Policies.Policies(ctx)
		if err != nil {
			return err
		}
		for _, p := range policies {
			allowed = append(allowed, p.Name)
		}
	}
	if err := c.w.opts.Data.SetCreateSelection(ctx, c.name, c.policies, allowed); err != nil {
		return err
	}

	fmt.Fprintf(run.Log(""), "creating from template %s, version %s, backing up to %s (%s)\n", tpl.ID, tpl.CurrentVersion, backups.Name, backups.ID)
	t := c.w.opts.Templates
	sel := c.w.selector(c.name, c.folder, tpl)
	reply, err := c.w.interview(ctx, run, interviewSteps{
		start: func(ctx context.Context) (*templates.Reply, error) { return t.StartInterview(ctx, sel) },
		answer: func(ctx context.Context, session, submission json.RawMessage) (*templates.Reply, error) {
			return t.AnswerInterview(ctx, sel, session, submission)
		},
	})
	if err != nil {
		return err
	}

	run.Phase("initialize-repository")
	if err := os.Mkdir(c.folder, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return &jobs.Failure{Kind: KindWorkspaceExists, Err: fmt.Errorf("workspace %s was created while the interview ran; nothing was written", c.name)}
		}
		return fmt.Errorf("create workspace folder: %w", err)
	}
	made = true
	if err := c.w.opts.Data.Created(ctx, c.name); err != nil {
		return fmt.Errorf("%w; %s", err, c.recovery("holds nothing yet"))
	}
	if err := backup.Init(c.folder, c.name); err != nil {
		return fmt.Errorf("%w; %s", err, c.recovery("holds what the repository initialization left"))
	}
	if err := backup.MarkCreate(c.folder); err != nil {
		return fmt.Errorf("%w; %s", err, c.recovery("holds only the initialized repository"))
	}

	run.Phase("generate")
	grant, err := c.w.grantHooks(ctx, run, c.folder, c.template, throwaway.TargetFolder)
	if err != nil {
		return fmt.Errorf("%w; %s", err, c.recovery("holds only the initialized repository"))
	}
	applied, err := t.Generate(ctx, sel, reply.Session, grant.token())
	grant.revoke()
	if err != nil {
		return &jobs.Failure{Kind: grant.kind(KindGenerationFailed), Err: fmt.Errorf("%s; %s", generationError(err), c.recovery("holds the files written before the failure and no applied record"))}
	}
	if err := run.SetApply(applied.Raw); err != nil {
		return err
	}
	reportApplied(run.Log(""), applied)
	if applied.Outcome != templates.Written {
		return &jobs.Failure{Kind: KindNotApplied, Err: fmt.Errorf("generation reported %s and wrote nothing; %s", applied.Outcome, c.recovery("holds only the initialized repository"))}
	}
	c.w.recordApplied(ctx, run, c.name, c.folder, tpl)

	saving := &saving{w: c.w, name: c.name, folder: c.folder,
		output:  output(applied),
		message: fmt.Sprintf("Create workspace %s from %s %s", c.name, tpl.ID, tpl.CurrentVersion),
	}
	return saving.finish(ctx, run, "nothing was committed or started; the workspace folder "+c.folder+" holds the generated files; start the workspace when this is fixed, or inspect the folder and remove it before creating workspace "+c.name+" again")
}

// saving finishes a create: the provisioning steps, its first commit and
// backup, and the start. A start of a workspace whose create failed after
// generation runs it too.
type saving struct {
	w       *Workflows
	name    string
	folder  string
	output  backup.Output
	message string
	// commit is the first commit, once its backup landed.
	commit *plumbing.Hash
	// failure is why the save failed.
	failure error
}

// finish returns the job's error. before names what stands when the job fails
// ahead of the commit.
func (s *saving) finish(ctx context.Context, run *jobs.Run, before string) error {
	err := s.w.opts.Runtime.Create(ctx, s.folder, run, func(ctx context.Context) error { return s.save(ctx, run) })
	switch {
	case err == nil:
		return nil
	case s.failure != nil:
		return s.failure
	case started(err):
		return api.ContainerFailure(err)
	case s.commit == nil:
		return api.ContainerFailure(fmt.Errorf("%w; %s", err, before))
	}
	return api.ContainerFailure(fmt.Errorf("the workspace was generated and backed up as %s, but its devcontainer did not start: %w", *s.commit, err))
}

// started says that the devcontainer did start and a step after it failed.
func started(err error) bool {
	var after *provisioning.AfterStartError
	return errors.As(err, &after)
}

// save commits the workspace as the root of its branch and backs it up.
func (s *saving) save(ctx context.Context, run *jobs.Run) error {
	commit, err := s.rootCommit(run)
	if err != nil {
		s.failure = &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("the workspace was generated with its applied record, but committing it failed: %w; the workspace was not started; the workspace folder %s holds the generated files; start the workspace when this is fixed, or inspect the folder and remove it before creating workspace %s again", err, s.folder, s.name)}
		return s.failure
	}
	run.Phase("backup")
	if err := push(ctx, s.w.opts.Remotes, s.folder, s.name, run); err != nil {
		s.failure = &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("the workspace was generated and committed as %s, but its backup failed: %w; the workspace was not started; start it with the start operation, which backs it up first", commit, err)}
		return s.failure
	}
	s.commit = &commit
	return nil
}

// rootCommit makes the workspace's root commit, or finds the one an earlier
// attempt made.
func (s *saving) rootCommit(run *jobs.Run) (plumbing.Hash, error) {
	if err := backup.MarkCreate(s.folder); err != nil {
		return plumbing.ZeroHash, err
	}
	made, err := backup.CreateCommit(s.folder, s.name)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if !made.IsZero() {
		fmt.Fprintf(run.Log(""), "branch %s is already committed, at %s\n", s.name, made)
		return made, nil
	}
	run.Phase("commit")
	commit, err := backup.CommitRoot(s.folder, s.name, s.output, s.message, run.Log("commit: "))
	if err != nil {
		return plumbing.ZeroHash, err
	}
	fmt.Fprintf(run.Log(""), "committed %s as the root of branch %s\n", commit.Hash, s.name)
	return commit.Hash, backup.RecordCreateCommit(s.folder, commit.Hash)
}

// recovery is the manual recovery guidance of a create that failed before its
// applied record. A second create of the same workspace is refused while the
// folder exists, so it does not name a retry.
func (c *creation) recovery(state string) string {
	return fmt.Sprintf("the workspace folder %s %s; recovery is manual: inspect the folder, then remove it before creating workspace %s again", c.folder, state, c.name)
}

// generationError describes a failed generation, naming the paths the
// template service refused.
func generationError(err error) string {
	var refusal *templates.Error
	if errors.As(err, &refusal) {
		msg := fmt.Sprintf("generation failed (%s): %s", refusal.Kind, refusal.Message)
		if len(refusal.Paths) > 0 {
			msg += " [paths: " + strings.Join(refusal.Paths, ", ") + "]"
		}
		return msg
	}
	return "generation failed: " + err.Error()
}

// output names an apply's written files and applied record for staging.
func output(applied *templates.Applied) backup.Output {
	out := backup.Output{Record: *applied.RecordPath}
	for _, f := range applied.Files {
		out.Reported = append(out.Reported, f.Path)
	}
	return out
}

// reportApplied logs an apply's files, hooks and messages.
func reportApplied(log io.Writer, applied *templates.Applied) {
	fmt.Fprintf(log, "template outcome: %s\n", applied.Outcome)
	for _, f := range applied.Files {
		fmt.Fprintf(log, "%s %s\n", f.Action, f.Path)
	}
	for _, h := range applied.Hooks {
		id, code := "(unnamed)", "none"
		if h.ID != nil {
			id = *h.ID
		}
		if h.ExitCode != nil {
			code = fmt.Sprint(*h.ExitCode)
		}
		fmt.Fprintf(log, "hook %s exit %s success %t\n", id, code, h.Success)
	}
	for _, m := range applied.Messages {
		fmt.Fprintf(log, "template: %s\n", m)
	}
}

// remote is the workspace's backup repository. A workspace with none is
// named in the job's console, as a failure that names no cause would not.
func remote(ctx context.Context, remotes Remotes, name string, run *jobs.Run) (*backup.Remote, error) {
	r, err := remotes.For(ctx, name)
	if err != nil {
		fmt.Fprintf(run.Log(""), "%v\n", err)
	}
	return r, err
}

// push backs up the workspace branch and logs whether it changed.
func push(ctx context.Context, remotes Remotes, folder, name string, run *jobs.Run) error {
	r, err := remote(ctx, remotes, name, run)
	if err != nil {
		return err
	}
	pushed, err := r.Push(ctx, folder, name, run.Log("backup: "))
	if err != nil {
		return err
	}
	if pushed {
		fmt.Fprintf(run.Log(""), "pushed branch %s to the workspace repository\n", name)
	} else {
		fmt.Fprintf(run.Log(""), "branch %s in the workspace repository is already up to date\n", name)
	}
	return nil
}
