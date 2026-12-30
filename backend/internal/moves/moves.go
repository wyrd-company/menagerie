// ---
// relationships:
//   implements: [workspace-moves, agent-protocol]
//   references: [moved-workspace-runs-on-two-hosts, controller-and-agents]
// ---

// Package moves is a host's part in moving a workspace to another one: what it says of a move
// before one begins, and the steps that the controller sends. Each step is a job of the workspace,
// which the move names by its ID, and each can be sent again: it finds what the one before it did.
//
// # Where a workspace may run
//
// At no time do both hosts run a container of the workspace. Each side makes sure of its part by
// what its own data say, whatever the controller sends:
//
//   - The source records that it holds the workspace before it stops anything, and lets go of it
//     only by a release, for which its assignments must no longer have the workspace, or by an
//     undo, for which they must still have it. While it holds it no other job of the workspace begins, and its containers have no
//     restart policy, so Docker starts none by itself.
//   - The source copies only what it holds and what nothing runs in.
//   - The destination starts only a folder that is its copy of this move, once that is whole. Its containers have no
//     restart policy until the release, for which an assignment must have made the copy the
//     workspace. An undo is refused from then on.
//   - Once a move has ended on a host, by a release or an undo, no late step of it does anything.
package moves

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Job error kinds of the steps, beside those of a start and of a backup.
const (
	KindBackupFailed = "backup-failed"
	KindBuildFailed  = "move-build-failed"
	KindCopyFailed   = "move-copy-failed"
	KindInUse        = "workspace-in-use"
)

// Runtime is what the steps use of the devcontainer runtime. *devcontainer.Runtime satisfies it.
type Runtime interface {
	Containers(ctx context.Context, folder string, p devcontainer.Progress) ([]devcontainer.Container, error)
	SetRestart(ctx context.Context, containers []devcontainer.Container, never bool) error
	StartContainers(ctx context.Context, containers []devcontainer.Container, p devcontainer.Progress) (all bool, err error)
	RemoveContainers(ctx context.Context, folder string, p devcontainer.Progress) error
	Stop(ctx context.Context, folder string, p devcontainer.Progress) error
	Status(ctx context.Context, folder string) (devcontainer.Status, error)
	BuildImage(ctx context.Context, folder string, p devcontainer.Progress) error
	Needs(ctx context.Context, folder string, p devcontainer.Progress) (devcontainer.Needs, error)
	Missing(ctx context.Context, sources, networks []string, p devcontainer.Progress) (noSources, noNetworks []string, err error)
	ContainerHolder(ctx context.Context, name string) (folder string, found bool, err error)
	FolderUsers(ctx context.Context, folder string, p devcontainer.Progress) ([]devcontainer.Other, error)
	VolumeUsers(ctx context.Context, folder, name string, p devcontainer.Progress) ([]devcontainer.Other, error)
	Volume(ctx context.Context, name string) (*devcontainer.Volume, error)
	MakeVolume(ctx context.Context, name, workspace string) error
}

// Steps starts a workspace with what it is provisioned with. *provisioning.Steps satisfies it.
type Steps interface {
	Start(ctx context.Context, folder string, p devcontainer.Progress) error
	StartMoved(ctx context.Context, folder string, p devcontainer.Progress, created func(context.Context) error) error
	LetGo(ctx context.Context, folder string, p devcontainer.Progress) error
	Lacks(ctx context.Context, choices agentprotocol.CredentialsResult) ([]agentprotocol.Error, error)
}

// Remotes reaches a backup repository. *backups.Repositories satisfies it.
type Remotes interface {
	Remote(repo agentprotocol.BackupRepository) *backup.Remote
}

// Options compose the steps.
type Options struct {
	Root    *workspace.Root
	Data    *agentstore.Store
	Runtime Runtime
	// Steps are those of a job, which works from the assignment of its command.
	Steps       func(agentprotocol.Assignment) Steps
	Remotes     Remotes
	Credentials gitcreds.ChoiceSource
	// Containers and Image run menagerie-copy.
	Containers throwaway.Containers
	Image      func(ctx context.Context) (string, error)
	// OpenCopy opens this host's side of a copy at the controller.
	OpenCopy func(ctx context.Context, id string) (agentsession.Stream, error)
}

// Moves are a host's steps.
type Moves struct{ opts Options }

// New returns the steps of a host, and removes the folders that an earlier process left of its own.
func New(opts Options) *Moves {
	if left, err := filepath.Glob(filepath.Join(opts.Root.Path(), scratchPrefix+"*")); err == nil {
		for _, folder := range left {
			_ = os.RemoveAll(folder)
		}
	}
	return &Moves{opts: opts}
}

