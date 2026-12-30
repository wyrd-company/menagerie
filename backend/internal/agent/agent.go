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
//     A job that still holds the slot while its backup move is being recorded refuses a command as workspace-busy with its job ID.
//   - After accepting the assignment and finding the slot free, the agent checks the credentials the operation needs. A credential the host is known to lack refuses the command as host-lacks-credential. An unreadable SSH key list leaves that credential to be tried by the job.
//   - The steps of a move are taken by the move's ID and what the host's data say of that move, not by an assignment. While the source holds the workspace, and while the destination has a copy that no assignment names, every other command is refused as workspace-moving.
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
//
// # What is on the host
//
// The agent reports what its host has of each workspace: of all of them once a session
// has opened, and of one again when that has changed. A workspace is looked at when a job
// on it ends, when Docker Engine tells of its container and when its folder appears or
// goes, for which the workspace root is listed again and again. One that a look did not
// find whole is looked at again every minute.
//
//   - What a job left is reported before the job gives back its workspace's slot, and in
//     each session before its end is sent, also when the inventory still waits for
//     another workspace. Without a session the job goes on.
//   - The inventory says what was last found of each workspace as it is sent, and a report
//     and an inventory are sent one at a time. One workspace is looked at by one look after
//     another. So what is sent later says what was found later: an inventory that waited has
//     the report of a job that ended meanwhile, and takes nothing of it back.
//   - A report says only what the host answered. A folder or a Docker Engine that does not
//     answer gives the state unknown.
//   - A folder is gone only when it is not in the host's workspace root. The agent stores
//     which folder the root is, by its device and inode, and which workspaces were in it.
//     Another folder is the root when it has one of them with its repository, as after a
//     reboot that numbered the devices anew, or when there were none, or when an operator
//     says so with a file. One that has none of them is not: a mount is missing, or somebody
//     replaced it. A folder without a repository proves nothing, because Docker makes the
//     sources of bind mounts that are missing. Then, and while the root cannot be listed, every
//     workspace is unknown, the inventory says why, and no command and no commit is begun.
//   - An agent whose data are new does not know which workspaces its host has: it is on a new
//     host, or it took the place of one that lost its data. The first assignments say so, and
//     until it has them it sends no inventory and reports no workspace as gone. The workspaces
//     that they name are those that were there, so its root has to have one of them with its
//     repository, or an operator accepts it. Before them no root is known to be the host's,
//     so no job begins, and what a look saw there by then says nothing after them.
//   - A look that hangs holds up nothing but the looks at the same workspace, of which
//     there is one at a time.
//
// # Which workspace a folder is
//
// An assignment and a command are of one workspace, by an ID that no later one of its name
// has. A folder is that workspace once an assignment, a command or the create that made it
// says so. When it is found gone the workspace has ended here, which is stored before it is
// reported: from then on nothing that names the ID gives a folder of the name its backup
// repository, its key or its values. A folder that comes there later is reported without an
// ID, and with the one that has ended while the assignments still name it, so that the
// controller makes it another workspace. An ID that the host has not heard of is taken: the
// controller, or this host, has lost its data.
//
// # What an install hands over
//
// An install that became the agent of another controller offers it what managers had
// registered there. The hello names the offer, and the agent makes it in each session until the
// controller has answered. Until then it works from the assignments that its start made of the
// same data, so its commits and backups go on, also before its key is approved. It sends no
// inventory and no report of a workspace, because nothing here is to be found by the controller
// before it was handed over. The events of its jobs it sends. With the answer it stores that the
// offer is settled, and from then on it is an agent as any other. A workspace whose name another
// host has loses its assignment in that step, and a commit of it that runs is stopped. The host is
// an agent as any other once that has ended: nothing here commits the folder or pushes to its
// branch any more. A session that ends first does not wait, and the next one offers the same.
//
// # What the controller decides
//
// The agent stores the assignments of the controller as they come, without a
// workspace's slot, and works from them when it starts a job itself. A job that has
// moved a workspace's backups asks the controller to record that, in each session until
// it answers, and keeps the slot so long. That it asks is stored first. A process that
// starts without the answer does not commit or back up the workspace, and takes no
// command for it, until the assignments of its first session say where its backups go. The
// request names the repository that the job verified, by its registration.
package agent

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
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
	// Data is the agent's own: the assignments the controller sent, and what the host
	// holds.
	Data *agentstore.Store
	// Records asks the controller to record what a job did last, for a job that has to know
	// that it has. Nil is for operations that have none.
	Records *Records
	// Containers calls changed with a container's workspace folder when it may have changed,
	// and with "" when any may have, until ctx ends. Nil watches none.
	Containers func(ctx context.Context, changed func(folder string))
	// Binding reads what the binding of a workspace's current name holds, or what stands
	// for it when it has none. Nil reads none.
	Binding func(ctx context.Context, workspace string) (agentprotocol.Binding, error)
	// Operations are what a start-job can name.
	Operations Operations
	Interviews Interviews
	// Moves says what stops a move on this host's side. Nil takes part in none.
	Moves interface {
		Plan(ctx context.Context, p agentprotocol.PlanMove) (agentprotocol.PlanMoveResult, error)
	}
	// HandOver is what this install had registered and its controller has not settled yet, nil
	// for none.
	HandOver *HandOver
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
	// handOver is that of the Options until it is settled and what stops with it has ended.
	// stopping are those ends, once the answer is stored, which settled says. The sessions look
	// at the two one after another.
	handOver *HandOver
	settled  bool
	stopping []<-chan struct{}

	looks *looks
}

