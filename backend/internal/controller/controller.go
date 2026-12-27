// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
// ---

// Package controller is the controller's side of the sessions with its agents:
// what the workspace API asks of a host, and what it knows of each.
package controller

import (
	"context"
	"errors"
	"sync"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
)

// ErrOffline means that a host's agent is not connected, or that its session
// ended before a request that is not made again was answered.
var ErrOffline = errors.New("the host is not connected")

// Options compose a Controller.
type Options struct {
	// WorkspaceHost locates a workspace for requests that need its own host.
	WorkspaceHost func(context.Context, string) (string, error)
	// Started is called after a host's session can carry requests.
	Started func(context.Context, *agentsession.Session)
	// Version is Menagerie's version, which the agents are told.
	Version string
	// Logf, when not nil, gets one line for each session that starts or ends.
	Logf func(format string, args ...any)
}

// Controller is the controller's side of the sessions of all hosts.
type Controller struct {
	workspaceHost   func(context.Context, string) (string, error)
	sessions        *agentsession.Controller
	credentialsMu   sync.Mutex
	lastCredentials map[string]agentprotocol.CredentialsResult
	// requests has the function of each kind of request an agent makes.
	requests agentsession.Requests
}

// New returns a Controller no agent is connected to. When ctx ends, every
// session does and no other starts.
func New(ctx context.Context, opts Options) *Controller {
	c := &Controller{requests: agentsession.Requests{}, workspaceHost: opts.WorkspaceHost, lastCredentials: map[string]agentprotocol.CredentialsResult{}}
	// Each kind of request gets its function here.
	c.sessions = agentsession.NewController(ctx, agentsession.ControllerOptions{
		Version: opts.Version,
		Handler: agentsession.Handler{
			Answer:  c.requests.Answer,
			Started: opts.Started,
		},
		Logf: opts.Logf,
	})
	return c
}

// Pipe reaches the controller for the agent in this process, which is on host.
func (c *Controller) Pipe(host string) agentsession.Dial { return c.sessions.Pipe(host) }

// Wait waits, after the Controller's context ended, until every session has.
func (c *Controller) Wait() { c.sessions.Wait() }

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
