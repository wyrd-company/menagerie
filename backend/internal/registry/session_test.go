package registry

import (
	"context"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templatecheck"
)

type testHosts struct {
	*controller.Controller
	agent templatecheck.Checks
	// answering is called before the agent says what a check found, nil for nothing.
	answering func()
}

func newTestHosts(t *testing.T, data *store.Store, service templatecheck.TemplateService) *testHosts {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	if err := data.AddHost(ctx, "local"); err != nil {
		t.Fatal(err)
	}
	c, err := controller.New(ctx, controller.Options{
		Version: "1.0.0", Data: data,
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &testHosts{Controller: c, agent: templatecheck.Checks{Templates: service}}
	requests := agentsession.Requests{}
	agentsession.Answers(requests, func(_ context.Context, _ *agentsession.Session, p agentprotocol.Assign) (agentprotocol.AssignResult, error) {
		return agentprotocol.AssignResult{Revision: p.Revision}, nil
	})
	agentsession.Answers(requests, func(ctx context.Context, _ *agentsession.Session, p agentprotocol.ReadTemplateAddress) (agentprotocol.ReadTemplateAddressResult, error) {
		return fixture.agent.ReadAddress(ctx, p)
	})
	agentsession.Answers(requests, func(ctx context.Context, _ *agentsession.Session, p agentprotocol.CheckTemplate) (agentprotocol.CheckTemplateResult, error) {
		if fixture.answering != nil {
			fixture.answering()
		}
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
	opened, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if err := c.AwaitHost(opened, "local"); err != nil {
		t.Fatalf("the registry agent did not connect: %v", err)
	}
	return fixture
}
