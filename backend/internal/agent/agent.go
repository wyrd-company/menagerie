// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
// ---

// Package agent is the agent's side of a session with the controller: it says
// what its host is and answers the controller's requests on it.
package agent

import (
	"context"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
)

// Options compose an Agent.
type Options struct {
	HostRequests HostRequests
	// Host is asked for what the host is before each session.
	Host func() agentprotocol.Host
	// Logf, when not nil, gets one line for each change of the connection.
	Logf func(format string, args ...any)
}

// Agent runs what the controller asks for on this host.
type Agent struct {
	opts Options
	// process names this process of the agent to the controller.
	process string
	// requests has the function of each kind of request the controller makes.
	requests agentsession.Requests
}

// New returns an agent that is not connected.
func New(opts Options) *Agent {
	a := &Agent{opts: opts, process: agentprotocol.NewID(), requests: agentsession.Requests{}}
	// Each kind of request gets its function here.
	agentsession.Answers(a.requests, a.pairingToken)
	agentsession.Answers(a.requests, a.policies)
	agentsession.Answers(a.requests, a.credentials)
	agentsession.Answers(a.requests, a.readTemplateAddress)
	agentsession.Answers(a.requests, a.checkTemplate)
	agentsession.Answers(a.requests, a.checkBackupRepository)
	return a
}

// Run keeps the agent's session with the controller that dial reaches until ctx
// ends, and returns when the last call of it has.
func (a *Agent) Run(ctx context.Context, dial agentsession.Dial) {
	agentsession.Run(ctx, agentsession.AgentOptions{
		Dial:  dial,
		Hello: a.hello,
		Handler: agentsession.Handler{
			Answer: a.requests.Answer,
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
	return agentprotocol.Hello{Host: host, ProcessID: a.process}
}
