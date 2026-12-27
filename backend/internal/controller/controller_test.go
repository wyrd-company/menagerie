package controller

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

func TestAskReachesTheAgentAndSaysWhenThereIsNone(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	data, err := store.Open(filepath.Join(t.TempDir(), "menagerie.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	c, err := New(ctx, Options{Version: "1.0.0", HostOf: func(string) string { return "host-a" }, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Ask(ctx, c, "host-a", agentprotocol.Policies{}); !errors.Is(err, ErrOffline) {
		t.Fatalf("without an agent: %v", err)
	}
	a := agent.New(ctx, agent.Options{Jobs: jobs.NewManager(ctx, jobs.Options{}), Host: func() agentprotocol.Host {
		return agentprotocol.Host{MenagerieVersion: "1.0.0", Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}
	}})
	ended := make(chan struct{})
	go func() { defer close(ended); a.Run(ctx, c.Pipe("host-a")) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		_, err := Ask(ctx, c, "host-a", agentprotocol.Policies{})
		if err == nil {
			break
		}
		if !errors.Is(err, ErrOffline) || time.Now().After(deadline) {
			t.Fatalf("with a connected agent: %v", err)
		}
	}
	stop()
	<-ended
	c.Wait()
}
