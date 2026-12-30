// ---
// relationships:
//   implements: [workspace-moves, workspace-api]
//   references: agent-protocol
// ---

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// planWait is how long a host may take for its part of a plan. It measures the folder and the
// volumes, which can hold a hundred gigabytes in a million files.
const planWait = 15 * time.Minute

// MovePlan is what a move of a workspace to a host takes, and what stops it.
type MovePlan struct {
	// Refusals are every reason at once.
	Refusals []agentprotocol.Error
	// Needs are what the workspace needs, nil when a refusal says why its host could not tell.
	Needs *agentprotocol.Needs
	// Volumes are those that the plan copies.
	Volumes []string
	// HasCopy says that the host has some of it from an earlier move.
	HasCopy bool
	// SourceArchitecture and Architecture are those of the workspace's host and of the other one,
	// "" for one that has never said it.
	SourceArchitecture, Architecture string

	source, workspaceID string
}

// The refusals of a plan that the controller finds. The agents find the others.
const (
	kindHostOffline       = "host-offline"
	kindRootsDiffer       = "workspace-root-differs"
	kindKeyPoliciesDiffer = "xolotl-key-policy-differs"
	kindNoBackups         = "no-backup-repository"
	kindUnknownVolume     = "unknown-volume"
	kindHostUnavailable   = "host-unavailable"
	kindWorkspaceInUse    = "workspace-in-use"
)

// refusal is all the plan's refusals in one text.
func (p MovePlan) refusal() string {
	var texts []string
	for _, r := range p.Refusals {
		texts = append(texts, r.Message)
	}
	return strings.Join(texts, "; ")
}

// passes says that what stops the move goes away by itself: a host that is away or slow, or a job
// of the workspace.
func (p MovePlan) passes() bool {
	return len(p.Refusals) > 0 && !slices.ContainsFunc(p.Refusals, func(r agentprotocol.Error) bool {
		return r.Kind != kindHostOffline && r.Kind != kindHostUnavailable && r.Kind != kindWorkspaceBusy
	})
}

// planned gives a move what its plan found.
func (p MovePlan) planned(m *store.Move) {
	m.Volumes, m.Running, m.HasCopy, m.Bytes = p.Volumes, p.Needs.Running, p.HasCopy, p.Needs.Bytes
	for _, v := range p.Needs.Volumes {
		if slices.Contains(p.Volumes, v.Name) {
			m.Bytes += v.Bytes
		}
	}
}

// PlanMove asks both hosts what a move of a workspace takes. It plans to copy the workspace's own
// volumes when the architectures are the same, and none otherwise, because a volume can hold
// programs of the one. It is workspace.ErrNotFound, ErrUnknownHost, or an *agentprotocol.Error of
// KindHostUnchanged or KindWorkspaceMoving when there is nothing to plan.
func (c *Controller) PlanMove(ctx context.Context, name, host string) (MovePlan, error) {
	return c.planMove(ctx, agentprotocol.NewID(), name, host, nil)
}

