package store

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/applied"
)

func TestAHostTakesANameAndKeepsWhatRefersToIt(t *testing.T) {
	s, ctx := open(t), t.Context()
	named := func(name, want string) {
		t.Helper()
		if got, err := s.NameOwnHost(ctx, name); err != nil || got != want {
			t.Fatalf("named %s, the host is %q, %v, not %q", name, got, err, want)
		}
	}
	named("alpha", "alpha")
	revision := int64(3)
	report := Report{State: StateRunning, ContainerID: "c", AppliedRevision: &revision}
	must(t, s.Update(ctx, func(tx *Tx) error {
		return errors.Join(tx.AddWorkspace("kept", "alpha"), tx.AddWorkspace("other", "host-a"), tx.SetReport("alpha", "kept", report), tx.SetJobRecord(JobRecord{Host: "alpha", Job: "job", Workspace: "kept"}))
	}), s.RecordAlert(ctx, Alert{"alpha", "job", "job-failed"}, "process"))
	named("alpha", "alpha")
	named("beta", "beta")
	// Another host has the name, so this one keeps its own.
	named("host-a", "beta")
	if host, err := s.Host(ctx, "kept"); err != nil || host != "beta" {
		t.Errorf("the workspace is on %q, %v", host, err)
	}
	if host, err := s.Host(ctx, "other"); err != nil || host != "host-a" {
		t.Errorf("another host's workspace is on %q, %v", host, err)
	}
	must(t, s.Update(ctx, func(tx *Tx) error {
		got, found, err := tx.Report("beta", "kept")
		if err != nil || !found || !reflect.DeepEqual(got, report) {
			t.Errorf("the report is %+v, %t, %v", got, found, err)
		}
		return nil
	}))
	if records, err := s.JobRecords(ctx); err != nil || !slices.Equal(records, []JobRecord{{Host: "beta", Job: "job", Workspace: "kept"}}) {
		t.Errorf("the records are %+v, %v", records, err)
	}
	if alerts, err := s.Alerts(ctx); err != nil || !slices.Equal(alerts, []Alert{{"beta", "job", "job-failed"}}) {
		t.Errorf("the alerts are %+v, %v", alerts, err)
	}
}

func TestAnOwnHostWhoseNameIsTakenIsLocal(t *testing.T) {
	s := open(t)
	if got, err := s.NameOwnHost(t.Context(), "host-a"); err != nil || got != LocalHost {
		t.Fatalf("the host is %q, %v", got, err)
	}
}

// Each number is above every one before it and above what the agent has.
func TestAssignmentsAreNumberedAboveWhatTheAgentHas(t *testing.T) {
	s, ctx := open(t), t.Context()
	for _, c := range []struct{ above, want int64 }{{0, 1}, {0, 2}, {40, 41}, {7, 42}} {
		must(t, s.Update(ctx, func(tx *Tx) error {
			if got, err := tx.NextRevision("host-a", c.above); err != nil || got != c.want {
				t.Errorf("above %d: %d, %v, not %d", c.above, got, err, c.want)
			}
			return nil
		}))
	}
	if err := s.Update(ctx, func(tx *Tx) error { _, err := tx.NextRevision("absent", 0); return err }); err == nil {
		t.Error("a host without data was given a number")
	}
}

func TestANameIsTakenOnTheHostsThatDoNotHaveIt(t *testing.T) {
	s, ctx := open(t), t.Context()
	must(t, s.Update(ctx, func(tx *Tx) error {
		return errors.Join(tx.AddWorkspace("alpha", "host-a"), tx.AddWorkspace("beta", "host-b"), tx.AddWorkspace("gamma", "host-a"),
			tx.SetReport("host-a", "alpha", Report{State: StateRunning}), tx.SetReport("host-b", "alpha", Report{State: StateNoContainer}),
			tx.SetReport("host-b", "beta", Report{State: StateStopped}), tx.SetReport("host-b", "gamma", Report{State: StateNoFolder, BoundNames: []string{"gamma"}}),
			tx.SetReport("host-b", "unknown", Report{Silent: true}))
	}))
	for host, want := range map[string][]string{"host-a": nil, "host-b": {"alpha"}} {
		must(t, s.Update(ctx, func(tx *Tx) error {
			if got, err := tx.NamesTaken(host); err != nil || !slices.Equal(got, want) {
				t.Errorf("%s: %v, %v, not %v", host, got, err, want)
			}
			return nil
		}))
	}
}

