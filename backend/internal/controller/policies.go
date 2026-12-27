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
	defer p.mu.Unlock()
	for _, workspace := range slices.Collect(maps.Keys(p.queued)) {
		if p.c.opts.HostOf(workspace) == host {
			p.tryLocked(workspace, p.queued[workspace])
		}
	}
}

func (p *policies) tryLocked(workspace string, q *queued) {
	q.tried = true
	if !q.trying {
		q.trying = p.c.spawn(func() { p.run(workspace, q) })
	}
}

// run sends a workspace's command until its agent has decided it, or until it has
// to wait for something that tries it again.
func (p *policies) run(workspace string, q *queued) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for q.wanted && q.tried {
		waiting := q.waiting
		q.wanted, q.tried, q.waiting = false, false, nil
		p.mu.Unlock()

		job, err := p.apply(workspace)
		var refused *agentprotocol.Error
		stays := errors.Is(err, ErrOffline) || errors.As(err, &refused) && refused.Kind == "workspace-busy"
		if stays {
			job, err = nil, nil
		}
		for _, outcome := range waiting {
			outcome <- applied{job, err}
		}
		if err != nil && len(waiting) == 0 {
			p.c.opts.Logf("menagerie: the policies of workspace %s were not applied: %v", workspace, err)
		}

		p.mu.Lock()
		q.wanted = q.wanted || stays
	}
	q.trying = false
	if !q.wanted {
		delete(p.queued, workspace)
	}
}

// apply has the workspace's agent decide one command. It waits as long as that
// takes, because nobody else would.
func (p *policies) apply(workspace string) (*Job, error) {
	job, err := p.c.ask(p.c.ctx, Command{Workspace: workspace, Operation: agentprotocol.OperationApplyPolicies,
		Prepare: func(*store.Tx, string) (agentprotocol.Parameters, error) { return agentprotocol.NoParameters{}, nil }})
	if err != nil {
		return nil, err
	}
	if err := p.c.settled(p.c.ctx, job); err != nil {
		return nil, err
	}
	return job, job.refusal
}
