package registry

import (
	"context"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
)

type testHosts struct {
	*controller.Controller
	agent AgentChecks
}

func newTestHosts(t *testing.T, service TemplateService) *testHosts {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan struct{}, 1)
	c := controller.New(ctx, controller.Options{
		Version:       "1.0.0",
		WorkspaceHost: func(context.Context, string) (string, error) { return "local", nil },
		Started:       func(context.Context, *agentsession.Session) { ready <- struct{}{} },
	})
	fixture := &testHosts{Controller: c, agent: AgentChecks{Templates: service}}
	requests := agentsession.Requests{}
	agentsession.Answers(requests, func(ctx context.Context, _ *agentsession.Session, p agentprotocol.ReadTemplateAddress) (agentprotocol.ReadTemplateAddressResult, error) {
		return fixture.agent.ReadAddress(ctx, p)
	})
	agentsession.Answers(requests, func(ctx context.Context, _ *agentsession.Session, p agentprotocol.CheckTemplate) (agentprotocol.CheckTemplateResult, error) {
		return fixture.agent.CheckTemplate(ctx, p)
	})
	agentsession.Answers(requests, func(context.Context, *agentsession.Session, agentprotocol.Credentials) (agentprotocol.CredentialsResult, error) {
		return agentprotocol.CredentialsResult{
			GitHubApps: []agentprotocol.GitHubAppChoice{{Name: "sample-org"}, {Name: "sample-other"}},
			SSHKeys:    []agentprotocol.SSHKeyChoice{{PublicKey: sampleKey}},
		}, nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		agentsession.Run(ctx, agentsession.AgentOptions{Dial: c.Pipe("local"), Handler: agentsession.Handler{Answer: requests.Answer}, Hello: func() agentprotocol.Hello {
			return agentprotocol.Hello{ProcessID: agentprotocol.NewID(), Host: agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "amd64", WorkspaceRoot: "/workspaces", Credentials: []agentprotocol.Credential{{GitHubApp: "sample-org"}, {GitHubApp: "sample-other"}}}}
		}})
	}()
	t.Cleanup(func() { cancel(); <-done; c.Wait() })
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the registry agent did not connect")
	}
	return fixture
}
