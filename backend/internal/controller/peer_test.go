package controller_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
)

// peer is an agent that says only what the test has it say, and answers a
// request when the test does. What it knows of its jobs is in its hello.
type peer struct {
	*rig
	network *controllertest.Network
	hello   agentprotocol.Hello
	// clock is how far its clock is ahead of the controller's.
	clock   time.Duration
	session *agentsession.Session
	asked   chan *asking
	// quiet answers by itself what the tests of the table do not look at: a
	// job-events, with no event, and an apply-policies, as busy, which tried
	// counts.
	quiet bool
	tried atomic.Int64
	// assigned is what it stored last.
	assigned agentprotocol.Assign
	// offers are the credentials of its host.
	offers agentprotocol.CredentialsResult
	// assigns answers an assign, nil for as the agent does that stores it.
	assigns func(p agentprotocol.Assign) (agentprotocol.Result, error)
}

// asking is a request of the controller that waits for its answer.
type asking struct {
	params agentprotocol.Params
	answer chan func() (agentprotocol.Result, error)
}

// peerOn connects a peer on host and disconnects it when the test ends.
func (r *rig) peerOn(host string) *peer {
	r.Helper()
	p := &peer{rig: r, network: &controllertest.Network{Name: host}, asked: make(chan *asking, 16)}
	p.hello = agentprotocol.Hello{ProcessID: agentprotocol.NewID(), Host: agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}}
	if err := r.data.AddHost(r.Context(), host); err != nil {
		r.Fatal(err)
	}
	p.network.Reach(r.hosts)
	ctx, end := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		agentsession.Run(ctx, agentsession.AgentOptions{
			Dial: p.network.Dial, Logf: r.Logf,
			Hello: func() agentprotocol.Hello {
				p.hello.At = time.Now().Add(p.clock)
				return p.hello
			},
			Handler: agentsession.Handler{
				Started: func(_ context.Context, s *agentsession.Session) { p.session = s },
				Answer: func(ctx context.Context, _ *agentsession.Session, params agentprotocol.Params) (agentprotocol.Result, error) {
					if assign, ok := params.(agentprotocol.Assign); ok {
						if p.assigns != nil {
							return p.assigns(assign)
						}
						p.assigned = assign
						return agentprotocol.AssignResult{Revision: assign.Revision}, nil
					}
					if _, ok := params.(agentprotocol.Credentials); ok {
						p.mu.Lock()
						defer p.mu.Unlock()
						if p.mute {
							return nil, errors.New("not said in this test")
						}
						return p.offers, nil
					}
					if p.quiet {
						switch params := params.(type) {
						case agentprotocol.JobEvents:
							return agentprotocol.JobEventsResult{LastEventID: params.After}, nil
						case agentprotocol.StartJob:
							if params.Operation == agentprotocol.OperationApplyPolicies {
								p.tried.Add(1)
								return nil, &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: agentprotocol.NewID()}
							}
						}
					}
					a := &asking{params, make(chan func() (agentprotocol.Result, error), 1)}
					p.asked <- a
					select {
					case answer := <-a.answer:
						return answer()
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				},
			},
		})
	}()
	r.stopPeers = append(r.stopPeers, func() { end(); <-ended })
	p.waits()
	return p
}

// records asks the controller to record a repository.
func (p *peer) records(params agentprotocol.RecordBackupRepository) (agentprotocol.RecordBackupRepositoryResult, error) {
	return agentsession.Call(p.Context(), p.session, params)
}

// waits waits until the peer has connected.
func (p *peer) waits() {
	p.Helper()
	synctest.Wait()
	p.network.Restore()
	ctx, cancel := context.WithTimeout(p.Context(), 5*time.Minute)
	defer cancel()
	if err := p.hosts.AwaitHost(ctx, p.network.Name); err != nil {
		p.Fatal("the peer does not connect:", err)
	}
	synctest.Wait()
}

// cut ends the connection. The requests that waited are gone.
func (p *peer) cut() {
	p.network.Cut()
	synctest.Wait()
	for len(p.asked) > 0 {
		<-p.asked
	}
}

// returns connects the peer again, whose process now knows these jobs.
func (p *peer) returns(jobs ...agentprotocol.Job) {
	p.Helper()
	p.cut()
	p.hello.Jobs = jobs
	p.waits()
}

// restarts ends the peer's process and connects another, which knows no job.
func (p *peer) restarts() {
	p.Helper()
	p.cut()
	p.hello.ProcessID = agentprotocol.NewID()
	p.returns()
}

// slowly keeps the writer of the session, with two other lines, until over is called.
func (p *peer) slowly() (over func()) {
	over = p.network.Hold()
	for range 2 {
		go func() { _, _ = controller.Ask(p.Context(), p.hosts, p.network.Name, agentprotocol.Policies{}) }()
		synctest.Wait()
	}
	return over
}

// any is the request that waits.
func (p *peer) any() (agentprotocol.Params, *asking) {
	p.Helper()
	synctest.Wait()
	select {
	case a := <-p.asked:
		return a.params, a
	default:
		p.Fatal("asked for nothing")
		return nil, nil
	}
}

// next is the request that waits, of the type a test expects.
func next[P agentprotocol.Params](p *peer) (P, *asking) {
	p.Helper()
	synctest.Wait()
	var none P
	select {
	case a := <-p.asked:
		params, ok := a.params.(P)
		if !ok {
			p.Fatalf("asked for %s, not %s", a.params.Method(), none.Method())
		}
		return params, a
	default:
		p.Fatalf("not asked for %s", none.Method())
		return none, nil
	}
}

func (a *asking) with(result agentprotocol.Result, err error) {
	a.answer <- func() (agentprotocol.Result, error) { return result, err }
	synctest.Wait()
}

// idle checks that nothing is asked.
func (p *peer) idle() {
	p.Helper()
	synctest.Wait()
	if len(p.asked) > 0 {
		p.Errorf("asked for %s", (<-p.asked).params.Method())
	}
}

const (
	running = `{"state":"running","phase":"","deadline":null,"limit":null}`
	waiting = `{"state":"waiting-for-answers","phase":"interview","deadline":null,"limit":null}`
	line    = `{"text":"building"}`
)

func result(state, kind string) string {
	if kind == "" {
		return fmt.Sprintf(`{"state":%q,"error":null}`, state)
	}
	return fmt.Sprintf(`{"state":%q,"error":{"kind":%q,"message":"m"}}`, state, kind)
}

// tells sends an event of a job, at the peer's present time.
func (p *peer) tells(job, workspace, operation string, id int64, kind, data string) {
	p.Helper()
	p.tellsAt(time.Now().Add(p.clock), job, workspace, operation, id, kind, data)
}

func (p *peer) tellsAt(at time.Time, job, workspace, operation string, id int64, kind, data string) {
	p.Helper()
	if err := p.session.Send(p.Context(), agentprotocol.JobEvent{JobID: job, Workspace: workspace, Operation: operation,
		Event: agentprotocol.Event{ID: id, At: at, Type: kind, Data: json.RawMessage(data)}}); err != nil {
		p.Error(err)
	}
	synctest.Wait()
}
