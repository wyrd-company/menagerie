// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
//   references: menagerie
// ---

// Package agent is the agent's side of a session with the controller: it says
// what its host is and which jobs it knows, answers the controller's requests on
// the host, and sends the events of its jobs.
//
// # What holds for a job
//
// A job lives in this process, not in a session. It goes on while no session is
// open, and one that ends then keeps its events for the next.
//
//   - A start-job runs once for each job ID. The first one that was decided, as
//     started or as refused, decides how each repetition is answered, whatever
//     changed since, also when the repetition has another assignment. A session
//     that ends before the decision leaves nothing behind, so its repetition is
//     decided anew.
//   - A job never works from an assignment that is older than what a job of the
//     workspace changed before it took the workspace's slot. A start-job with an
//     older one is refused as assignment-outdated. That decides nothing either: the
//     controller sends the command again with the present one.
//   - An answer-job is taken once for each answer ID, and a repetition gets the
//     first one's reply, also when the interview has gone on since.
//   - A cancel-job that ended its job is answered so again. One that was refused
//     cancelled nothing, and a repetition can cancel.
//
// # The events of a session
//
// An event the controller has not got is sent by one sender for each job, in the
// order of its number. When a session opens, a job's sender begins after the
// event the hello named, and a job the hello did not name begins with its first.
// A job-events request lets the job's sender begin again after the event it
// names. An event can thereby be sent twice, and events after a gap can come
// before those that fill it: the controller takes a job's next event and no
// other, and whatever it left out follows.
package agent

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// Interviews takes what an interview job waits for. *workflows.Workflows
// satisfies it.
type Interviews interface {
	// Answer gives the job's interview one answer and returns its next reply. A
	// refusal, such as of a job that does not wait, is an *agentprotocol.Error.
	Answer(ctx context.Context, jobID string, session, submission json.RawMessage) (json.RawMessage, error)
	// Cancel ends the job in place of an answer. It is false for a job that does
	// not wait for one.
	Cancel(jobID string) bool
}

// Options compose an Agent.
type Options struct {
	HostRequests HostRequests
	// Host is asked for what the host is before each session.
	Host func() agentprotocol.Host
	// Jobs runs every job of the host. The agent watches it.
	Jobs *jobs.Manager
	// Assigned is the newest assignment of a workspace that this host has, with
	// what its jobs have changed.
	Assigned func(ctx context.Context, workspace string) (agentprotocol.Assignment, error)
	// Operations are what a start-job can name.
	Operations Operations
	Interviews Interviews
	// Logf, when not nil, gets one line for each change of the connection and
	// for each job whose events cannot be sent.
	Logf func(format string, args ...any)
}

// Agent runs what the controller asks for on this host.
type Agent struct {
	ctx  context.Context
	opts Options
	// process names this process of the agent to the controller.
	process string
	// requests has the function of each kind of request the controller makes.
	requests agentsession.Requests

	mu sync.Mutex
	// connection is that of the session from Starting to Ended.
	connection *connection
	commands   map[string]*command
	answers    map[string]*answer
	// cancelled are the jobs a cancel-job ended.
	cancelled map[string]bool
}

// New returns an agent that is not connected. ctx is that of its jobs: a session
// does not end what it began.
func New(ctx context.Context, opts Options) *Agent {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	a := &Agent{ctx: ctx, opts: opts, process: agentprotocol.NewID(), requests: agentsession.Requests{},
		commands: map[string]*command{}, answers: map[string]*answer{}, cancelled: map[string]bool{}}
	// Each kind of request gets its function here.
	agentsession.Answers(a.requests, a.pairingToken)
	agentsession.Answers(a.requests, a.policies)
	agentsession.Answers(a.requests, a.credentials)
	agentsession.Answers(a.requests, a.readTemplateAddress)
	agentsession.Answers(a.requests, a.checkTemplate)
	agentsession.Answers(a.requests, a.checkBackupRepository)
	agentsession.Answers(a.requests, a.startJob)
	agentsession.Answers(a.requests, a.jobEvents)
	agentsession.Answers(a.requests, a.answerJob)
	agentsession.Answers(a.requests, a.cancelJob)
	opts.Jobs.Watch(a.began)
	return a
}

// Run keeps the agent's session with the controller that dial reaches until ctx
// ends, and returns when the last call of it has.
func (a *Agent) Run(ctx context.Context, dial agentsession.Dial) {
	agentsession.Run(ctx, agentsession.AgentOptions{
		Dial:  dial,
		Hello: a.hello,
		Handler: agentsession.Handler{
			Starting: a.starting,
			Started:  a.started,
			Answer:   a.requests.Answer,
			Ended:    a.ended,
		},
		Logf: a.opts.Logf,
	})
}

func (a *Agent) hello() agentprotocol.Hello {
	host := a.opts.Host()
	if source := a.opts.HostRequests.Credentials; source != nil {
		for _, app := range source.AppChoices() {
			host.Credentials = append(host.Credentials, agentprotocol.Credential{GitHubApp: app.Name})
		}
	}
	hello := agentprotocol.Hello{At: time.Now(), Host: host, ProcessID: a.process}
	for _, job := range a.opts.Jobs.All() {
		snap := job.Snapshot()
		if !agentprotocol.ValidWorkspaceName(snap.Workspace) {
			continue
		}
		hello.Jobs = append(hello.Jobs, agentprotocol.Job{
			JobID: snap.JobID, Workspace: snap.Workspace, Operation: snap.Operation,
			LastEventID: snap.LastEventID, Ended: snap.State.Terminal(),
		})
	}
	return hello
}