// scratchPrefix begins the name of each folder that a step makes beside the workspaces. The dot
// keeps it from being one.
const scratchPrefix = ".menagerie-move-"

// scratch makes a folder in the workspace root, where Docker has it at the same path.
func (m *Moves) scratch(use, id string) (folder string, remove func(), err error) {
	folder = filepath.Join(m.opts.Root.Path(), scratchPrefix+use+"-"+id[:min(len(id), 12)])
	if err := os.RemoveAll(folder); err != nil {
		return "", nil, err
	}
	if err := os.Mkdir(folder, 0o700); err != nil {
		return "", nil, err
	}
	return folder, func() { _ = os.RemoveAll(folder) }, nil
}

// Operations are the steps by their names.
func (m *Moves) Operations() agent.Operations {
	return agent.Operations{
		agentprotocol.OperationMoveBuild:   m.step(sides{m.backUp, m.build}),
		agentprotocol.OperationMoveStop:    m.step(sides{source: m.stop}),
		agentprotocol.OperationMoveCopy:    m.copies,
		agentprotocol.OperationMoveStart:   m.step(sides{destination: m.start}),
		agentprotocol.OperationMoveRelease: m.step(sides{m.leave, m.settle}),
		agentprotocol.OperationMoveUndo:    m.step(sides{m.resume, m.remove}),
	}
}

// job is one step.
type job struct {
	*jobs.Run
	move       string
	name       string
	folder     string
	assignment agentprotocol.Assignment
	with       agentprotocol.MoveParameters
}

type sides struct {
	source, destination func(context.Context, *job) error
}

func (m *Moves) step(of sides) agent.Operation {
	return func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
		with, ok := command.Parameters.(agentprotocol.MoveParameters)
		if !ok {
			return nil, fmt.Errorf("a %s with parameters of another operation", command.Operation)
		}
		do := of.source
		if with.Side == agentprotocol.SideDestination {
			do = of.destination
		}
		if do == nil {
			return nil, fmt.Errorf("the %s of a move has no step %s", with.Side, command.Operation)
		}
		j, err := m.job(command, with)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, run *jobs.Run) error {
			j.Run = run
			return ends(ctx, do(ctx, &j))
		}, nil
	}
}

// ends has the kind of a step that failed, which is agent-restarted when this process ends.
func ends(ctx context.Context, err error) error {
	if err != nil && context.Cause(ctx) == context.Canceled {
		// Whoever stops one job, or its time limit, gives another cause.
		return &jobs.Failure{Kind: agentprotocol.KindAgentRestarted, Err: fmt.Errorf("the agent stopped during this step: %w", err)}
	}
	return agent.ContainerFailure(err)
}

func (m *Moves) job(command agentprotocol.StartJob, with agentprotocol.MoveParameters) (job, error) {
	if command.MoveID == "" {
		return job{}, fmt.Errorf("a %s that names no move", command.Operation)
	}
	folder, err := m.opts.Root.FolderPath(command.Assignment.Workspace)
	if err != nil {
		return job{}, &agentprotocol.Error{Kind: agent.KindInvalidWorkspaceName, Message: err.Error()}
	}
	return job{move: command.MoveID, name: command.Assignment.Workspace, folder: folder, assignment: command.Assignment, with: with}, nil
}

func (j *job) log(format string, args ...any) { fmt.Fprintf(j.Log(""), format+"\n", args...) }

func fails(kind, format string, args ...any) error {
	return &jobs.Failure{Kind: kind, Err: fmt.Errorf(format, args...)}
}

// backUp commits and backs up what Git tracks of the workspace, while it runs.
func (m *Moves) backUp(ctx context.Context, j *job) error {
	if err := j.Phase("commit"); err != nil {
		return err
	}
	// A push replaces the branch, so only the host whose workspace it is makes one.
	if err := errors.Join(m.opts.Data.MoveEnded(ctx, j.move), m.opts.Data.Moving(ctx, j.name)); err != nil {
		return err
	}
	if is, err := m.assigned(ctx, j.name); err != nil {
		return err
	} else if !is {
		return fails(agent.KindWorkspaceMoving, "the workspace %s is not this host's", j.name)
	}
	if j.assignment.BackupRepository == nil {
		return fails(KindBackupFailed, "the workspace has no backup repository")
	}
	own := j.Own(j.folder)
	if pending, err := backup.CreatePending(own, j.name); err != nil {
		return fails(KindBackupFailed, "reading the workspace's repository failed: %w", err)
	} else if pending {
		return fails(KindBackupFailed, "the workspace's create has not finished; start the workspace to finish it, then move it")
	}
	commit, err := backup.CommitTracked(own, j.name, "Back up workspace "+j.name+" before it moves to another host")
	if err != nil {
		return fails(KindBackupFailed, "committing the workspace's changes failed: %w", err)
	}
	if commit.Changed {
		j.log("committed local changes to tracked files as %s", commit.Hash)
	} else {
		j.log("no local changes to tracked files; branch %s is at %s", j.name, commit.Hash)
	}
	if err := j.Phase("backup"); err != nil {
		return err
	}
	if _, err := m.opts.Remotes.Remote(*j.assignment.BackupRepository).Push(ctx, own, j.name, j.Log("backup: ")); err != nil {
		return fails(KindBackupFailed, "backing up the workspace failed: %w", err)
	}
	return nil
}

