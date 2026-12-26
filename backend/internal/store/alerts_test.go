package store

import (
	"context"
	"testing"
)

func TestAnAlertIsRecordedOnceForEachJob(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	record := func(host, job, event string, want bool) {
		t.Helper()
		if first, err := s.RecordAlert(ctx, host, job, event); err != nil || first != want {
			t.Errorf("%s %s %s: %v, %v", host, job, event, first, err)
		}
	}
	record("host-a", "j1", "job-failed", true)
	record("host-a", "j1", "job-failed", false)
	record("host-a", "j1", "job-long-running", true)
	record("host-a", "j2", "job-failed", true)
	record("host-b", "j1", "job-failed", true)
	if err := s.KeepAlerts(ctx, "host-a", []string{"j2", "j3"}); err != nil {
		t.Fatal(err)
	}
	record("host-a", "j1", "job-failed", true)
	record("host-a", "j2", "job-failed", false)
	record("host-b", "j1", "job-failed", false)
}
