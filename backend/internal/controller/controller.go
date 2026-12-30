// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
// ---

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// ErrOffline means that a host's agent is not connected, that its session ended
// before a request that is not made again was answered, or that the controller
// stopped before that.
var ErrOffline = errors.New("the host is not connected")

// Alerts tells someone about a job. Its methods are called in the order of what
// raised the alerts of a job, while a lock of it is held. They must not block. An
// alert that is dropped before its delivery is raised again by the next controller that
// gets the job's events. attempted is called beside the other deliveries once the
// delivery was tried, whatever came of it. It records the attempt and returns when that
// is done or its context ends, so whoever stops sending gives it the time that is left.
type Alerts interface {
	// JobFailed is called for a job that ended failed.
	JobFailed(host string, snap jobs.Snapshot, attempted func(context.Context))
	// JobLongRunning is called for a job whose running time passed
	// Options.LongRunning.
	JobLongRunning(host string, snap jobs.Snapshot, attempted func(context.Context))
	// WorkspaceMoved is called for a move that has given its workspace to another host.
	WorkspaceMoved(host string, snap jobs.Snapshot, attempted func(context.Context))
}

// Options compose a Controller.
type Options struct {
	// Version is Menagerie's version, which the agents are told.
	Version string
	// HostKey is the key that agents on other hosts pin. Serve needs it.
	HostKey ssh.Signer
	// Alone says that this process has no agent. The own host that the data can still have, of
	// when it had one, is then a host as any other.
	Alone bool
	// Data is what managers decided and what the hosts last reported. The controller
	// watches it.
	Data *store.Store
	// Alerts, when not nil, hears of failed jobs, and of those whose running
	// time passed LongRunning when that is positive. It outlives the Controller.
	Alerts      Alerts
	LongRunning time.Duration
	// MoveLimit is how long a move can take from its turn until it switches, 0 for ever.
	MoveLimit time.Duration
	// Logf, when not nil, gets one line for each session that starts or ends,
	// and for each failure no request is told of.
	Logf func(format string, args ...any)
}

// Controller is the controller's side of the sessions of all hosts.
type Controller struct {
	ctx      context.Context
	opts     Options
	sessions *agentsession.Controller

	enrollment enrollment

	credentialsMu   sync.Mutex
	lastCredentials map[string]agentprotocol.CredentialsResult
	// requests has the function of each kind of request an agent makes.
	requests agentsession.Requests
	policies *policies
	reports  *reports
	moves    *moves
	// inherited are the creates that an earlier controller began and whose jobs had not
	// ended when it stopped.
	inherited []store.Create
	// running are the goroutines that spawn began.
	running sync.WaitGroup

	// mu is taken last: while it is held, no other lock of the package is taken.
	mu sync.Mutex
	// arrived is closed, and replaced, when a session has opened.
	arrived chan struct{}
	// hosts are those whose session is there, and removed those that were removed and have
	// had no session since.
	hosts   map[string]*presence
	removed map[string]bool
	jobs    map[string]*Job
	// raised are the alerts that this controller has raised and those that the data
	// had a record of when it started, because nobody else writes them. None is
	// taken out while the controller runs: a result that is held raises its alert
	// long after its agent forgot the job. What is added in one run does not matter:
	// an alert is three short strings, and the ID of a job is never used again.
	raised map[store.Alert]bool
	// recorded are the jobs that this controller or an earlier one recorded another
	// backup repository for. None is taken out while the controller runs, as of raised.
	recorded map[jobOf]bool

	// looking is called before the data is asked for the host of a workspace, which is not
	// known for its error, and what it returns once it is known: a test's hook, nil
	// otherwise.
	looking func(workspace string) (found func(), err error)
	// beginning is called as a session is set up: a test's hook, nil otherwise.
	beginning func()
}

// jobOf is a job of a host.
type jobOf struct{ host, job string }

