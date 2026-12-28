// ---
// relationships:
//   implements: menagerie
//   references: workspace-api
// ---

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/wyrd-company/menagerie/backend/internal/grant"
)

// Selection reads a workspace's selection.
func (s *Store) Selection(ctx context.Context, name string) (out Selection, err error) {
	err = s.Update(ctx, func(t *Tx) error { out, err = t.Selection(name); return err })
	return
}

// ValidateChoices checks a create or edit against the current settings. An
// edit can retain an incomplete group, but cannot invalidate a valid choice.
func (settings PolicySettings) ValidateChoices(next, previous []string, create bool) error {
	if !create {
		for _, p := range settings.Required {
			if !slices.Contains(next, p) {
				return &PolicyError{"policy-required", fmt.Sprintf("Policy %q is required and cannot be removed.", p)}
			}
		}
	}
	for _, g := range settings.Groups {
		count := func(names []string) int {
			n := 0
			for _, p := range g.Policies {
				if slices.Contains(names, p) {
					n++
				}
			}
			return n
		}
		valid := func(n int) bool { return n > 0 && (g.Mode != "single" || n == 1) }
		if !valid(count(next)) && (create || valid(count(previous))) {
			return &PolicyError{"policy-choice-required", fmt.Sprintf("Choose %s policy in group %q.", map[bool]string{true: "exactly one", false: "at least one"}[g.Mode == "single"], g.Name)}
		}
	}
	return nil
}

// CheckAllowed refuses selected names missing from Wyrwood's current list.
func CheckAllowed(selected, allowed []string) error {
	if outside := grant.Outside(selected, allowed); len(outside) > 0 {
		return &PolicyError{"policy-outside-grant", grant.Refusal(outside)}
	}
	return nil
}

func (t *Tx) replacePolicies(name string, policies []string) error {
	if _, err := t.exec(`DELETE FROM workspace_policies WHERE workspace = ?`, name); err != nil {
		return err
	}
	for _, p := range policies {
		if _, err := t.exec(`INSERT INTO workspace_policies (workspace,policy) VALUES (?,?) ON CONFLICT DO NOTHING`, name, p); err != nil {
			return err
		}
	}
	return nil
}

// SaveSelection performs the revision, settings and grant checks in the same
// transaction as the edit. Empty selections are valid.
func (s *Store) SaveSelection(ctx context.Context, name string, policies []string, revision int64, allowed []string) (saved Selection, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		saved, err = t.SaveSelection(name, policies, revision, allowed)
		return err
	})
	return saved, err
}

// SaveSelection checks and stores an edit within the caller's transaction.
func (t *Tx) SaveSelection(name string, policies []string, revision int64, allowed []string) (Selection, error) {
	old, e := t.Selection(name)
	if e != nil {
		return Selection{}, e
	}
	if old.Revision != revision || !old.Imported {
		return Selection{}, &PolicyError{"selection-changed", "The workspace's policies changed. Reload them and try again."}
	}
	settings, e := t.PolicySettings()
	if e != nil {
		return Selection{}, e
	}
	if e = settings.ValidateChoices(policies, old.Policies, false); e != nil {
		return Selection{}, e
	}
	added := []string{}
	for _, p := range policies {
		if !slices.Contains(old.Policies, p) {
			added = append(added, p)
		}
	}
	if e = CheckAllowed(added, allowed); e != nil {
		return Selection{}, e
	}
	if e = t.replacePolicies(name, policies); e != nil {
		return Selection{}, e
	}
	if _, e = t.exec(`UPDATE workspaces SET selection_revision = selection_revision + 1 WHERE name = ?`, name); e != nil {
		return Selection{}, e
	}
	return t.Selection(name)
}

// SetCreateSelection sets the selection of a workspace whose create began in this
// transaction. The checks run against the current settings, including their
// requirements.
func (t *Tx) SetCreateSelection(name string, policies, allowed []string) error {
	settings, err := t.PolicySettings()
	if err != nil {
		return err
	}
	next := slices.Concat(policies, settings.Required)
	slices.Sort(next)
	next = slices.Compact(next)
	if err = settings.ValidateChoices(next, nil, true); err != nil {
		return err
	}
	if err = CheckAllowed(next, allowed); err != nil {
		return err
	}
	if err = t.replacePolicies(name, next); err != nil {
		return err
	}
	_, err = t.exec(`UPDATE workspaces SET selection_revision = max(selection_revision, 1), selection_imported = 1 WHERE name = ?`, name)
	return err
}

// TakeSelection takes a selection that the controller does not have from what the
// workspace's binding holds, with the required policies added, and says whether it
// did. It does so once: a selection that it has, however it came by it, stays. The
// revision changes also when the binding holds nothing, so an edit that was made from
// a selection read before is refused as stale.
func (t *Tx) TakeSelection(name string, policies []string, values map[string]string) (taken bool, err error) {
	old, err := t.Selection(name)
	if err != nil || old.Imported {
		return false, err
	}
	settings, err := t.PolicySettings()
	if err != nil {
		return false, err
	}
	next := slices.Concat(policies, settings.Required)
	slices.Sort(next)
	if err = t.replacePolicies(name, slices.Compact(next)); err != nil {
		return false, err
	}
	if err := t.takeValues(name, old.Values, values); err != nil {
		return false, err
	}
	_, err = t.exec(`UPDATE workspaces SET selection_revision = selection_revision + 1, selection_imported = 1 WHERE name = ?`, name)
	return err == nil, err
}

// LackSelection records that the controller does not have the selection of a workspace,
// which its agent then reads from the workspace's binding.
func (t *Tx) LackSelection(name string) error {
	_, err := t.exec(`UPDATE workspaces SET selection_imported = 0 WHERE name = ?`, name)
	return err
}

// SetNamed records what a workspace's agent named for it: its key and its values. The
// controller owns both and they never change, so what it has stays.
func (t *Tx) SetNamed(name, key string, values map[string]string) error {
	old, err := t.Selection(name)
	if err != nil {
		return err
	}
	if old.Key == "" && key != "" {
		if _, err := t.exec(`UPDATE workspaces SET xolotl_key = ? WHERE name = ?`, key, name); err != nil {
			return err
		}
	}
	return t.takeValues(name, old.Values, values)
}

// takeValues adds the values that a workspace lacks to those it has.
func (t *Tx) takeValues(name string, has, values map[string]string) error {
	all := maps.Clone(values)
	if all == nil {
		all = map[string]string{}
	}
	maps.Copy(all, has)
	if maps.Equal(all, has) {
		return nil
	}
	raw, err := json.Marshal(all)
	if err != nil {
		return err
	}
	_, err = t.exec(`UPDATE workspaces SET policy_values = ? WHERE name = ?`, string(raw), name)
	return err
}
