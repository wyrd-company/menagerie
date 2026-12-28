package controller_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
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
	if err := data.AddHost(ctx, "host-a"); err != nil {
		t.Fatal(err)
	}
	c, err := controller.New(ctx, controller.Options{Version: "1.0.0", Data: data})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controller.Ask(ctx, c, "host-a", agentprotocol.Policies{}); !errors.Is(err, controller.ErrOffline) {
		t.Fatalf("without an agent: %v", err)
	}
	opts := agent.Options{Jobs: jobs.NewManager(ctx, jobs.Options{})}
	controllertest.Complete(t, &opts)
	a := agent.New(ctx, opts)
	ended := make(chan struct{})
	go func() { defer close(ended); a.Run(ctx, c.Pipe("host-a")) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		_, err := controller.Ask(ctx, c, "host-a", agentprotocol.Policies{})
		if err == nil {
			break
		}
		if !errors.Is(err, controller.ErrOffline) || time.Now().After(deadline) {
			t.Fatalf("with a connected agent: %v", err)
		}
	}
	stop()
	<-ended
	a.Wait()
	c.Wait()
}