// The version last applied follows the record a host reports, by the one rule, and a
// record that says nothing new leaves what is known.
func TestTheAppliedVersionIsReadFromTheReportedRecord(t *testing.T) {
	const a, b, c = "a000000000000000000000000000000000000000", "b000000000000000000000000000000000000000", "c000000000000000000000000000000000000000"
	s, ctx := open(t), t.Context()
	kit, err := s.RegisterTemplate(ctx, Template{Name: "Kit", Address: "gh:example-org/kit", Source: "gh:example-org/kit", CurrentVersion: "1.1.0", CurrentTag: "1.1.0", CurrentCommit: b,
		CheckedAt: at, Versions: []Version{{Version: "1.0.0", Tag: "1.0.0", Commit: a}, {Version: "1.0.1", Tag: "1.0.1", Commit: a}, {Version: "1.1.0", Tag: "1.1.0", Commit: b}}})
	if err != nil {
		t.Fatal(err)
	}
	record := func(source, ref, commit string) applied.Record {
		return applied.Record{Source: "gh:example-org/" + source, Ref: ref, Commit: commit}
	}
	begin(t, s, "alpha", kit.ID, "")
	for _, step := range []struct {
		name   string
		record applied.Record
		want   AppliedVersion
	}{
		{"its create", record("kit", "1.0.0", a), AppliedVersion{Version: "1.0.0", Commit: a}},
		{"another version of the same commit", record("kit", "1.0.1", a), AppliedVersion{Version: "1.0.1", Commit: a}},
		{"an upgrade", record("kit", "1.1.0", b), AppliedVersion{Version: "1.1.0", Commit: b}},
		{"an edit to a commit without a tag", record("kit", "main", c), AppliedVersion{Commit: c}},
		{"another template", record("other", "1.0.0", a), AppliedVersion{}},
		{"back", record("kit", "1.1.0", b), AppliedVersion{Version: "1.1.0", Commit: b}},
	} {
		must(t, s.Update(ctx, func(tx *Tx) error { return tx.ReadRecord("alpha", step.record) }))
		if got, err := s.AppliedVersion(ctx, "alpha"); err != nil || got != step.want {
			t.Fatalf("%s: %+v, %v, not %+v", step.name, got, err, step.want)
		}
	}
	// The tag moved: the version was known before, and the same record keeps it.
	if _, err := s.RecordCheck(ctx, kit.ID, 0, []Version{{Version: "1.1.0", Tag: "1.1.0", Commit: c}}, at); err != nil {
		t.Fatal(err)
	}
	must(t, s.Update(ctx, func(tx *Tx) error { return tx.ReadRecord("alpha", record("kit", "1.1.0", b)) }))
	if got, err := s.AppliedVersion(ctx, "alpha"); err != nil || got != (AppliedVersion{Version: "1.1.0", Commit: b}) {
		t.Errorf("the same record after a tag moved gives %+v, %v", got, err)
	}
	// So does the first record of a workspace that an earlier release knew.
	begin(t, s, "beta", kit.ID, "")
	must(t, s.Update(ctx, func(tx *Tx) error {
		return errors.Join(tx.SetAppliedVersion("beta", AppliedVersion{Version: "1.1.0", Commit: b}), tx.ReadRecord("beta", record("kit", "1.1.0", b)))
	}))
	if got, err := s.AppliedVersion(ctx, "beta"); err != nil || got.Version != "1.1.0" {
		t.Errorf("the first record of a known version gives %+v, %v", got, err)
	}
}

