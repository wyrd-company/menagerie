package store

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestAnAlertIsKnownForItsHostsJobAndKind(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	sent := func(host, job, event string, want bool) {
		t.Helper()
		recorded, err := s.Alerts(ctx)
		if got := slices.Contains(recorded, Alert{host, job, event}); err != nil || got != want {
			t.Errorf("%s %s %s: %v, %v", host, job, event, got, err)
		}
	}
	record := func(host, job, process, event string) {
		t.Helper()
		if err := s.RecordAlert(ctx, Alert{host, job, event}, process); err != nil {
			t.Fatal(err)
		}
	}
	sent("host-a", "j1", "job-failed", false)
	record("host-a", "j1", "before", "job-failed")
	record("host-a", "j1", "before", "job-failed")
	sent("host-a", "j1", "job-failed", true)
	sent("host-a", "j1", "job-long-running", false)
	sent("host-a", "j2", "job-failed", false)
	sent("host-b", "j1", "job-failed", false)
	record("host-a", "j2", "now", "job-failed")
	record("host-b", "j1", "before", "job-failed")
	if err := s.KeepJobs(ctx, "host-a", "", "now"); err != nil {
		t.Fatal(err)
	}
	sent("host-a", "j1", "job-failed", false)
	sent("host-a", "j2", "job-failed", true)
	sent("host-b", "j1", "job-failed", true)
}

// An agent whose key was retired forgets nothing of its host's jobs.
func TestOnlyWhoSpeaksForAHostForgetsItsJobs(t *testing.T) {
	s, ctx := open(t), t.Context()
	must(t, s.Update(ctx, func(tx *Tx) error {
		return errors.Join(tx.SetKey("host-c", "SHA256:two"), tx.SetJobRecord(JobRecord{Host: "host-c", Job: "job", Process: "second", Workspace: "alpha"}))
	}), s.RecordAlert(ctx, Alert{"host-c", "job", "job-failed"}, "second"))
	left := func() int {
		t.Helper()
		alerts, err := s.Alerts(ctx)
		must(t, err)
		records, err := s.JobRecords(ctx)
		must(t, err)
		return len(alerts) + len(records)
	}
	must(t, s.KeepJobs(ctx, "host-c", "SHA256:one", "first"))
	if got := left(); got != 2 {
		t.Errorf("a retired agent leaves %d records", got)
	}
	must(t, s.KeepJobs(ctx, "host-c", "SHA256:two", "third"))
	if got := left(); got != 0 {
		t.Errorf("the host's own agent leaves %d records", got)
	}
}
