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

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
)

// creation is one create job, of the template version its command pins for its
// whole run. The controller has the workspace's data already, marked as being
// created: it keeps the name from another create and from discovery until this ends.
type creation struct {
	w          *Workflows
	name       string
	folder     string
	template   template
	remote     backupOf
	assignment agentprotocol.Assignment
}

func (c *creation) run(ctx context.Context, run *jobs.Run) error {
	tpl := c.template
	backupsTo := "no backup repository"
	if b := c.assignment.BackupRepository; b != nil {
		backupsTo = fmt.Sprintf("%s (%s)", b.Name, b.ID)
	}
	fmt.Fprintf(run.Log(""), "creating from template %s, version %s, backing up to %s\n", tpl.ID, tpl.Version.Version, backupsTo)
	t := c.w.opts.Templates
	sel := c.w.selector(c.name, c.folder, tpl)
	reply, err := c.w.interview(ctx, run, interviewSteps{
		start: func(ctx context.Context) (*templates.Reply, error) { return t.StartInterview(ctx, sel) },
		answer: func(ctx context.Context, session, submission json.RawMessage) (*templates.Reply, error) {
			return t.AnswerInterview(ctx, sel, session, submission)
		},
	})
	if err == nil {
		if err = run.Phase("initialize-repository"); err == nil {
			err = run.Make(ctx, c.assignment.WorkspaceID)
		}
		if err != nil {
			err = fmt.Errorf("the workspace folder was not made, and nothing was written: %w", err)
		}
	}
	if errors.Is(err, os.ErrExist) {
		return &jobs.Failure{Kind: KindWorkspaceExists, Err: fmt.Errorf("workspace %s was created while the interview ran; nothing was written", c.name)}
	}
	if err != nil {
		return err
	}
	own := run.Own(c.folder)
	if err := backup.Init(own, c.name); err != nil {
		return fmt.Errorf("%w; %s", err, c.recovery("holds what the repository initialization left"))
	}
	if err := backup.MarkCreate(own); err != nil {
		return fmt.Errorf("%w; %s", err, c.recovery("holds only the initialized repository"))
	}

	if err := run.Phase("generate"); err != nil {
		return fmt.Errorf("%w; %s", err, c.recovery("holds only the initialized repository"))
	}
	grant, err := c.w.grantHooks(ctx, run, c.folder, tpl, throwaway.TargetFolder)
	if err != nil {
		return fmt.Errorf("%w; %s", err, c.recovery("holds only the initialized repository"))
	}
	applied, err := t.Generate(ctx, sel, reply.Session, grant.token())
	grant.revoke()
	if err != nil {
		return &jobs.Failure{Kind: grant.kind(KindGenerationFailed), Err: fmt.Errorf("%s; %s", generationError(err), c.recovery("holds the files written before the failure and no applied record"))}
	}
	if err := run.Here(); err != nil {
		return fmt.Errorf("%w; the template was generated at the path of the workspace folder %s meanwhile", err, c.folder)
	}
	if err := run.SetApply(applied.Raw); err != nil {
		return err
	}
	reportApplied(run.Log(""), applied)
	if applied.Outcome != templates.Written {
		return &jobs.Failure{Kind: KindNotApplied, Err: fmt.Errorf("generation reported %s and wrote nothing; %s", applied.Outcome, c.recovery("holds only the initialized repository"))}
	}

	saving := &saving{runtime: c.w.opts.Runtime(c.assignment), name: c.name, folder: c.folder, remote: c.remote,
		output:  output(applied),
		message: fmt.Sprintf("Create workspace %s from %s %s", c.name, tpl.ID, tpl.Version.Version),
	}
	return saving.finish(ctx, run, "nothing was committed or started; the workspace folder "+c.folder+" holds the generated files; start the workspace when this is fixed, or inspect the folder and remove it before creating workspace "+c.name+" again")
}

// saving finishes a create: the provisioning steps, its first commit and
// backup, and the start. A start of a workspace whose create failed after
// generation runs it too.
type saving struct {
	runtime Runtime
	name    string
	folder  string
	remote  backupOf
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
	err := s.runtime.Create(ctx, s.folder, run, func(ctx context.Context) error { return s.save(ctx, run) })
	switch {
	case err == nil:
		return nil
	case s.failure != nil:
		return s.failure
	case started(err):
		return agent.ContainerFailure(err)
	case s.commit == nil:
		return agent.ContainerFailure(fmt.Errorf("%w; %s", err, before))
	}
	return agent.ContainerFailure(fmt.Errorf("the workspace was generated and backed up as %s, but its devcontainer did not start: %w", *s.commit, err))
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
	err = run.Phase("backup")
	if err == nil {
		err = push(ctx, s.remote, s.folder, s.name, run)
	}
	if err != nil {
		s.failure = &jobs.Failure{Kind: KindBackupFailed, Err: fmt.Errorf("the workspace was generated and committed as %s, but its backup failed: %w; the workspace was not started; start it with the start operation, which backs it up first", commit, err)}
		return s.failure
	}
	s.commit = &commit
	return nil
}

// rootCommit makes the workspace's root commit, or finds the one an earlier
// attempt made.
func (s *saving) rootCommit(run *jobs.Run) (plumbing.Hash, error) {
	if err := run.Here(); err != nil {
		return plumbing.ZeroHash, err
	}
	own := run.Own(s.folder)
	if err := backup.MarkCreate(own); err != nil {
		return plumbing.ZeroHash, err
	}
	made, err := backup.CreateCommit(own, s.name)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if !made.IsZero() {
		fmt.Fprintf(run.Log(""), "branch %s is already committed, at %s\n", s.name, made)
		return made, nil
	}
	if err := run.Phase("commit"); err != nil {
		return plumbing.ZeroHash, err
	}
	commit, err := backup.CommitRoot(own, s.name, s.output, s.message, run.Log("commit: "))
	if err != nil {
		return plumbing.ZeroHash, err
	}
	fmt.Fprintf(run.Log(""), "committed %s as the root of branch %s\n", commit.Hash, s.name)
	return commit.Hash, backup.RecordCreateCommit(own, commit.Hash)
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
func (b backupOf) remote(run *jobs.Run) (*backup.Remote, error) {
	r, err := b()
	if err != nil {
		fmt.Fprintf(run.Log(""), "%v\n", err)
	}
	return r, err
}

// push backs up the workspace branch and logs whether it changed.
func push(ctx context.Context, to backupOf, folder, name string, run *jobs.Run) error {
	r, err := to.remote(run)
	if err != nil {
		return err
	}
	pushed, err := r.Push(ctx, run.Own(folder), name, run.Log("backup: "))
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