// build builds the image of the workspace's backup branch in a folder of its own, and leaves only
// what Docker cached of it.
func (m *Moves) build(ctx context.Context, j *job) error {
	if err := j.Phase("fetch"); err != nil {
		return err
	}
	if err := m.opts.Data.MoveEnded(ctx, j.move); err != nil {
		return err
	}
	if j.assignment.BackupRepository == nil {
		return fails(KindBackupFailed, "the workspace has no backup repository")
	}
	folder, remove, err := m.scratch("build", j.move)
	if err != nil {
		return err
	}
	defer remove()
	commit, err := m.opts.Remotes.Remote(*j.assignment.BackupRepository).Restore(ctx, folder, j.name, j.Log("fetch: "))
	if err != nil {
		return fails(KindBackupFailed, "fetching the workspace's backup branch failed: %w", err)
	}
	j.log("building the image of %s at %s, to know that it can be built here", j.name, commit)
	if err := m.opts.Runtime.BuildImage(ctx, folder, j); err != nil {
		known := agent.ContainerFailure(err)
		if errors.As(known, new(*jobs.Failure)) {
			return known
		}
		return fails(KindBuildFailed, "the image cannot be built on this host: %w", err)
	}
	return nil
}

// holds is what this host recorded of its containers for the move, and fails when it takes part in
// none or in another one.
func (m *Moves) holds(ctx context.Context, j *job, side string) ([]devcontainer.Container, error) {
	move, err := m.opts.Data.Move(ctx, j.name)
	if err != nil {
		return nil, err
	}
	if move == nil || move.ID != j.move || move.Side != side {
		return nil, fails(agent.KindWorkspaceMoving, "this host is not the %s of this move of workspace %s", side, j.name)
	}
	var out []devcontainer.Container
	return out, json.Unmarshal(move.Containers, &out)
}

// stop holds the workspace, and stops it.
func (m *Moves) stop(ctx context.Context, j *job) error {
	if err := j.Phase("stop"); err != nil {
		return err
	}
	if move, err := m.opts.Data.Move(ctx, j.name); err != nil {
		return err
	} else if move == nil {
		if _, err := os.Lstat(j.Own(j.folder)); err != nil {
			return fmt.Errorf("read the workspace folder: %w", err)
		}
		containers, err := m.opts.Runtime.Containers(ctx, j.folder, j)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(containers)
		if err != nil {
			return err
		}
		if err := m.opts.Data.Hold(ctx, j.name, agentstore.Move{ID: j.move, Side: agentprotocol.SideSource, Containers: raw}); err != nil {
			return err
		}
	}
	containers, err := m.holds(ctx, j, agentprotocol.SideSource)
	if err != nil {
		return err
	}
	if err := m.opts.Runtime.SetRestart(ctx, containers, true); err != nil {
		return err
	}
	if err := m.opts.Runtime.Stop(ctx, j.folder, j); err != nil {
		return err
	}
	return m.stopped(ctx, j)
}

// stopped fails while a container of the workspace runs here.
func (m *Moves) stopped(ctx context.Context, j *job) error {
	containers, err := m.opts.Runtime.Containers(ctx, j.folder, j)
	if err != nil {
		return err
	}
	for _, c := range containers {
		if c.Running {
			return fails(KindInUse, "container %s of the workspace runs, and it has to be stopped for the move", c.Name)
		}
	}
	return nil
}

