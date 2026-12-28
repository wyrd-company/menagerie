package store

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"testing"
)

func TestSelectionEditsValidateAndPersistEmpty(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	begin(t, s, "alpha", "", "")
	if err := setCreateSelection(s, []string{"ssh"}, []string{"ssh"}); err != nil {
		t.Fatal(err)
	}
	before, err := s.Selection(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	empty, err := s.SaveSelection(ctx, "alpha", []string{}, before.Revision, nil)
	if err != nil || len(empty.Policies) != 0 || empty.Revision != before.Revision+1 {
		t.Fatalf("empty %+v, %v", empty, err)
	}
	_, err = s.SaveSelection(ctx, "alpha", []string{"other"}, empty.Revision, nil)
	var refusal *PolicyError
	if !errors.As(err, &refusal) || refusal.Kind != "policy-outside-grant" {
		t.Fatal(err)
	}
	_, err = s.SaveSelection(ctx, "alpha", nil, before.Revision, nil)
	if !errors.As(err, &refusal) || refusal.Kind != "selection-changed" {
		t.Fatal(err)
	}
	unchanged, err := s.Selection(ctx, "alpha")
	if err != nil || unchanged.Revision != empty.Revision {
		t.Fatalf("%+v %v", unchanged, err)
	}
}

func TestSelectionGroupChoicesRequiredAndAtomic(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	settings, err := s.SavePolicySettings(ctx, PolicySettings{Required: []string{"workspace"}, Groups: []PolicyGroup{{Name: "SSH", Mode: "single", Policies: []string{"one", "two"}}}}, []string{"workspace", "one", "two"})
	if err != nil {
		t.Fatal(err)
	}
	begin(t, s, "alpha", "", "")
	for _, choices := range [][]string{nil, {"one", "two"}} {
		if err = setCreateSelection(s, choices, settings.Names()); err == nil {
			t.Fatalf("accepted choices %v", choices)
		}
	}
	if err = setCreateSelection(s, []string{"one"}, settings.Names()); err != nil {
		t.Fatal(err)
	}
	before, err := s.Selection(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	for _, choices := range [][]string{{"one"}, {"workspace"}, {"workspace", "one", "two"}} {
		if _, err = s.SaveSelection(ctx, "alpha", choices, before.Revision, settings.Names()); err == nil {
			t.Fatalf("accepted choices %v", choices)
		}
	}
	after, err := s.Selection(ctx, "alpha")
	if err != nil || after.Revision != before.Revision || !slices.Equal(after.Policies, before.Policies) {
		t.Fatalf("%+v %v", after, err)
	}
	// A newly added group can remain incomplete while another policy changes.
	settings.Groups = append(settings.Groups, PolicyGroup{Name: "Network", Mode: "multi", Policies: []string{"network"}})
	if _, err = s.SavePolicySettings(ctx, settings, append(settings.Names(), "network")); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SaveSelection(ctx, "alpha", []string{"workspace", "two"}, before.Revision, settings.Names()); err != nil {
		t.Fatal(err)
	}
}

func setCreateSelection(s *Store, policies, allowed []string) error {
	return s.Update(context.Background(), func(tx *Tx) error { return tx.SetCreateSelection("alpha", policies, allowed) })
}

// A selection the controller lacks is taken from the binding once, with the required
// policies, and an edit made before that is stale. What it has stays, whatever a later
// report says.
func TestASelectionIsTakenFromTheBindingOnce(t *testing.T) {
	s, ctx := open(t), t.Context()
	if _, err := s.SavePolicySettings(ctx, PolicySettings{Required: []string{"workspace"}}, []string{"workspace"}); err != nil {
		t.Fatal(err)
	}
	take := func(policies []string, values map[string]string) (taken bool) {
		t.Helper()
		must(t, s.Update(ctx, func(tx *Tx) (err error) { taken, err = tx.TakeSelection("alpha", policies, values); return err }))
		return taken
	}
	must(t, s.Update(ctx, func(tx *Tx) error { return errors.Join(tx.AddWorkspace("alpha", "host-a"), tx.LackSelection("alpha")) }))
	before, err := s.Selection(ctx, "alpha")
	if err != nil || before.Imported {
		t.Fatalf("%+v, %v", before, err)
	}
	var refusal *PolicyError
	if _, err := s.SaveSelection(ctx, "alpha", []string{"workspace"}, before.Revision, nil); !errors.As(err, &refusal) || refusal.Kind != "selection-changed" {
		t.Fatalf("an edit of a selection that is not there: %v", err)
	}
	if !take([]string{"old"}, map[string]string{"account": "legacy"}) {
		t.Fatal("the binding's selection was not taken")
	}
	after, err := s.Selection(ctx, "alpha")
	if err != nil || !after.Imported || after.Revision != before.Revision+1 || !slices.Equal(after.Policies, []string{"old", "workspace"}) || !maps.Equal(after.Values, map[string]string{"account": "legacy"}) {
		t.Fatalf("%+v, %v", after, err)
	}
	if _, err := s.SaveSelection(ctx, "alpha", []string{"workspace"}, before.Revision, nil); !errors.As(err, &refusal) || refusal.Kind != "selection-changed" {
		t.Fatalf("an edit from before it was taken: %v", err)
	}
	if take([]string{"other"}, map[string]string{"account": "other"}) {
		t.Error("a second report was taken")
	}
	if again, err := s.Selection(ctx, "alpha"); err != nil || !reflect.DeepEqual(again, after) {
		t.Errorf("a second report left %+v, %v", again, err)
	}
}

// What an agent names is taken where the controller has nothing, and never changed.
func TestWhatAnAgentNamesIsTakenOnce(t *testing.T) {
	s, ctx := open(t), t.Context()
	must(t, s.Update(ctx, func(tx *Tx) error { return tx.AddWorkspace("alpha", "host-a") }))
	for _, c := range []struct {
		key    string
		values map[string]string
		want   Selection
	}{
		{"", nil, Selection{Values: map[string]string{}}},
		{"workspaces/alpha", map[string]string{"team": "alpha"}, Selection{Key: "workspaces/alpha", Values: map[string]string{"team": "alpha"}}},
		{"", nil, Selection{Key: "workspaces/alpha", Values: map[string]string{"team": "alpha"}}},
		{"other/alpha", map[string]string{"team": "other", "account": "alpha"}, Selection{Key: "workspaces/alpha", Values: map[string]string{"team": "alpha", "account": "alpha"}}},
	} {
		must(t, s.Update(ctx, func(tx *Tx) error { return tx.SetNamed("alpha", c.key, c.values) }))
		if got, err := s.Selection(ctx, "alpha"); err != nil || got.Key != c.want.Key || !maps.Equal(got.Values, c.want.Values) {
			t.Errorf("after %q %v: %+v, %v", c.key, c.values, got, err)
		}
	}
}
