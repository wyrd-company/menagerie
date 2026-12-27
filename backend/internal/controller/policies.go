// ---
// relationships:
//   implements: controller-and-agents
//   references: workspace-api
// ---

package controller

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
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
	// waiting get what the next command comes to.
	waiting []chan applied
}

type applied struct {
	job *Job
	err error
}

// ApplyPolicies starts an apply-policies on a workspace. While the workspace has
// another job or its host is away it is queued instead, once for a workspace,
// and no job is returned. It applies the selection of the moment it starts. When
// ctx ends first, it stays queued.
func (c *Controller) ApplyPolicies(ctx context.Context, workspace string) (*Job, error) {
	outcome := make(chan applied, 1)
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

// want queues a workspace's policies and tries them.
func (p *policies) want(workspace string, outcome chan applied) {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.queued[workspace]
	if q == nil {
		q = &queued{}
		p.queued[workspace] = q
	}
	q.wanted, q.waiting = true, append(q.waiting, outcome)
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

// tryOn tries what is queued for the workspaces of a host.
func (p *policies) tryOn(host string) {
	p.mu.Lock()
	waiting := slices.Collect(maps.Keys(p.queued))
	p.mu.Unlock()
	for _, workspace := range waiting {
		if p.c.holds(host, workspace) {
			p.try(workspace)
		}
	}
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
func (p *policies) run(workspace string, q *queued) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for q.wanted && q.tried {
		waiting := q.waiting
		q.wanted, q.tried, q.waiting = false, false, nil
		p.mu.Unlock()

		// The command cannot be sent before its assignment was read. While that fails
		// no agent is asked, because one that goes meanwhile would take it along.
		_, _ = p.c.present(workspace)
		job := p.c.ask(p.c.ctx, Command{Workspace: workspace, Operation: agentprotocol.OperationApplyPolicies})
		a := applied{job: job}
		if err := p.c.settled(p.c.ctx, job); err != nil {
			// The controller stops, which whoever waits hears of too.
			a = applied{}
		} else if job.stays {
			a = applied{}
		} else if job.refusal != nil {
			a = applied{err: job.refusal}
		}
		for _, outcome := range waiting {
			outcome <- a
		}
		if a.err != nil && len(waiting) == 0 {
			p.c.opts.Logf("menagerie: the policies of workspace %s were not applied: %v", workspace, a.err)
		}

		p.mu.Lock()
		q.wanted = q.wanted || a.job == nil && a.err == nil
	}
	q.trying = false
	if !q.wanted {
		delete(p.queued, workspace)
	}
}