// start starts the workspace from its copy. One that began before is begun anew.
func (m *Moves) start(ctx context.Context, j *job) error {
	if err := j.Phase("remove-container"); err != nil {
		return err
	}
	if err := m.isCopy(ctx, j); err != nil {
		return err
	}
	if c, err := m.opts.Data.Copy(ctx, j.name); err != nil {
		return err
	} else if c == nil || !slices.Contains(c.Whole, "") || slices.ContainsFunc(j.with.Volumes, func(v string) bool { return !slices.Contains(c.Whole, v) }) {
		return fails(KindCopyFailed, "the copy of workspace %s on this host is not whole, so it is not started", j.name)
	}
	if err := m.opts.Data.Hold(ctx, j.name, agentstore.Move{ID: j.move, Side: agentprotocol.SideDestination, Containers: json.RawMessage(`[]`)}); err != nil {
		return err
	}
	if _, err := m.holds(ctx, j, agentprotocol.SideDestination); err != nil {
		return err
	}
	if err := m.opts.Runtime.RemoveContainers(ctx, j.folder, j); err != nil {
		return err
	}
	if err := m.opts.Data.Containers(ctx, j.name, j.move, json.RawMessage(`[]`)); err != nil {
		return err
	}
	hold := func(ctx context.Context) error { return m.hold(ctx, j) }
	if err := m.opts.Steps(j.assignment).StartMoved(ctx, j.folder, j, hold); err != nil {
		return err
	}
	// A service that Compose made only as the others started is held too.
	if err := hold(ctx); err != nil {
		return err
	}
	if !j.with.Stopped {
		return nil
	}
	j.log("the workspace was stopped when the move began, so it is stopped again")
	return m.opts.Runtime.Stop(ctx, j.folder, j)
}

// isCopy fails unless the workspace's folder is the copy that this move made.
func (m *Moves) isCopy(ctx context.Context, j *job) error {
	if err := m.opts.Data.MoveEnded(ctx, j.move); err != nil {
		return err
	}
	c, err := m.opts.Data.Copy(ctx, j.name)
	if err != nil {
		return err
	}
	if c == nil || c.State != agentprotocol.CopyIncomplete || c.MoveID != j.move {
		return fails(agent.KindWorkspaceMoving, "the folder %s of this host is not the copy of this move", j.name)
	}
	return nil
}

// hold keeps Docker from starting by itself what this move made here, and records each container
// as it was before.
func (m *Moves) hold(ctx context.Context, j *job) error {
	had, err := m.holds(ctx, j, agentprotocol.SideDestination)
	if err != nil {
		return err
	}
	now, err := m.opts.Runtime.Containers(ctx, j.folder, j)
	if err != nil {
		return err
	}
	var found []devcontainer.Container
	for _, c := range now {
		if !slices.ContainsFunc(had, func(h devcontainer.Container) bool { return h.ID == c.ID }) {
			found = append(found, c)
		}
	}
	raw, err := json.Marshal(append(had, found...))
	if err != nil {
		return err
	}
	if err := m.opts.Data.Containers(ctx, j.name, j.move, raw); err != nil {
		return err
	}
	return m.opts.Runtime.SetRestart(ctx, found, true)
}

// settle ends the move on the destination, whose workspace it is by now.
func (m *Moves) settle(ctx context.Context, j *job) error {
	if err := j.Phase("settle"); err != nil {
		return err
	}
	if move, err := m.opts.Data.Move(ctx, j.name); err != nil {
		return err
	} else if move == nil {
		return m.ended(ctx, j, agentstore.MoveSettled)
	}
	containers, err := m.holds(ctx, j, agentprotocol.SideDestination)
	if err != nil {
		return err
	}
	if is, err := m.assigned(ctx, j.name); err != nil {
		return err
	} else if !is {
		return fails(agent.KindWorkspaceMoving, "the workspace is not assigned to this host yet")
	}
	if err := m.opts.Runtime.SetRestart(ctx, containers, false); err != nil {
		return err
	}
	status, err := m.opts.Runtime.Status(ctx, j.folder)
	if err != nil {
		return err
	}
	if !j.with.Stopped && status.State != devcontainer.StateRunning {
		j.log("the workspace stopped since it was started here; starting it")
		if err := m.opts.Steps(j.assignment).Start(ctx, j.folder, j); err != nil {
			return err
		}
	}
	return m.opts.Data.Release(ctx, j.name, j.move, agentstore.MoveSettled)
}

// ended is nil for a move that has ended here in this way, so that the step that is sent again is
// done, and an error for any other of which this host has nothing.
func (m *Moves) ended(ctx context.Context, j *job, how string) error {
	is, err := m.opts.Data.HowMoveEnded(ctx, j.move)
	if err != nil {
		return err
	}
	if is != how {
		return fails(agent.KindWorkspaceMoving, "this host has no part of this move of workspace %s that this step could end", j.name)
	}
	return nil
}

// assigned says that the controller has given this host the workspace.
func (m *Moves) assigned(ctx context.Context, name string) (is bool, err error) {
	err = m.opts.Data.Update(ctx, func(tx *agentstore.Tx) error { is, err = tx.IsAssigned(name); return err })
	return is, err
}