// A workspace with no template joins the one its record names, whichever comes first.
func TestAWorkspaceJoinsTheTemplateOfItsRecord(t *testing.T) {
	const a = "a000000000000000000000000000000000000000"
	s, ctx := open(t), t.Context()
	early := applied.Record{Source: "gh:example-org/kit", Ref: "1.0.0", Commit: a}
	must(t, s.Update(ctx, func(tx *Tx) error {
		return errors.Join(tx.AddWorkspace("first", "host-a"), tx.AddWorkspace("later", "host-b"), tx.AddWorkspace("other", "host-a"),
			tx.ReadRecord("first", early), tx.ReadRecord("other", applied.Record{Source: "gh:example-org/other", Commit: a}))
	}))
	template := Template{Name: "Kit", Address: "gh:example-org/kit", Source: "gh:example-org/kit", CurrentVersion: "1.0.0", CurrentTag: "1.0.0", CurrentCommit: a, CheckedAt: at, Versions: []Version{{Version: "1.0.0", Tag: "1.0.0", Commit: a}}}
	if tried, err := s.TryRegisterTemplate(ctx, template); err != nil || !slices.Equal(tried.Workspaces, []string{"first"}) {
		t.Fatalf("a checked registration would join %v, %v", tried.Workspaces, err)
	}
	if id, _ := s.WorkspaceTemplate(ctx, "first"); id != "" {
		t.Fatalf("a checked registration joined %q", id)
	}
	if _, err := s.RegisterTemplate(ctx, template); err != nil {
		t.Fatal(err)
	}
	must(t, s.Update(ctx, func(tx *Tx) error { return tx.ReadRecord("later", early) }))
	for name, want := range map[string]AppliedVersion{"first": {Version: "1.0.0", Commit: a}, "later": {Version: "1.0.0", Commit: a}, "other": {}} {
		id, err := s.WorkspaceTemplate(ctx, name)
		if err != nil || (id == "kit") != (want.Version != "") {
			t.Errorf("%s has template %q, %v", name, id, err)
		}
		if got, err := s.AppliedVersion(ctx, name); err != nil || got != want {
			t.Errorf("%s has %+v, %v, not %+v", name, got, err, want)
		}
	}
}

// A name is one workspace's, on one host. A create names its job and the agent's
// process, and nothing takes the name while it has it.
func TestANameIsOneWorkspacesOnOneHost(t *testing.T) {
	s, ctx := open(t), t.Context()
	begun := func(c Create) error {
		return s.Update(ctx, func(tx *Tx) error { return tx.BeginCreate(c, "", "") })
	}
	first := Create{Workspace: "alpha", Host: "host-a", Job: "one", Process: "p"}
	must(t, begun(first))
	for _, host := range []string{"host-a", "host-b"} {
		if err := begun(Create{Workspace: "alpha", Host: host, Job: "two", Process: "q"}); !errors.Is(err, ErrExists) {
			t.Errorf("a second create, on %s: %v", host, err)
		}
	}
	if creates, err := s.Creates(ctx); err != nil || !slices.Equal(creates, []Create{first}) {
		t.Fatalf("the creates are %+v, %v", creates, err)
	}
	must(t, s.Update(ctx, func(tx *Tx) error { return errors.Join(tx.AddWorkspace("alpha", "host-b"), tx.EndCreate("alpha")) }))
	if host, err := s.Host(ctx, "alpha"); err != nil || host != "host-a" {
		t.Errorf("the workspace is on %q, %v", host, err)
	}
	if creates, err := s.Creates(ctx); err != nil || len(creates) != 0 {
		t.Errorf("an ended create is still one: %+v, %v", creates, err)
	}
	if err := begun(Create{Workspace: "alpha", Host: "host-a"}); !errors.Is(err, ErrExists) {
		t.Errorf("a create of a workspace that is there: %v", err)
	}
	must(t, s.Update(ctx, func(tx *Tx) error { return tx.RemoveWorkspace("alpha") }), begun(Create{Workspace: "alpha", Host: "host-b"}))
}

func TestAChangeIsToldOnceItIsThere(t *testing.T) {
	s, ctx := open(t), t.Context()
	told := 0
	s.Watch(func() { told++ })
	if _, err := s.Exists(ctx, "alpha"); err != nil || told != 0 {
		t.Fatalf("a look told of a change: %v", err)
	}
	must(t, s.AddHost(ctx, "host-c"))
	if told != 1 {
		t.Fatalf("a change was told %d times", told)
	}
	must(t, s.AddHost(ctx, "host-c"))
	if told != 1 {
		t.Fatalf("a change that changed nothing was told: %d", told)
	}
}
