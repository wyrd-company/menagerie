package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

func TestAskReachesTheAgentAndSaysWhenThereIsNone(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	c := New(ctx, Options{Version: "1.0.0"})
	if _, err := Ask(ctx, c, "host-a", agentprotocol.Policies{}); !errors.Is(err, ErrOffline) {
		t.Fatalf("without an agent: %v", err)
	}
	a := agent.New(agent.Options{Host: func() agentprotocol.Host {
		return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}
	}})
	ended := make(chan struct{})
	go func() { defer close(ended); a.Run(ctx, c.Pipe("host-a")) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		_, err := Ask(ctx, c, "host-a", agentprotocol.Policies{})
		var refused *agentprotocol.Error
		if errors.As(err, &refused) {
			break
		}
		if !errors.Is(err, ErrOffline) || time.Now().After(deadline) {
			t.Fatalf("with an agent that does not answer policies: %v", err)
		}
	}
	stop()
	<-ended
	c.Wait()
}