// leave ends the move on the source, whose workspace it is no more, and keeps the folder and the
// volumes.
func (m *Moves) leave(ctx context.Context, j *job) error {
	if err := j.Phase("unbind"); err != nil {
		return err
	}
	if move, err := m.opts.Data.Move(ctx, j.name); err != nil {
		return err
	} else if move == nil {
		return m.ended(ctx, j, agentstore.MoveLeft)
	}
	if _, err := m.holds(ctx, j, agentprotocol.SideSource); err != nil {
		return err
	}
	if is, err := m.assigned(ctx, j.name); err != nil {
		return err
	} else if is {
		return fails(agent.KindWorkspaceMoving, "the workspace is still assigned to this host")
	}
	// Those that were not copied stay too, and a containers' own are known only as long as it is there.
	volumes := slices.Clone(j.with.Volumes)
	if _, own, _, err := m.volumes(ctx, j.folder, j); err != nil {
		j.log("which volumes the workspace has beside those that were copied cannot be read: %s", err)
	} else {
		for _, v := range own {
			volumes = append(volumes, v.Name)
		}
	}
	if err := m.opts.Steps(j.assignment).LetGo(ctx, j.folder, j); err != nil {
		return err
	}
	made := map[string]string{}
	for _, name := range volumes {
		if volume, err := m.opts.Runtime.Volume(ctx, name); err != nil {
			return err
		} else if volume != nil {
			made[name] = volume.Made
		}
	}
	if err := m.opts.Data.Leave(ctx, j.name, agentstore.Copy{MoveID: j.move, Made: made, Copy: agentprotocol.Copy{State: agentprotocol.CopyOld, Bytes: j.with.Bytes}}); err != nil {
		return err
	}
	left := "the folder"
	if len(made) > 0 {
		left += " and the volumes " + strings.Join(slices.Sorted(maps.Keys(made)), ", ")
	}
	j.log("left %s here as an old copy", left)
	return nil
}

// remove removes what the move started on the destination, and keeps the copy.
func (m *Moves) remove(ctx context.Context, j *job) error {
	if err := j.Phase("remove-container"); err != nil {
		return err
	}
	if is, err := m.assigned(ctx, j.name); err != nil {
		return err
	} else if is {
		return fails(agent.KindWorkspaceMoving, "the workspace is this host's by now, so its move is not undone")
	}
	if move, err := m.opts.Data.Move(ctx, j.name); err != nil {
		return err
	} else if move == nil {
		// Nothing was started, or it is done. No step of this move is to start anything from now on.
		return errors.Join(m.opts.Data.Abandon(ctx, j.name, j.move), m.ended(ctx, j, agentstore.MoveUndone))
	}
	if _, err := m.holds(ctx, j, agentprotocol.SideDestination); err != nil {
		return err
	}
	if err := m.opts.Steps(j.assignment).LetGo(ctx, j.folder, j); err != nil {
		return err
	}
	if err := m.opts.Data.Abandon(ctx, j.name, j.move); err != nil {
		return err
	}
	j.log("removed what was started here; the copy stays")
	return nil
}

// resume starts on the source what had been running, and only then lets go of the workspace.
func (m *Moves) resume(ctx context.Context, j *job) error {
	if err := j.Phase("start"); err != nil {
		return err
	}
	if move, err := m.opts.Data.Move(ctx, j.name); err != nil {
		return err
	} else if move == nil {
		// It was not stopped, or it is done. No step of this move is to stop it from now on.
		return errors.Join(m.opts.Data.Release(ctx, j.name, j.move, agentstore.MoveUndone), m.ended(ctx, j, agentstore.MoveUndone))
	}
	containers, err := m.holds(ctx, j, agentprotocol.SideSource)
	if err != nil {
		return err
	}
	if is, err := m.assigned(ctx, j.name); err != nil {
		return err
	} else if !is {
		return fails(agent.KindWorkspaceMoving, "the workspace is another host's by now, so it is not started here")
	}
	if err := m.opts.Runtime.SetRestart(ctx, containers, false); err != nil {
		return err
	}
	all, err := m.opts.Runtime.StartContainers(ctx, containers, j)
	if err != nil {
		return err
	}
	if !all {
		j.log("a container of the workspace is gone; starting the workspace anew")
		if err := m.opts.Steps(j.assignment).Start(ctx, j.folder, j); err != nil {
			return err
		}
	}
	if err := m.opts.Data.Release(ctx, j.name, j.move, agentstore.MoveUndone); err != nil {
		return err
	}
	j.log("the workspace is on this host as before")
	return nil
}
