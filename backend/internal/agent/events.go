// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
// ---

package agent

import (
	"context"
	"errors"
	"sync"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// connection sends the jobs' events over one session.
type connection struct {
	session *agentsession.Session
	logf    func(format string, args ...any)
	// settle tells the session what the host has of a workspace by now.
	settle func(workspace string)
	ctx    context.Context
	end    context.CancelFunc

	mu sync.Mutex
	// open says that the jobs the session found are being sent, so that each
	// job that starts from then on has to be too.
	open bool
	// senders end the sender of each job that has one.
	senders map[string]context.CancelFunc
	running sync.WaitGroup
}

func (a *Agent) starting(s *agentsession.Session) {
	c := &connection{session: s, logf: a.opts.Logf, settle: a.looks.settle, senders: map[string]context.CancelFunc{}}
	c.ctx, c.end = context.WithCancel(context.Background())
	if s.Hello().Takeover == nil {
		a.looks.starting(s)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.connection = c
}

func (a *Agent) ended(*agentsession.Session, error) {
	a.mu.Lock()
	c := a.connection
	a.connection = nil
	a.mu.Unlock()
	a.looks.ended()
	c.close()
}

// started sends what the host has, and what each job does from here on. The controller
// asks for what it lacks of what came before. What the host has it sends only once what it
// hands over is settled.
func (a *Agent) started(ctx context.Context, s *agentsession.Session) {
	if s.Hello().Takeover == nil {
		a.looks.started(ctx)
	}
	a.sendJobs(s)
	if s.Hello().Takeover != nil && a.handsOver(ctx, s) {
		a.looks.starting(s)
		a.looks.started(ctx)
	}
}

func (a *Agent) sendJobs(s *agentsession.Session) {
	if a.opts.Records != nil {
		a.opts.Records.started(s)
	}
	named := map[string]int64{}
	for _, job := range s.Hello().Jobs {
		named[job.JobID] = job.LastEventID
	}
	c := a.connected()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.open = true
	for _, job := range a.opts.Jobs.All() {
		after, snap := named[job.ID()], job.Snapshot()
		if c.senders[job.ID()] == nil && (after < snap.LastEventID || !snap.State.Terminal()) {
			c.send(job, after)
		}
	}
}

// began is called for each job that starts.
func (a *Agent) began(job *jobs.Job) {
	c := a.connected()
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// started may have found the job in the engine's list before this was called.
	if c.open && c.senders[job.ID()] == nil {
		c.send(job, 0)
	}
}

func (a *Agent) connected() *connection {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connection
}

// jobEvents sends a job's events again, after the one the controller has.
func (a *Agent) jobEvents(_ context.Context, _ *agentsession.Session, p agentprotocol.JobEvents) (agentprotocol.JobEventsResult, error) {
	job, err := a.job(p.JobID)
	if err != nil {
		return agentprotocol.JobEventsResult{}, err
	}
	c := a.connected()
	c.mu.Lock()
	defer c.mu.Unlock()
	if stop := c.senders[p.JobID]; stop != nil {
		stop()
	}
	c.send(job, p.After)
	return agentprotocol.JobEventsResult{LastEventID: job.Snapshot().LastEventID}, nil
}

// send makes a sender the job's. c.mu is held.
func (c *connection) send(job *jobs.Job, after int64) {
	if c.ctx.Err() != nil {
		return
	}
	ctx, stop := context.WithCancel(c.ctx)
	c.senders[job.ID()] = stop
	c.running.Go(func() {
		defer stop()
		if err := c.sendFrom(ctx, job, after); err != nil && ctx.Err() == nil && !errors.Is(err, agentsession.ErrEnded) {
			c.logf("menagerie: the events of job %s cannot be sent to the controller: %v", job.ID(), err)
		}
	})
}

// sendFrom sends each event of a job after one, until the job's last.
func (c *connection) sendFrom(ctx context.Context, job *jobs.Job, after int64) error {
	snap := job.Snapshot()
	for {
		events, ended, changed := job.EventsAfter(after)
		for _, event := range events {
			if event.Type == jobs.EventResult {
				// The controller records what the job left before it hears of the end.
				c.settle(snap.Workspace)
			}
			if err := c.session.Send(ctx, agentprotocol.JobEvent{JobID: snap.JobID, Workspace: snap.Workspace, Operation: snap.Operation, Event: agentprotocol.Event(event)}); err != nil {
				return err
			}
			after = event.ID
		}
		if ended {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil
		}
	}
}

// close ends every sender and returns when they have.
func (c *connection) close() {
	c.mu.Lock()
	c.end()
	c.mu.Unlock()
	c.running.Wait()
}
