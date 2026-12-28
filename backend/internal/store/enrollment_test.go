package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// What refers to a host goes with it, and a workspace keeps it there.
func TestAHostIsRemovedWithWhatItSaid(t *testing.T) {
	s, ctx := open(t), t.Context()
	must(t, s.Update(ctx, func(tx *Tx) error {
		return errors.Join(tx.SetKey("host-c", "SHA256:one"), tx.AddWorkspace("alpha", "host-c"), tx.SetReport("host-c", "alpha", Report{State: StateRunning}),
			tx.SetJobRecord(JobRecord{Host: "host-c", Job: "job", Workspace: "alpha"}))
	}), s.RecordAlert(ctx, Alert{"host-c", "job", "job-failed"}, "process"))
	if err := s.Update(ctx, func(tx *Tx) error { return tx.RemoveHost("host-c") }); err == nil {
		t.Fatal("a host with a workspace was removed")
	}
	must(t, s.Update(ctx, func(tx *Tx) error { return errors.Join(tx.RemoveWorkspace("alpha"), tx.RemoveHost("host-c")) }))
	must(t, s.Update(ctx, func(tx *Tx) error {
		if _, found, err := tx.Enrolled("host-c"); err != nil || found {
			t.Errorf("the host is there: %t, %v", found, err)
		}
		if reports, err := tx.ReportsBy("host-c"); err != nil || len(reports) != 0 {
			t.Errorf("its reports are %v, %v", reports, err)
		}
		return nil
	}))
	if records, err := s.JobRecords(ctx); err != nil || len(records) != 0 {
		t.Errorf("its records are %v, %v", records, err)
	}
	if alerts, err := s.Alerts(ctx); err != nil || len(alerts) != 0 {
		t.Errorf("its alerts are %v, %v", alerts, err)
	}
}

// A host has one key, another takes its place with what is known of the host but for the
// version of the protocol that the agent before spoke. The controller's own has none.
func TestAKeyTakesThePlaceOfAnother(t *testing.T) {
	s, ctx := open(t), t.Context()
	at, is := time.Date(2026, 11, 18, 12, 0, 0, 5, time.UTC), Described{MenagerieVersion: "1.2.3", Architecture: "arm64", FreeBytes: 9}
	must(t, s.Update(ctx, func(tx *Tx) error {
		return errors.Join(tx.SetKey("host-c", "SHA256:one"), tx.Describe("host-c", is), tx.SetReportedAt("host-c", at), tx.SetProtocol("host-c", 7))
	}))
	host := func() (h Host) {
		t.Helper()
		must(t, s.Update(ctx, func(tx *Tx) (err error) { h, _, err = tx.Enrolled("host-c"); return err }))
		return h
	}
	if got, want := host(), (Host{Name: "host-c", Key: "SHA256:one", Protocol: 7, Described: &is, ReportedAt: at}); !reflect.DeepEqual(got, want) {
		t.Errorf("the host is %+v, not %+v", got, want)
	}
	must(t, s.Update(ctx, func(tx *Tx) error { return tx.SetKey("host-c", "SHA256:two") }))
	if got, want := host(), (Host{Name: "host-c", Key: "SHA256:two", Described: &is, ReportedAt: at}); !reflect.DeepEqual(got, want) {
		t.Errorf("with another key the host is %+v, not %+v", got, want)
	}
	must(t, s.Update(ctx, func(tx *Tx) error { return errors.Join(tx.SetProtocol("host-c", 7), tx.Describe("host-c", is)) }))
	if got := host(); got.Protocol != 0 {
		t.Errorf("a host that has said what it is speaks version %d", got.Protocol)
	}
	if _, err := s.NameOwnHost(ctx, "own"); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(ctx, func(tx *Tx) error { return tx.SetKey("own", "SHA256:one") }); err == nil {
		t.Error("the controller's own host has a key")
	}
	// Once it has an agent of its own it is as any other, and the data keep that it was the own one.
	was := func(name string, want bool) {
		t.Helper()
		must(t, s.Update(ctx, func(tx *Tx) error {
			if h, _, err := tx.Enrolled(name); err != nil || h.Own || h.WasOwn != want {
				t.Errorf("%s is %+v, %v", name, h, err)
			}
			return nil
		}))
	}
	for _, key := range []string{"SHA256:three", "SHA256:four"} {
		for _, name := range []string{"own", "host-c"} {
			must(t, s.Update(ctx, func(tx *Tx) error { return errors.Join(tx.EndOwn(name), tx.SetKey(name, key)) }))
		}
		was("own", true)
		was("host-c", false)
	}
	must(t, s.Update(ctx, func(tx *Tx) error { return errors.Join(tx.RemoveHost("own"), tx.SetKey("own", "SHA256:five")) }))
	was("own", false)
}

// What relies on the answer of an agent is stored only while the agent speaks for its host.
func TestNothingIsStoredOnTheWordOfAnAgentThatIsRetired(t *testing.T) {
	change := func(tx *Tx) error { return tx.AddWorkspace("alpha", "host-a") }
	for name, c := range map[string]struct {
		relies func(ctx context.Context)
		then   func(tx *Tx) error
		stored bool
	}{
		"nobody was asked":         {func(context.Context) {}, nil, true},
		"it speaks for its host":   {func(ctx context.Context) { Rely(ctx, "host-c", "SHA256:one") }, nil, true},
		"it has no key":            {func(ctx context.Context) { Rely(ctx, "host-b", "") }, nil, true},
		"its key was replaced":     {func(ctx context.Context) { Rely(ctx, "host-c", "SHA256:one") }, func(tx *Tx) error { return tx.SetKey("host-c", "SHA256:two") }, false},
		"its host was removed":     {func(ctx context.Context) { Rely(ctx, "host-c", "SHA256:one") }, func(tx *Tx) error { return tx.RemoveHost("host-c") }, false},
		"one of two was removed":   {func(ctx context.Context) { Rely(ctx, "host-b", ""); Rely(ctx, "host-c", "SHA256:one") }, func(tx *Tx) error { return tx.RemoveHost("host-c") }, false},
		"another host was removed": {func(ctx context.Context) { Rely(ctx, "host-c", "SHA256:one") }, func(tx *Tx) error { return tx.RemoveHost("host-b") }, true},
		"its host is there again":  {func(ctx context.Context) { Rely(ctx, "host-c", "SHA256:one") }, func(tx *Tx) error { return errors.Join(tx.RemoveHost("host-c"), tx.SetKey("host-c", "SHA256:two")) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			must(t, s.Update(t.Context(), func(tx *Tx) error { return tx.SetKey("host-c", "SHA256:one") }))
			ctx := Relying(t.Context())
			within, cancel := context.WithTimeout(ctx, time.Minute)
			c.relies(within)
			cancel()
			if c.then != nil {
				must(t, s.Update(t.Context(), c.then))
			}
			if err := s.Update(ctx, change); (err == nil) != c.stored || err != nil && !errors.Is(err, ErrRetired) {
				t.Errorf("stored with %v", err)
			}
			if there, err := s.Exists(context.WithoutCancel(ctx), "alpha"); err != nil || there != c.stored {
				t.Errorf("then it is there: %t, %v", there, err)
			}
			// Someone else's change relies on nobody.
			must(t, s.Update(t.Context(), func(tx *Tx) error { return tx.AddWorkspace("beta", "host-a") }))
		})
	}
	Rely(t.Context(), "host-c", "SHA256:one") // It is no error where nothing is stored.
}
