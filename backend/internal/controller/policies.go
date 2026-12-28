// ---
// relationships:
//   implements: controller-and-agents
//   references: workspace-api
// ---

package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// policies are the workspaces whose policies wait to be applied.
type policies struct {
	c  *Controller
	mu sync.Mutex
	// queued has a workspace from the moment its policies are to be applied
	// until its agent has decided it.
	queued map[string]*queued
}

type queued struct {
	// wanted says that no agent has decided them since they were last asked for:
	// the selection may have changed since a command was sent.
	wanted bool
	// trying says that a command is under way, and tried that something it may
	// be refused for has passed since it was sent.
	trying, tried bool
	// rootless says that the agent refused the last command because its workspace root was
	// away, and back that it said since the command was sent that it has it.
	rootless, back bool
	// waiting get what the next command comes to.
	waiting []chan appliedPolicies
}

type appliedPolicies struct {
	job *Job
	err error
}

// ApplyPolicies starts an apply-policies on a workspace. While the workspace has
// another job, or its host or the host's workspace root is away, it is queued instead, once for a workspace,
// and no job is returned. It applies the selection of the moment it starts. When
// ctx ends first, it stays queued.
func (c *Controller) ApplyPolicies(ctx context.Context, workspace string) (*Job, error) {
	outcome := make(chan appliedPolicies, 1)
	c.policies.want(workspace, outcome)
	select {
	case a := <-outcome:
		return a.job, a.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, ErrOffline
	}
}

// QueuePolicies starts or queues an apply without waiting for the host to decide it.
func (c *Controller) QueuePolicies(workspace string) {
	c.policies.want(workspace, nil)
}

// want queues a workspace's policies and tries them. outcome gets what the next command
// comes to, unless it is nil.
func (p *policies) want(workspace string, outcome chan appliedPolicies) {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.queued[workspace]
	if q == nil {
		q = &queued{}
		p.queued[workspace] = q
	}
	q.wanted = true
	if outcome != nil {
		q.waiting = append(q.waiting, outcome)
	}
	p.tryLocked(workspace, q)
}

// try tries the policies of a workspace that are queued.
func (p *policies) try(workspace string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if q := p.queued[workspace]; q != nil {
		p.tryLocked(workspace, q)
	}
}

// tryOn tries what is queued for the workspaces of a host in a session, which ctx is of.
// What it has not found the host of by the end, the next session tries.
func (p *policies) tryOn(ctx context.Context, host string) {
	for _, workspace := range p.on(ctx, host) {
		p.try(workspace)
	}
}

// hasRoot tries what a host refused because its workspace root was away, now that it has it.
func (p *policies) hasRoot(host string) {
	for _, workspace := range p.on(p.c.ctx, host) {
		p.mu.Lock()
		if q := p.queued[workspace]; q != nil && q.rootless {
			p.tryLocked(workspace, q)
		} else if q != nil {
			// The refusal of the one under way may be older than this.
			q.back = true
		}
		p.mu.Unlock()
	}
}

// forgetGone forgets what is queued for workspaces that no host has. A workspace that later
// gets such a name on another host is not the one it was queued for. A command that is under
// way still answers whoever waits for it.
func (p *policies) forgetGone(tx *store.Tx) error {
	p.mu.Lock()
	waiting := slices.Collect(maps.Keys(p.queued))
	p.mu.Unlock()
	for _, workspace := range waiting {
		if on, err := tx.Host(workspace); err != nil {
			return err
		} else if on == "" {
			p.mu.Lock()
			delete(p.queued, workspace)
			p.mu.Unlock()
		}
	}
	return nil
}

// on are the workspaces of a host whose policies are queued.
func (p *policies) on(ctx context.Context, host string) (out []string) {
	p.mu.Lock()
	waiting := slices.Collect(maps.Keys(p.queued))
	p.mu.Unlock()
	for _, workspace := range waiting {
		if p.c.holds(ctx, host, workspace) {
			out = append(out, workspace)
		}
	}
	return out
}

func (p *policies) tryLocked(workspace string, q *queued) {
	q.tried = true
	if !q.trying {
		q.trying = p.c.spawn(func() { p.run(workspace, q) })
	}
}

// run has a workspace's command sent until its agent has decided it, or until it
// has to wait for something that tries it again. What happened to the command's job
// says whether the policies stay queued.
func (p *policies) run(name string, q *queued) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for q.wanted && q.tried {
		waiting := q.waiting
		q.wanted, q.tried, q.waiting = false, false, nil
		q.rootless, q.back = false, false
		p.mu.Unlock()

		job := p.c.ask(p.c.ctx, Command{Workspace: name, Operation: agentprotocol.OperationApplyPolicies, Queued: true})
		a := appliedPolicies{job: job}
		rootless := false
		if err := p.c.settled(p.c.ctx, job); err != nil {
			// The controller stops, which whoever waits hears of too. The job is not decided,
			// so what it was refused for is not to be read.
			a = appliedPolicies{}
		} else if job.stays {
			rootless = lacksRoot(job.refusal)
			a = appliedPolicies{}
		} else if job.refusal != nil {
			a = appliedPolicies{err: job.refusal}
		}
		for _, outcome := range waiting {
			outcome <- a
		}
		if a.err != nil && len(waiting) == 0 {
			var refusal *agentprotocol.Error
			missing := errors.Is(a.err, workspace.ErrNotFound) || errors.As(a.err, &refusal) && refusal.Kind == "workspace-not-found"
			if !missing {
				p.c.opts.Logf("menagerie: the policies of workspace %s were not applied: %v", name, a.err)
			}
		}

		p.mu.Lock()
		q.wanted = q.wanted || a.job == nil && a.err == nil
		if q.rootless = rootless; q.rootless && q.back {
			q.tried = true
		}
	}
	q.trying = false
	if !q.wanted && p.queued[name] == q {
		delete(p.queued, name)
	}
}