// planMove is PlanMove for these volumes, for the move with this ID.
func (c *Controller) planMove(ctx context.Context, id, name, host string, volumes *[]string) (plan MovePlan, err error) {
	var of agentprotocol.Assignment
	creating := false
	if err := c.opts.Data.Update(ctx, func(tx *store.Tx) error {
		plan = MovePlan{}
		to, found, err := tx.Enrolled(host)
		if err != nil {
			return err
		} else if !found {
			return ErrUnknownHost
		}
		if plan.source, err = tx.Host(name); err != nil {
			return err
		}
		if plan.workspaceID, err = tx.WorkspaceID(name); err != nil {
			return err
		}
		if _, creating, err = tx.Creating(name); err != nil {
			return err
		}
		report, there, err := tx.Report(plan.source, name)
		if err != nil {
			return err
		}
		if plan.source == "" || !creating && (!there || !report.HasFolder()) {
			return fmt.Errorf("%w: %s", workspace.ErrNotFound, name)
		}
		if other, moving, err := tx.UnfinishedMove(name); err != nil {
			return err
		} else if moving && other.ID != id {
			return isMoving(other)
		}
		if plan.source == host {
			return &agentprotocol.Error{Kind: KindHostUnchanged, Message: fmt.Sprintf("workspace %s is on host %s already", name, host)}
		}
		from, _, err := tx.Enrolled(plan.source)
		if err != nil {
			return err
		}
		plan.SourceArchitecture, plan.Architecture = architecture(from), architecture(to)
		of, err = assignment(tx, name)
		return err
	}); err != nil {
		return plan, err
	}
	refuses := func(kind, format string, args ...any) {
		plan.Refusals = append(plan.Refusals, agentprotocol.Error{Kind: kind, Message: fmt.Sprintf(format, args...)})
	}
	if creating {
		refuses(kindWorkspaceBusy, "workspace %s is being created", name)
	} else if job := c.busy(plan.source, name); job != "" {
		refuses(kindWorkspaceBusy, "workspace %s has an unfinished %s; move it once that has ended", name, job)
	}
	if of.BackupRepository == nil {
		refuses(kindNoBackups, "workspace %s has no backup repository, from whose backup the image is built on host %s first; move its backups to one", name, host)
	}
	from, to := c.takes(plan.source), c.takes(host)
	for _, side := range []struct {
		host    string
		session *agentsession.Session
	}{{plan.source, from}, {host, to}} {
		if side.session == nil {
			refuses(kindHostOffline, "host %s is not connected, or what it had as a Menagerie of its own is not taken over yet", side.host)
		}
	}
	if from != nil && to != nil {
		a, b := from.Hello().Host, to.Hello().Host
		if a.WorkspaceRoot != b.WorkspaceRoot {
			refuses(kindRootsDiffer, "the workspaces of host %s are in %s and those of host %s in %s; a workspace keeps its path when it moves", plan.source, a.WorkspaceRoot, host, b.WorkspaceRoot)
		}
		if mine, theirs := value(a.XolotlKeyPolicy), value(b.XolotlKeyPolicy); of.XolotlKey != nil && mine != theirs {
			refuses(kindKeyPoliciesDiffer, "workspace %s has a Xolotl key, and the key policy of host %s is %q, while that of host %s is %q", name, plan.source, mine, host, theirs)
		}
	}
	if from == nil {
		return plan, nil
	}
	asked := agentprotocol.PlanMove{MoveID: id, Side: agentprotocol.SideSource, Assignment: of, Copies: []string{}}
	there, err := c.askPlan(ctx, plan.source, asked)
	if err != nil {
		return plan, err
	}
	plan.Refusals = append(plan.Refusals, there.Refusals...)
	if plan.Needs = there.Needs; plan.Needs == nil {
		if len(plan.Refusals) == 0 {
			refuses(kindHostUnavailable, "host %s did not say what the workspace needs", plan.source)
		}
		return plan, nil
	}
	plan.Volumes = []string{}
	switch {
	case volumes != nil:
		plan.Volumes = slices.Compact(slices.Sorted(slices.Values(*volumes)))
		for _, volume := range plan.Volumes {
			if !slices.ContainsFunc(plan.Needs.Volumes, func(v agentprotocol.Volume) bool { return v.Name == volume }) {
				refuses(kindUnknownVolume, "volume %s is not one of workspace %s's own", volume, name)
			}
		}
	case plan.SourceArchitecture == plan.Architecture:
		for _, v := range plan.Needs.Volumes {
			plan.Volumes = append(plan.Volumes, v.Name)
		}
	}
	for _, v := range plan.Needs.Volumes {
		if slices.Contains(plan.Volumes, v.Name) && len(v.UsedBy) > 0 {
			refuses(kindWorkspaceInUse, "volume %s is to be copied, and could be written to meanwhile, because it is mounted by the running containers %s; stop them first", v.Name, strings.Join(v.UsedBy, ", "))
		}
	}
	if to == nil {
		return plan, nil
	}
	asked.Side, asked.Needs, asked.Copies = agentprotocol.SideDestination, plan.Needs, append(asked.Copies, plan.Volumes...)
	here, err := c.askPlan(ctx, host, asked)
	if err != nil {
		return plan, err
	}
	plan.Refusals, plan.HasCopy = append(plan.Refusals, here.Refusals...), here.HasCopy
	return plan, nil
}

// askPlan asks a host for its part of a plan. That it does not answer, or refuses to, is a refusal
// of the plan.
func (c *Controller) askPlan(ctx context.Context, host string, p agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error) {
	bounded, cancel := context.WithTimeout(ctx, planWait)
	defer cancel()
	out, err := Ask(bounded, c, host, p)
	var refused *agentprotocol.Error
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return out, ctx.Err()
	case errors.As(err, &refused):
		out.Refusals = []agentprotocol.Error{*refused}
	case errors.Is(err, ErrOffline):
		out.Refusals = []agentprotocol.Error{{Kind: kindHostOffline, Message: fmt.Sprintf("host %s was lost before it answered", host)}}
	case errors.Is(err, context.DeadlineExceeded):
		out.Refusals = []agentprotocol.Error{{Kind: kindHostUnavailable, Message: fmt.Sprintf("host %s did not answer within %s", host, planWait)}}
	default:
		return out, err
	}
	return out, nil
}

// takes is the session of a host that takes commands, nil for none.
func (c *Controller) takes(host string) *agentsession.Session {
	s, open := c.sessions.Session(host)
	if p := c.on(host); !open || p == nil || !p.hasJoined() {
		return nil
	}
	return s
}

// busy is the operation of a job that the workspace has at its host, "" for none. One whose
// command is on its way counts too.
func (c *Controller) busy(host, workspace string) string {
	for _, job := range c.those(func(job *Job) bool { return job.host == host && job.workspace == workspace }) {
		job.mu.Lock()
		is, operation := job.state, job.operation
		job.mu.Unlock()
		if is.over() || is == gone || is == toldEnded || agentprotocol.MoveStep(operation) || operation == agentprotocol.OperationRemoveCopy {
			continue
		}
		if operation == "" {
			operation = "job"
		}
		return operation
	}
	return ""
}

func architecture(h store.Host) string {
	if h.Described == nil {
		return ""
	}
	return h.Described.Architecture
}