// New returns an agent that is not connected. ctx is that of its jobs: a session
// does not end what it began.
func New(ctx context.Context, opts Options) *Agent {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	a := &Agent{ctx: ctx, opts: opts, process: agentprotocol.NewID(), requests: agentsession.Requests{},
		commands: map[string]*command{}, answers: map[string]*answer{}, cancelled: map[string]bool{}, handOver: opts.HandOver}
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
	agentsession.Answers(a.requests, a.assign)
	agentsession.Answers(a.requests, a.planMove)
	a.looks = newLooks(a)
	if opts.Records != nil {
		opts.Records.of(a)
	}
	opts.Jobs.Watch(a.began, a.looks.await)
	return a
}

// Run keeps the agent's session with the controller that dial reaches until ctx
// ends, and returns when the last call of it has.
func (a *Agent) Run(ctx context.Context, dial agentsession.Dial) {
	looking, stop := context.WithCancel(ctx)
	defer stop()
	go a.looks.keep(looking)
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
	hello := agentprotocol.Hello{At: time.Now(), Host: a.describe(), ProcessID: a.process, Takeover: a.offers()}
	// The controller numbers its assignments above the ones that are stored here.
	_ = retry.Until(a.ctx, a.logged("reading which assignments the host has"), func(ctx context.Context) (err error) {
		if hello.AssignmentRevision, err = a.opts.Data.Revision(ctx); err != nil {
			return err
		}
		told, err := a.opts.Data.Told(ctx)
		a.looks.mu.Lock()
		defer a.looks.mu.Unlock()
		a.looks.told = told
		return err
	})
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

// describe is what the host is, with the GitHub Apps it has.
func (a *Agent) describe() agentprotocol.Host {
	host := a.opts.Host()
	a.looks.mu.Lock()
	host.WorkspaceRootProblem = problem(a.looks.problem)
	a.looks.mu.Unlock()
	if source := a.opts.HostRequests.Credentials; source != nil {
		for _, app := range source.AppChoices() {
			host.Credentials = append(host.Credentials, agentprotocol.Credential{GitHubApp: app.Name})
		}
	}
	return host
}

// logged returns a Retry's log of what is tried.
func (a *Agent) logged(what string) func(error) {
	return func(err error) { a.opts.Logf("menagerie: %s, which is tried again: %v", what, err) }
}
