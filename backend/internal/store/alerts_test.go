package store

import (
	"context"
	"testing"
)

func TestAnAlertIsKnownForItsHostsJobAndKind(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	sent := func(host, job, event string, want bool) {
		t.Helper()
		if got, err := s.AlertSent(ctx, host, job, event); err != nil || got != want {
			t.Errorf("%s %s %s: %v, %v", host, job, event, got, err)
		}
	}
	record := func(host, job, event string) {
		t.Helper()
		if err := s.RecordAlert(ctx, host, job, event); err != nil {
			t.Fatal(err)
		}
	}
	sent("host-a", "j1", "job-failed", false)
	record("host-a", "j1", "job-failed")
	record("host-a", "j1", "job-failed")
	sent("host-a", "j1", "job-failed", true)
	sent("host-a", "j1", "job-long-running", false)
	sent("host-a", "j2", "job-failed", false)
	sent("host-b", "j1", "job-failed", false)
	record("host-a", "j2", "job-failed")
	record("host-b", "j1", "job-failed")
	if err := s.KeepAlerts(ctx, "host-a", []string{"j2", "j3"}); err != nil {
		t.Fatal(err)
	}
	sent("host-a", "j1", "job-failed", false)
	sent("host-a", "j2", "job-failed", true)
	sent("host-b", "j1", "job-failed", true)
}
