package agentstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "state", "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// rows counts those of a query.
func rows(t *testing.T, s *Store, query string) (n int) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT count(*) FROM (` + query + `)`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func must(t *testing.T, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

func TestOpenCreatesAPrivateDatabaseAndRefusesANewerOne(t *testing.T) {
	s := open(t)
	for path, want := range map[string]os.FileMode{s.Path(): 0o600, filepath.Dir(s.Path()): 0o700} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v", path, info.Mode().Perm(), err)
		}
	}
	if _, err := s.db.Exec(`PRAGMA user_version = 999`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())
	if _, err := Open(s.Path()); !errors.Is(err, ErrNewer) {
		t.Fatalf("a newer schema opened: %v", err)
	}
}

func assigned(workspace, repository string) agentprotocol.Assignment {
	return agentprotocol.Assignment{Workspace: workspace, WorkspaceID: "first-" + workspace, Role: agentprotocol.RoleActive, SelectionImported: true, SelectionRevision: 1,
		Policies: []string{"ssh"}, Values: map[string]string{}, BackupRepository: &agentprotocol.BackupRepository{ID: repository, URL: "https://git.example.invalid/" + repository + ".git"}}
}

// A document replaces the one before, and one that is not newer changes nothing.
func TestTheNewestAssignmentsReplaceTheOnesBefore(t *testing.T) {
	s, ctx := open(t), t.Context()
	must(t, s.Found(ctx, "alpha"), s.Found(ctx, "beta"), s.Found(ctx, "gamma"))
	for _, c := range []struct {
		revision    int64
		assignments []agentprotocol.Assignment
		stored      int64
		added       []string
		has         map[string]string
	}{
		{4, []agentprotocol.Assignment{assigned("alpha", "one"), assigned("beta", "one")}, 4, []string{"alpha", "beta"}, map[string]string{"alpha": "one", "beta": "one"}},
		{4, []agentprotocol.Assignment{assigned("alpha", "other")}, 4, nil, map[string]string{"alpha": "one", "beta": "one"}},
		{3, nil, 4, nil, map[string]string{"alpha": "one", "beta": "one"}},
		{6, []agentprotocol.Assignment{assigned("alpha", "two"), assigned("gamma", "two")}, 6, []string{"gamma"}, map[string]string{"alpha": "two", "gamma": "two"}},
	} {
		stored, added, err := s.Assign(ctx, c.revision, c.assignments, "process")
		if err != nil || stored != c.stored || !slices.Equal(added, c.added) {
			t.Fatalf("revision %d: stored %d, added %v, %v", c.revision, stored, added, err)
		}
		if revision, err := s.Revision(ctx); err != nil || revision != c.stored {
			t.Errorf("revision %d: the agent has %d, %v", c.revision, revision, err)
		}
		for _, name := range []string{"alpha", "beta", "gamma"} {
			a, err := s.Assignment(ctx, name)
			switch want, ok := c.has[name]; {
			case !ok && !errors.Is(err, ErrNotAssigned):
				t.Errorf("revision %d: %s is %+v, %v", c.revision, name, a, err)
			case ok && (err != nil || a.BackupRepository.ID != want):
				t.Errorf("revision %d: %s is %+v, %v, not with %s", c.revision, name, a, err, want)
			}
		}
	}
}

// What a job named stays, whatever assignment is stored or comes after it, until the
// workspace goes. The controller's own key and values win.
func TestWhatAJobNamesOutlivesTheAssignments(t *testing.T) {
	s, ctx := open(t), t.Context()
	must(t, s.Found(ctx, "alpha"))
	command := assigned("alpha", "one")
	command.Values = map[string]string{"team": "crew"}
	named, err := s.NameFor(ctx, command, []string{"team", "account"}, "workspaces/alpha")
	want := map[string]string{"team": "crew", "account": "alpha"}
	if err != nil || *named.XolotlKey != "workspaces/alpha" || !reflect.DeepEqual(named.Values, want) {
		t.Fatalf("named %+v, %v", named, err)
	}
	// An older document that was still on its way.
	if _, _, err := s.Assign(ctx, 2, []agentprotocol.Assignment{assigned("alpha", "one")}, "process"); err != nil {
		t.Fatal(err)
	}
	if a, err := s.Assignment(ctx, "alpha"); err != nil || a.XolotlKey == nil || *a.XolotlKey != "workspaces/alpha" || !reflect.DeepEqual(a.Values, want) {
		t.Fatalf("after an older document: %+v, %v", a, err)
	}
	again, err := s.NameFor(ctx, assigned("alpha", "one"), []string{"account"}, "other/alpha")
	if err != nil || *again.XolotlKey != "workspaces/alpha" || !reflect.DeepEqual(again.Values, want) {
		t.Fatalf("named again: %+v, %v", again, err)
	}
	mine, err := s.Named(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	has := assigned("alpha", "one")
	if key, value := mine.Lacks(has); !key || !value {
		t.Errorf("an assignment without them lacks key %t and values %t", key, value)
	}
	if key, value := mine.Lacks(mine.With(has)); key || value {
		t.Errorf("an assignment with them lacks key %t and values %t", key, value)
	}
	key := "elsewhere/alpha"
	has.XolotlKey, has.Values = &key, map[string]string{"team": "theirs"}
	if a := mine.With(has); *a.XolotlKey != key || !reflect.DeepEqual(a.Values, map[string]string{"team": "theirs", "account": "alpha"}) {
		t.Errorf("the controller's parts are %+v", a)
	}
	must(t, s.RemoveWorkspace(ctx, "alpha"))
	if _, err := s.Assignment(ctx, "alpha"); !errors.Is(err, ErrNotAssigned) {
		t.Errorf("a removed workspace is assigned: %v", err)
	}
	if n, err := s.Named(ctx, "alpha"); err != nil || n.Key != "" || len(n.Values) != 0 {
		t.Errorf("a later workspace of the name takes over %+v, %v", n, err)
	}
}

// While an earlier process's request to record a repository has no answer, nobody knows
// which one the workspace has. The next document says it. This process waits for its
// own answer, whatever document comes meanwhile.
func TestAnUnansweredRecordKeepsTheRepositoryUnknown(t *testing.T) {
	s, ctx := open(t), t.Context()
	assign := func(revision int64, process, repository string) {
		t.Helper()
		if _, _, err := s.Assign(ctx, revision, []agentprotocol.Assignment{assigned("alpha", repository)}, process); err != nil {
			t.Fatal(err)
		}
	}
	unknown := func(want bool) {
		t.Helper()
		a, err := s.BackedUp(ctx, "alpha")
		if want != errors.Is(err, ErrUndecided) || !want && err != nil {
			t.Fatalf("the repository is %+v, %v", a.BackupRepository, err)
		}
	}
	must(t, s.Found(ctx, "alpha"))
	assign(1, "first", "one")
	unknown(false)
	must(t, s.Recording(ctx, "alpha", "job", "first"))
	unknown(true)
	assign(2, "first", "one")
	unknown(true)
	must(t, s.Recorded(ctx, "alpha", "another job"))
	unknown(true)
	must(t, s.Recorded(ctx, "alpha", "job"))
	unknown(false)
	must(t, s.Recording(ctx, "alpha", "job-2", "first"))
	// A document that is not newer says nothing.
	assign(2, "second", "two")
	unknown(true)
	assign(3, "second", "two")
	unknown(false)
	if a, _ := s.BackedUp(ctx, "alpha"); a.BackupRepository.ID != "two" {
		t.Errorf("the repository is %s", a.BackupRepository.ID)
	}
	if _, err := s.BackedUp(ctx, "beta"); !errors.Is(err, ErrNotAssigned) {
		t.Errorf("another workspace: %v", err)
	}
}

func TestTheHostKeepsTheNameDockerGaveLast(t *testing.T) {
	s, ctx := open(t), t.Context()
	if name, err := s.Name(ctx); err != nil || name != "" {
		t.Fatalf("name %q, %v", name, err)
	}
	must(t, s.SetName(ctx, "alpha"), s.SetName(ctx, "beta"))
	if name, err := s.Name(ctx); err != nil || name != "beta" {
		t.Fatalf("name %q, %v", name, err)
	}
}

// The last attempt to apply a selection says what the binding has.
func TestTheLastApplyDecidesWhatIsApplied(t *testing.T) {
	s, ctx := open(t), t.Context()
	refused := ApplyFailure{Kind: "binding-refused", Message: "choose a policy"}
	check := func(step string, applied, failedAt int64) {
		t.Helper()
		h, err := s.Holding(ctx, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		of := func(p *int64) int64 {
			if p == nil {
				return -1
			}
			return *p
		}
		if of(h.AppliedRevision) != applied || of(h.FailedRevision) != failedAt || (h.Failure != nil) != (failedAt != -1) || h.Failure != nil && *h.Failure != refused {
			t.Fatalf("%s: applied %d, failed %d (%+v), not %d and %d", step, of(h.AppliedRevision), of(h.FailedRevision), h.Failure, applied, failedAt)
		}
	}
	must(t, s.Applied(ctx, "alpha", 1))
	check("applied", 1, -1)
	must(t, s.Applying(ctx, "alpha", 2))
	check("another is being applied", 1, -1)
	must(t, s.ApplyFailed(ctx, "alpha", 2, refused))
	check("it failed", 1, 2)
	must(t, s.Applied(ctx, "alpha", 2))
	check("it was applied", 2, -1)
	must(t, s.Applying(ctx, "alpha", 2))
	check("it is being applied again", -1, -1)
	must(t, s.Applied(ctx, "alpha", 2), s.ApplyFailed(ctx, "alpha", 2, refused))
	check("it was changed and failed", -1, 2)
	// Without a current name the next provisioning job binds the selection.
	must(t, s.AppliedWithoutName(ctx, "alpha", 3))
	check("nothing is bound", 3, -1)
	must(t, s.HoldName(ctx, "alpha", "alpha", "host-a", true), s.AppliedWithoutName(ctx, "alpha", 4))
	check("a binding has to be changed", -1, -1)
}

// An applied observation belongs to the current name it was made of.
func TestAnotherCurrentNameEndsWhatWasSeenApplied(t *testing.T) {
	s, ctx := open(t), t.Context()
	seen := func() bool {
		t.Helper()
		h, err := s.Holding(ctx, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		return h.AppliedRevision != nil
	}
	must(t, s.HoldName(ctx, "alpha", "container-a", "host", true), s.Applied(ctx, "alpha", 0),
		s.HoldName(ctx, "alpha", "container-retired", "host", false), s.HoldName(ctx, "alpha", "container-a", "host", true))
	if !seen() {
		t.Error("the unchanged current name ended it")
	}
	must(t, s.HoldName(ctx, "alpha", "container-b", "host", true))
	if seen() {
		t.Error("a new current name kept it")
	}
}

// A report has the holdings of one moment, and what the assignment says of the
// selection.
func TestAHoldingIsAllThatTheHostHas(t *testing.T) {
	s, ctx := open(t), t.Context()
	revision := int64(4)
	want := Workspace{Name: "alpha", Held: Held{Names: []Name{{Name: "alpha", Agent: "host-a", Current: true, BindingID: "b-1"}, {Name: "older", Agent: "host-b"}}, Keys: []Key{{"workspaces", "alpha"}}},
		Named: Named{Key: "workspaces/alpha", Values: map[string]string{"team": "crew"}}, Removing: "1:2", AppliedRevision: &revision, Failure: &ApplyFailure{"binding-pending", "try again"}, SelectionRevision: 5,
		Declared: &Declared{Policies: []string{"ssh"}, Values: map[string]string{"team": "crew"}}}
	must(t, s.Update(ctx, func(tx *Tx) error { return errors.Join(tx.Add(want), tx.Add(Workspace{Name: "beta"})) }))
	h, err := s.Holding(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(h.Held, want.Held) || !reflect.DeepEqual(h.Named, want.Named) || !h.Removing || *h.AppliedRevision != 4 || *h.FailedRevision != 5 || *h.Failure != *want.Failure ||
		!reflect.DeepEqual(h.Declared, *want.Declared) || h.Assigned || h.Imported {
		t.Errorf("holding %+v", h)
	}
	if names, err := s.Holders(ctx); err != nil || !slices.Equal(names, []string{"alpha"}) {
		t.Errorf("holders %v, %v", names, err)
	}
	must(t, s.Found(ctx, "alpha"), s.Found(ctx, "beta"))
	if _, _, err := s.Assign(ctx, 1, []agentprotocol.Assignment{{Workspace: "alpha", WorkspaceID: "first-alpha"}, assigned("beta", "one")}, "process"); err != nil {
		t.Fatal(err)
	}
	for name, imported := range map[string]bool{"alpha": false, "beta": true} {
		if h, err := s.Holding(ctx, name); err != nil || !h.Assigned || h.Imported != imported {
			t.Errorf("%s: %+v, %v", name, h, err)
		}
	}
	if h, err := s.Holding(ctx, "gamma"); err != nil || !h.Held.Empty() || h.Named.Key != "" || len(h.Named.Values) != 0 || h.Assigned || h.AppliedRevision != nil {
		t.Errorf("a workspace nothing is known of: %+v, %v", h, err)
	}
}

func TestAnImportRunsOnceAndWholeOrNotAtAll(t *testing.T) {
	s, ctx := open(t), t.Context()
	failed := errors.New("the import failed")
	if ran, err := s.Import(ctx, 2, func(tx *Tx) error { return errors.Join(tx.AddWorkspace("alpha"), failed) }); ran || !errors.Is(err, failed) {
		t.Fatalf("ran %t, %v", ran, err)
	}
	if rows(t, s, `SELECT name FROM workspaces`) != 0 {
		t.Fatal("a failed import kept a change")
	}
	for start := range 2 {
		if ran, err := s.Import(ctx, 2, func(tx *Tx) error { return tx.AddWorkspace("alpha") }); err != nil || ran != (start == 0) {
			t.Fatalf("start %d ran %t, %v", start, ran, err)
		}
	}
}

func TestANameOrKeyBelongsToOneWorkspace(t *testing.T) {
	s, ctx := open(t), context.Background()
	if err := s.HoldName(ctx, "alpha", "shared", "host-a", true); err != nil {
		t.Fatal(err)
	}
	err := s.HoldName(ctx, "beta", "shared", "host-a", true)
	var taken *TakenError
	if !errors.Is(err, ErrTaken) || !errors.As(err, &taken) || taken.Holder != "alpha" {
		t.Fatalf("a name another workspace holds: %v", err)
	}
	key := Key{Policy: "host-sample", Name: "alpha"}
	if err := s.HoldKey(ctx, "alpha", key); err != nil {
		t.Fatal(err)
	}
	if err := s.HoldKey(ctx, "alpha", key); err != nil {
		t.Fatalf("a repeat: %v", err)
	}
	if err := s.HoldKey(ctx, "beta", key); !errors.Is(err, ErrTaken) {
		t.Fatalf("a key another workspace holds: %v", err)
	}
	// The constraint holds without the check, too.
	err = s.Update(ctx, func(tx *Tx) error {
		_, err := tx.exec(`INSERT INTO container_names (name, workspace) VALUES ('shared', 'beta')`)
		return err
	})
	if err == nil {
		t.Fatal("the schema took a name twice")
	}
	if rows(t, s, `SELECT name FROM workspaces WHERE name = 'beta'`) != 0 {
		t.Fatal("a refused name gave the workspace data")
	}
}

func TestOneNameIsCurrent(t *testing.T) {
	s, ctx := open(t), context.Background()
	for _, name := range []string{"first", "second"} {
		if err := s.HoldName(ctx, "alpha", name, "host-a", true); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.HoldName(ctx, "alpha", "retired", "", false); err != nil {
		t.Fatal(err)
	}
	held, err := s.Held(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	want := []Name{{Name: "first", Agent: "host-a"}, {Name: "retired"}, {Name: "second", Agent: "host-a", Current: true}}
	if !slices.Equal(held.Names, want) || held.Current() != "second" {
		t.Fatalf("held %+v", held.Names)
	}
	if err := s.ForgetName(ctx, "alpha", "second"); err != nil {
		t.Fatal(err)
	}
	if held, _ := s.Held(ctx, "alpha"); held.Current() != "" {
		t.Fatalf("a forgotten name stays current: %+v", held)
	}
}

func TestAWorkspaceThatHoldsSomethingKeepsItsData(t *testing.T) {
	s, ctx := open(t), context.Background()
	key := Key{Policy: "host-sample", Name: "alpha"}
	if err := s.HoldKey(ctx, "alpha", key); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveWorkspace(ctx, "alpha"); err == nil {
		t.Fatal("the data of a workspace that holds a key was removed")
	}
	if err := s.ForgetKey(ctx, "alpha", key); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveWorkspace(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	if rows(t, s, `SELECT name FROM workspaces`) != 0 {
		t.Fatal("the workspace stays")
	}
}

func TestTheRemovingStateIsTheWorkspaces(t *testing.T) {
	s, ctx := open(t), context.Background()
	if removing, err := s.Removing(ctx, "alpha"); err != nil || removing != "" {
		t.Fatalf("removing %q, %v", removing, err)
	}
	if err := s.SetRemoving(ctx, "alpha", "1:2"); err != nil {
		t.Fatal(err)
	}
	if removing, _ := s.Removing(ctx, "alpha"); removing != "1:2" {
		t.Fatalf("removing %q", removing)
	}
	if err := s.SetRemoving(ctx, "alpha", ""); err != nil {
		t.Fatal(err)
	}
	if removing, _ := s.Removing(ctx, "alpha"); removing != "" {
		t.Fatalf("removing %q", removing)
	}
}

// A name's recorded agent changes only from none: a binding on one agent stays
// recorded until it is forgotten, so no change can put another agent, or none,
// in its place.
func TestARecordedAgentIsNeverReplaced(t *testing.T) {
	s, ctx := open(t), context.Background()
	if err := s.HoldName(ctx, "alpha", "imported", "", true); err != nil {
		t.Fatal(err)
	}
	if err := s.HoldName(ctx, "alpha", "imported", "host-a", true); err != nil {
		t.Fatalf("a name with no agent takes one: %v", err)
	}
	for _, agent := range []string{"host-b", ""} {
		err := s.HoldName(ctx, "alpha", "imported", agent, false)
		var differs *AgentError
		if !errors.Is(err, ErrAgentDiffers) || !errors.As(err, &differs) || differs.Recorded != "host-a" {
			t.Fatalf("agent %q: %v", agent, err)
		}
	}
	if err := s.HoldName(ctx, "alpha", "imported", "host-a", true); err != nil {
		t.Fatalf("a repeat on the recorded agent: %v", err)
	}
	held, _ := s.Held(ctx, "alpha")
	if !slices.Equal(held.Names, []Name{{Name: "imported", Agent: "host-a", Current: true}}) {
		t.Fatalf("held %+v", held.Names)
	}
	if err := s.ForgetName(ctx, "alpha", "imported"); err != nil {
		t.Fatal(err)
	}
	if err := s.HoldName(ctx, "alpha", "imported", "host-b", true); err != nil {
		t.Fatalf("a forgotten name on another agent: %v", err)
	}
}

func TestTheAgentIsRecordedOnTheNamesWithout(t *testing.T) {
	s, ctx := open(t), context.Background()
	if err := s.HoldName(ctx, "alpha", "imported", "", true); err != nil {
		t.Fatal(err)
	}
	if err := s.HoldName(ctx, "alpha", "bound", "host-b", false); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RecordAgent(ctx, "host-a"); err != nil || n != 1 {
		t.Fatalf("recorded %d, %v", n, err)
	}
	held, _ := s.Held(ctx, "alpha")
	want := []Name{{Name: "bound", Agent: "host-b"}, {Name: "imported", Agent: "host-a", Current: true}}
	if !slices.Equal(held.Names, want) {
		t.Fatalf("held %+v", held.Names)
	}
}
