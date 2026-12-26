// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
// ---

package controller

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// ErrOffline means that a host's agent is not connected, or that its session
// ended before a request that is not made again was answered.
var ErrOffline = errors.New("the host is not connected")

// Alerts tells someone about a job. Its methods are called with the job's lock
// held, so that a job's alerts arrive in the order of what raised them: they must
// not block and must not call the Controller or the Job.
type Alerts interface {
	// JobFailed is called once for a job that ended failed.
	JobFailed(jobs.Snapshot)
	// JobLongRunning is called once for a job whose running time passed
	// Options.LongRunning.
	JobLongRunning(jobs.Snapshot)
}

// Options compose a Controller.
type Options struct {
	// WorkspaceHost locates a workspace for requests that need its own host.
	WorkspaceHost func(context.Context, string) (string, error)
	// Version is Menagerie's version, which the agents are told.
	Version string
	// HostOf names the host a workspace is on.
	HostOf func(workspace string) string
	// Data is what managers decided, which a command's assignment comes from.
	Data *store.Store
	// Alerts, when not nil, hears of failed jobs, and of those whose running
	// time passed LongRunning when that is positive.
	Alerts      Alerts
	LongRunning time.Duration
	// Logf, when not nil, gets one line for each session that starts or ends,
	// and for each failure no request is told of.
	Logf func(format string, args ...any)
}

// Controller is the controller's side of the sessions of all hosts.
type Controller struct {
	ctx      context.Context
	opts     Options
	sessions *agentsession.Controller

	credentialsMu   sync.Mutex
	lastCredentials map[string]agentprotocol.CredentialsResult
	// requests has the function of each kind of request an agent makes.
	requests agentsession.Requests
	// running are the goroutines that spawn began.
	running sync.WaitGroup

	mu sync.Mutex
	// arrived is closed, and replaced, when a session has opened.
	arrived chan struct{}
	jobs    map[string]*Job
	// queued are the workspaces whose policies wait to be applied.
	queued map[string]bool
}

// New returns a Controller no agent is connected to. When ctx ends, every
// session does and no other starts.
func New(ctx context.Context, opts Options) *Controller {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	c := &Controller{ctx: ctx, opts: opts, requests: agentsession.Requests{}, lastCredentials: map[string]agentprotocol.CredentialsResult{},
		arrived: make(chan struct{}), jobs: map[string]*Job{}, queued: map[string]bool{}}
	// Each kind of request gets its function here.
	c.sessions = agentsession.NewController(ctx, agentsession.ControllerOptions{
		Version: opts.Version,
		Handler: agentsession.Handler{
			Starting: c.starting,
			Started:  c.started,
			Received: c.received,
			Answer:   c.requests.Answer,
			Ended:    c.ended,
		},
		Logf: opts.Logf,
	})
	return c
}

// Pipe reaches the controller for the agent in this process, which is on host.
func (c *Controller) Pipe(host string) agentsession.Dial { return c.sessions.Pipe(host) }

// Wait waits, after the Controller's context ended, until every session has and
// nothing uses the data any more.
func (c *Controller) Wait() {
	c.sessions.Wait()
	// spawn begins nothing from here on, and its lock says that nothing is half
	// begun.
	c.spawn(func() {})
	c.running.Wait()
}

// spawn runs f beside its caller, unless the controller is stopping.
func (c *Controller) spawn(f func()) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return false
	}
	c.running.Go(f)
	return true
}

// AwaitHost waits until a session of host is open, ctx ends or the controller
// stops, which is ErrOffline.
func (c *Controller) AwaitHost(ctx context.Context, host string) error {
	_, err := c.await(ctx, host)
	return err
}

func (c *Controller) await(ctx context.Context, host string) (*agentsession.Session, error) {
	for {
		c.mu.Lock()
		arrived := c.arrived
		c.mu.Unlock()
		if s, ok := c.sessions.Session(host); ok {
			return s, nil
		}
		select {
		case <-arrived:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.ctx.Done():
			return nil, ErrOffline
		}
	}
}

// Ask makes a request of a host's agent that is no job, once. A refusal is an
// *agentprotocol.Error. ErrOffline means that no session of the host is open, or
// that the one that was ended first, which leaves the outcome unknown: a
// manager asks again.
func Ask[R agentprotocol.Result](ctx context.Context, c *Controller, host string, params agentprotocol.ParamsFor[R]) (R, error) {
	var none R
	s, ok := c.sessions.Session(host)
	if !ok {
		return none, ErrOffline
	}
	result, err := agentsession.Call(ctx, s, params)
	if errors.Is(err, agentsession.ErrEnded) {
		return none, ErrOffline
	}
	return result, err
}

// starting settles what a new session says of the jobs: those of an earlier
// process of the agent are gone, and of the others it says how far they are.
func (c *Controller) starting(s *agentsession.Session) {
	host, hello := s.Host(), s.Hello()
	for _, job := range c.all() {
		if job.host == host && job.process != hello.ProcessID {
			c.lose(job)
		}
	}
	for _, known := range hello.Jobs {
		if job := c.known(s, known.JobID, known.Workspace, known.Operation); job != nil {
			job.await(known.LastEventID, known.Ended)
		}
	}
}

// started asks for the events the copies lack, and starts what waited for the
// host.
func (c *Controller) started(ctx context.Context, s *agentsession.Session) {
	c.mu.Lock()
	close(c.arrived)
	c.arrived = make(chan struct{})
	c.mu.Unlock()
	ids := make([]string, 0, len(s.Hello().Jobs))
	for _, known := range s.Hello().Jobs {
		ids = append(ids, known.JobID)
		job, ok := c.job(known.JobID)
		if !ok || job.host != s.Host() {
			continue
		}
		after := job.last()
		if after >= known.LastEventID {
			continue
		}
		if _, err := agentsession.Call(ctx, s, agentprotocol.JobEvents{JobID: known.JobID, After: after}); err != nil && ctx.Err() == nil {
			c.opts.Logf("menagerie: host %s does not send the events of job %s: %v", s.Host(), known.JobID, err)
		}
	}
	if err := c.opts.Data.KeepAlerts(ctx, s.Host(), ids); err != nil && ctx.Err() == nil {
		c.opts.Logf("menagerie: forgetting the alerts of host %s's earlier jobs: %v", s.Host(), err)
	}
	c.applyOn(s.Host())
}

func (c *Controller) received(_ context.Context, s *agentsession.Session, report agentprotocol.Report) {
	switch m := report.(type) {
	case agentprotocol.JobEvent:
		if job := c.known(s, m.JobID, m.Workspace, m.Operation); job != nil {
			c.take(job, jobs.Event(m.Event))
		}
	}
}

func (c *Controller) ended(s *agentsession.Session, _ error) {
	for _, job := range c.all() {
		if job.host == s.Host() {
			job.leave()
		}
	}
}