// New returns a Controller no agent is connected to. When ctx ends, every
// session does and no other starts. Its error is that the data cannot be read.
func New(ctx context.Context, opts Options) (*Controller, error) {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	c := &Controller{ctx: ctx, opts: opts, requests: agentsession.Requests{}, lastCredentials: map[string]agentprotocol.CredentialsResult{},
		arrived: make(chan struct{}), hosts: map[string]*presence{}, removed: map[string]bool{}, jobs: map[string]*Job{}, raised: map[store.Alert]bool{}, recorded: map[jobOf]bool{}}
	sent, err := opts.Data.Alerts(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range sent {
		c.raised[a] = true
	}
	records, err := opts.Data.JobRecords(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range records {
		if r.Refusal == "" {
			c.recorded[jobOf{r.Host, r.Job}] = true
		}
	}
	if c.inherited, err = opts.Data.Creates(ctx); err != nil {
		return nil, err
	}
	c.policies = &policies{c: c, queued: map[string]*queued{}}
	c.reports = newReports(c)
	if c.moves, err = newMoves(ctx, c); err != nil {
		return nil, err
	}
	opts.Data.Watch(c.changed)
	// Each kind of request gets its function here.
	agentsession.Answers(c.requests, c.recordBackupRepository)
	agentsession.Answers(c.requests, c.takeOver)
	c.sessions = agentsession.NewController(ctx, agentsession.ControllerOptions{
		Version: opts.Version, HostKey: opts.HostKey, Approved: c.approved, ProtocolDiffers: c.protocolDiffers,
		Handler: agentsession.Handler{
			Starting: c.starting,
			Started:  c.started,
			Received: c.received,
			Answer:   c.requests.Answer,
			Ended:    c.ended,
		},
		Logf: opts.Logf,
	})
	c.moves.goOn()
	return c, nil
}

// Pipe reaches the controller for the agent in this process, which is on host.
func (c *Controller) Pipe(host string) agentsession.Dial { return c.sessions.Pipe(host) }

// Serve accepts agents on other hosts until the Controller's context ends, and closes the
// listener then. Its error is that of a listener that fails before.
func (c *Controller) Serve(listener net.Listener) error { return c.sessions.Serve(listener) }

// Wait waits, after the Controller's context ended, until every session has and
// nothing but the record of an alert uses the data any more.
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
	_, err := c.await(ctx, host, nil)
	return err
}

// AwaitAnyHost waits for the first session so the initial template sweep can do work.
func (c *Controller) AwaitAnyHost(ctx context.Context) error {
	for {
		c.mu.Lock()
		arrived := c.arrived
		c.mu.Unlock()
		if len(c.Hosts()) != 0 {
			return nil
		}
		select {
		case <-arrived:
		case <-c.ctx.Done():
			return ErrOffline
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// await is AwaitHost, and ends with ErrOffline too once left is closed.
func (c *Controller) await(ctx context.Context, host string, left <-chan struct{}) (*agentsession.Session, error) {
	for {
		select {
		case <-left:
			return nil, ErrOffline
		default:
		}
		c.mu.Lock()
		arrived := c.arrived
		c.mu.Unlock()
		if s, ok := c.sessions.Session(host); ok {
			return s, nil
		}
		select {
		case <-arrived:
		case <-left:
		case <-c.ctx.Done():
			return nil, ErrOffline
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// HostReply carries a host's answer and the session that gave it.
type HostReply[R agentprotocol.Result] struct {
	Result  R
	session *agentsession.Session
}

// Current says that the session that answered is still the host's open session.
func (r HostReply[R]) Current(c *Controller) bool {
	s, _ := c.sessions.Session(r.session.Host())
	return s == r.session
}

// Rely records the key behind an answer used to decide a change.
func (r HostReply[R]) Rely(ctx context.Context) {
	store.Rely(ctx, r.session.Host(), r.session.Key())
}

// ReadHost makes a request of a host's agent once. Its reply identifies the session
// so a caller combining answers can discard those of hosts lost during the read.
func ReadHost[R agentprotocol.Result](ctx context.Context, c *Controller, host string, params agentprotocol.ParamsFor[R]) (HostReply[R], error) {
	var none HostReply[R]
	s, ok := c.sessions.Session(host)
	if !ok {
		return none, ErrOffline
	}
	result, err := agentsession.Call(ctx, s, params)
	if errors.Is(err, agentsession.ErrEnded) {
		return none, ErrOffline
	}
	return HostReply[R]{Result: result, session: s}, err
}

// Ask makes one request of a host's agent and records the key behind a successful
// answer for work that relies on it, as in store.Relying. A refusal is an
// *agentprotocol.Error. ErrOffline leaves the outcome unknown.
func Ask[R agentprotocol.Result](ctx context.Context, c *Controller, host string, params agentprotocol.ParamsFor[R]) (R, error) {
	reply, err := ReadHost(ctx, c, host, params)
	if err == nil {
		reply.Rely(ctx)
	}
	return reply.Result, err
}

// starting settles what a new session says of the jobs: those of an earlier
// process of the agent are gone, and of the others it says how far they are.
func (c *Controller) starting(s *agentsession.Session) {
	host, hello := s.Host(), s.Hello()
	if c.beginning != nil {
		c.beginning()
	}
	p := &presence{process: hello.ProcessID, said: hello.At, heard: time.Now(), named: map[string]int64{}, assigner: newAssigner(), assigned: make(chan struct{}), joined: make(chan struct{}), stirred: make(chan struct{}, 1), offered: hello.Takeover != nil}
	p.isAssigned = sync.OnceFunc(func() { close(p.assigned) })
	p.joins = sync.OnceFunc(func() { close(p.joined); c.moves.stir() })
	if hello.Takeover == nil {
		p.joins()
	}
	for _, job := range hello.Jobs {
		p.named[job.JobID] = job.LastEventID
	}
	// A job of an earlier process is in the list by now and is settled here, or
	// whoever puts it there does.
	c.mu.Lock()
	c.hosts[host] = p
	if !s.Over() {
		delete(c.removed, host)
	}
	c.mu.Unlock()
	c.reports.said(host, s.Key(), &report{
		what: "recording what host " + host + " is",
		record: func(tx *store.Tx) error {
			if hello.Takeover == nil {
				if err := tx.EndTakeover(host); err != nil {
					return err
				}
			}
			return tx.Describe(host, described(hello.Host))
		},
	})
	for _, job := range c.those(func(job *Job) bool { return job.host == host && job.process != p.process }) {
		c.happen(job, happened{h: restarts})
	}
	for _, named := range hello.Jobs {
		h := isNamed
		if named.Ended {
			h = isNamedEnded
		}
		c.tell(c.ctx, host, p.process, named.JobID, named.Workspace, happened{h: h, operation: named.Operation})
	}
	c.strand(hello, host)
}

// started sends the host's assignments, asks for the events the copies lack, and starts
// what waited for the host. While the host has something that is to be taken over, it has no
// assignments yet, and only the events come.
func (c *Controller) started(ctx context.Context, s *agentsession.Session) {
	c.mu.Lock()
	close(c.arrived)
	c.arrived = make(chan struct{})
	p := c.hosts[s.Host()]
	c.mu.Unlock()
	c.moves.stir()
	c.cancelLeft(ctx, s)
	assign := func() {
		// When this fails, keepAssigned tries it again, and says why.
		_ = c.assign(ctx, s)
		p.isAssigned()
		c.spawn(func() { c.keepAssigned(ctx, s, p.assigner) })
	}
	joined := p.hasJoined()
	if joined {
		assign()
	}
	// The hosts are shown with the credentials that they offer. Whoever needs them asks again.
	c.spawn(func() { _, _ = c.readCredentials(ctx, s) })
	for _, named := range s.Hello().Jobs {
		job, ok := c.job(named.JobID)
		if !ok || job.host != s.Host() {
			continue
		}
		after, lacks := job.lacks(named.LastEventID)
		if !lacks {
			continue
		}
		if _, err := agentsession.Call(ctx, s, agentprotocol.JobEvents{JobID: named.JobID, After: after}); err != nil && ctx.Err() == nil {
			c.opts.Logf("menagerie: host %s does not send the events of job %s: %v", s.Host(), named.JobID, err)
		}
	}
	// No later controller gets the events of a job of an earlier process, so nobody misses
	// the records of its alerts. This one remembers them. What this session has recorded
	// by now is of the process that is there.
	if err := c.opts.Data.KeepJobs(ctx, s.Host(), s.Key(), s.Hello().ProcessID); err != nil && ctx.Err() == nil {
		c.opts.Logf("menagerie: forgetting the records of the alerts of host %s's earlier jobs: %v", s.Host(), err)
	}
	if !joined {
		select {
		case <-p.joined:
			assign()
		case <-ctx.Done():
			return
		}
	}
	c.policies.tryOn(ctx, s.Host())
}

func (c *Controller) received(ctx context.Context, s *agentsession.Session, report agentprotocol.Report) {
	switch m := report.(type) {
	case agentprotocol.JobEvent:
		x := happened{h: getsEvent, event: jobs.Event(m.Event), operation: m.Operation}
		if m.Event.Type == jobs.EventResult {
			var data jobs.ResultData
			_ = json.Unmarshal(m.Event.Data, &data)
			if x.h = getsResult; data.State == jobs.Ended {
				x.h = getsEnd
			}
		}
		c.tell(ctx, s.Host(), s.Hello().ProcessID, m.JobID, m.Workspace, x)
	default:
		// Before that nothing is found on the host, whatever it says. Its inventory comes after.
		if p := c.on(s.Host()); p != nil && p.hasJoined() {
			c.reports.received(s, report)
		}
	}
}

// ended says that the host is away, also to each of its jobs. It comes after the end and
// before the host's next session, so a job whose command the session has accepted is
// sent by now, and none is accepted for one that this finds chosen. A job that is put in
// the list later is told by its sender, which finds the session over.
func (c *Controller) ended(s *agentsession.Session, _ error) {
	c.mu.Lock()
	p := c.hosts[s.Host()]
	delete(c.hosts, s.Host())
	c.mu.Unlock()
	p.isAssigned()
	for _, job := range c.those(func(job *Job) bool { return job.host == s.Host() }) {
		c.happen(job, happened{h: isCut})
	}
	c.moves.stir()
}

// tell has something happen to the job that an agent speaks of, and returns the
// job. An agent speaks for its own host alone: not of a job of another or on
// another's workspace, nor of one of an earlier process. The job is nil then. A name
// that no host has can be that of a workspace its job deleted. What an agent says in a
// session that ends, which ctx is of, before the data was read comes again in the next.
//
// Two jobs are on what a host has under the name of another's workspace: the removal of a copy,
// and the commit of a host that hands over what it had as an install of its own. Such a job is
// its host's, and none of that workspace. The steps of a move are jobs of both its hosts, and only
// those that the move waits for are taken.
func (c *Controller) tell(ctx context.Context, host, process, id, workspace string, x happened) *Job {
	for {
		job := c.find(ctx, host, process, id, workspace, x.operation)
		if job == nil || c.happen(job, x) {
			return job
		}
	}
}

// find is the job of a process of host's agent with this ID, which is a new one
// that nothing is known of when the controller has none.
func (c *Controller) find(ctx context.Context, host, process, id, workspace, operation string) *Job {
	job, listed := c.job(id)
	p := c.on(host)
	if agentprotocol.MoveStep(operation) {
		if !listed && c.moves.expects(host, id) {
			job = c.enter(host, process, id, workspace)
		}
	} else if !listed && (operation == agentprotocol.OperationRemoveCopy || agentprotocol.HostBegins(operation) && p != nil && p.offered || c.holds(ctx, host, workspace)) {
		job = c.enter(host, process, id, workspace)
	}
	if job == nil || job.host != host || job.process != process {
		return nil
	}
	return job
}

// enter is the job in the list with this ID, or a new one of a workspace of host,
// unless another process of its agent has connected, or the host was removed.
func (c *Controller) enter(host, process, id, workspace string) *Job {
	c.mu.Lock()
	defer c.mu.Unlock()
	if job := c.jobs[id]; job != nil {
		return job
	}
	if p := c.hosts[host]; p != nil && p.process != process || c.removed[host] {
		return nil
	}
	job := c.newJob(id, workspace, host, process)
	c.jobs[id] = job
	return job
}

// holds says whether a name is not that of another host's workspace, which it asks until
// it is told or ctx ends, which is no. No lock may be held, because the answer can take
// as long as the data is busy.
func (c *Controller) holds(ctx context.Context, host, name string) bool {
	var on string
	err := retry.Until(ctx, c.logged("finding the host of workspace "+name), func(ctx context.Context) (err error) {
		found, err := c.looks(name)
		if err != nil {
			return err
		}
		defer found()
		on, err = c.opts.Data.Host(ctx, name)
		return err
	})
	return err == nil && (on == host || on == "")
}

func (c *Controller) looks(workspace string) (found func(), err error) {
	if c.looking == nil {
		return func() {}, nil
	}
	return c.looking(workspace)
}

// list puts a job in the list. Its lock is held, so that whoever finds it there
// waits until it is what take makes it.
func (c *Controller) list(job *Job) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.jobs[job.id] = job
}

// forget leaves a job, whose lock is held.
func (c *Controller) forget(job *Job) {
	job.forgotten = true
	close(job.left)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jobs[job.id] == job {
		delete(c.jobs, job.id)
	}
}

func (c *Controller) job(id string) (*Job, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	job, ok := c.jobs[id]
	return job, ok
}

// those are the jobs in the list that which says. It sees only what never changes
// of them.
func (c *Controller) those(which func(*Job) bool) (out []*Job) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, job := range c.jobs {
		if which(job) {
			out = append(out, job)
		}
	}
	return out
}
