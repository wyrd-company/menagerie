package provisioning

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/wyrwood"
	"github.com/wyrd-company/wyrwood/operator"
)

type policyHost struct {
	*host
	bindings                       map[string]operator.Binding
	hidden                         bool
	changes, binds, pending, stale int
	allowed                        []string
	changeError                    error
	vanishAfterChange              bool
	revokeBeforeMutation           bool
	policyReads                    int
	replacements                   int
}

func newPolicyHost(t *testing.T, selected []string) *policyHost {
	h := &policyHost{host: newHost(t), bindings: map[string]operator.Binding{}, allowed: []string{"workspace", "ssh", "key"}}
	h.assignment.Policies = slices.Sorted(slices.Values(selected))
	return h
}
func (h *policyHost) Policies(context.Context) (operator.Grant, []operator.Policy, error) {
	h.policyReads++
	allowed := h.allowed
	if h.revokeBeforeMutation && h.policyReads > 1 {
		allowed = []string{"workspace"}
	}
	policies := []operator.Policy{}
	for _, name := range allowed {
		p := operator.Policy{Name: name}
		if name == "key" {
			p.ValueNames = []string{"key_name"}
		}
		policies = append(policies, p)
	}
	return operator.Grant{Agents: []string{sampleAgent}, Policies: h.allowed, Actions: []operator.Action{operator.ActionRead, operator.ActionBind}}, policies, nil
}
func (h *policyHost) Read(_ context.Context, name string) (operator.Binding, bool, error) {
	if h.hidden {
		return operator.Binding{}, false, nil
	}
	for _, b := range h.bindings {
		if b.Key.Value == name {
			return b, true, nil
		}
	}
	return operator.Binding{}, false, nil
}
func (h *policyHost) Get(_ context.Context, id string) (operator.Binding, error) {
	b, ok := h.bindings[id]
	if !ok {
		return b, operator.ErrNotFound
	}
	if h.hidden {
		return operator.Binding{}, operator.ErrOutsideGrant
	}
	return b, nil
}
func (h *policyHost) Bind(_ context.Context, name string, s wyrwood.Selection) (operator.Binding, error) {
	h.binds++
	if h.hidden {
		return operator.Binding{}, operator.ErrOutsideGrant
	}
	if len(s.Policies) == 0 {
		return operator.Binding{}, &operator.Error{Code: operator.CodeInvalid, Message: "a binding needs at least one policy\nchoose a policy"}
	}
	b := operator.Binding{ID: fmt.Sprintf("binding-%d", h.binds), Agent: sampleAgent, Key: operator.Key{Kind: operator.KeyName, Value: name}, Policies: slices.Clone(s.Policies), Revision: 1, Applied: true, Settings: operator.Settings{AccessGroup: s.AccessGroup, Values: maps.Clone(s.Values)}}
	h.bindings[b.ID] = b
	if h.pending > 0 {
		h.pending--
		b.Applied = false
		h.bindings[b.ID] = b
		return operator.Binding{}, operator.ErrPending
	}
	return b, nil
}
func (h *policyHost) Change(_ context.Context, b operator.Binding, s wyrwood.Selection) (operator.Binding, error) {
	h.changes++
	if h.replacements > 0 {
		h.replacements--
		delete(h.bindings, b.ID)
		b.ID = fmt.Sprintf("replacement-%d", h.changes)
		h.bindings[b.ID] = b
		return operator.Binding{}, operator.ErrNotFound
	}
	if h.changeError != nil {
		return operator.Binding{}, h.changeError
	}
	if h.stale > 0 {
		h.stale--
		b.Revision++
		h.bindings[b.ID] = b
		return operator.Binding{}, operator.ErrRevisionDiffers
	}
	if len(s.Policies) == 0 {
		return operator.Binding{}, &operator.Error{Code: operator.CodeInvalid, Message: "a binding needs at least one policy\nchoose a policy"}
	}
	b.Policies = slices.Clone(s.Policies)
	b.Settings.Values = maps.Clone(s.Values)
	b.Settings.AccessGroup = s.AccessGroup
	b.Revision++
	b.Applied = true
	if h.pending > 0 {
		h.pending--
		b.Applied = false
		h.bindings[b.ID] = b
		return operator.Binding{}, operator.ErrPending
	}
	h.bindings[b.ID] = b
	if h.vanishAfterChange {
		delete(h.bindings, b.ID)
	}
	return b, nil
}
func (h *policyHost) steps() *Steps {
	return New(Options{Clients: Clients{Bindings: h, Agent: sampleAgent, Wait: time.Second}, Runtime: h.host, Data: h.data, Poll: time.Millisecond}).For(h.assignment)
}
func (h *policyHost) existing(policies []string) {
	h.hold("sample", "container-sample", true)
	group := uint32(4321)
	h.bindings["existing"] = operator.Binding{ID: "existing", Agent: sampleAgent, Key: operator.Key{Kind: operator.KeyName, Value: "container-sample"}, Policies: policies, Revision: 4, Applied: true, Settings: operator.Settings{AccessGroup: &group, Values: map[string]string{}}}
	if err := h.data.BindingID(context.Background(), "sample", "container-sample", "existing"); err != nil {
		h.t.Fatal(err)
	}
}

func TestPolicyApplyChangesRunningBindingWithoutReadingDefinition(t *testing.T) {
	h := newPolicyHost(t, []string{"workspace", "ssh", "key"})
	h.existing([]string{"workspace"})
	h.definedErr = errors.New("invalid definition")
	if err := h.steps().ApplyPolicies(context.Background(), folder, h); err != nil {
		t.Fatal(err)
	}
	b := h.bindings["existing"]
	current := h.selection()
	if h.changes != 1 || h.binds != 0 || *b.Settings.AccessGroup != 4321 || !slices.Equal(b.Policies, []string{"key", "ssh", "workspace"}) || b.Settings.Values["key_name"] != "sample" || current.AppliedRevision == nil || *current.AppliedRevision != current.Revision || len(h.calls) != 0 {
		t.Fatalf("binding %+v selection %+v calls %v", b, current, h.calls)
	}
	if err := h.steps().ApplyPolicies(context.Background(), folder, h); err != nil || h.changes != 1 {
		t.Fatalf("equal binding rewritten: %v changes %d", err, h.changes)
	}
}

type observedBindingChange struct {
	*host
	atChange      func(operator.Binding, wyrwood.Selection)
	beforeConfirm func()
	changed       bool
}

func (b *observedBindingChange) Change(ctx context.Context, binding operator.Binding, wanted wyrwood.Selection) (operator.Binding, error) {
	b.atChange(binding, wanted)
	result, err := b.host.Change(ctx, binding, wanted)
	b.changed = err == nil
	return result, err
}

func (b *observedBindingChange) Get(ctx context.Context, id string) (operator.Binding, error) {
	if b.changed {
		b.beforeConfirm()
	}
	return b.host.Get(ctx, id)
}

func TestProvisioningConvergesMatchingPoliciesWithChangedSettings(t *testing.T) {
	for _, field := range []string{"values", "access-group"} {
		t.Run(field, func(t *testing.T) {
			ctx := context.Background()
			h := newHost(t)
			policies := []string{"client-key", "workspace"}
			h.hold("sample", "container-sample", true)
			if err := h.data.BindingID(ctx, "sample", "container-sample", "container-sample"); err != nil {
				t.Fatal(err)
			}
			before, err := h.selection(), error(nil)
			if err != nil {
				t.Fatal(err)
			}
			group := uint32(1000)
			h.bound["container-sample"] = wyrwood.Selection{Policies: policies, Values: map[string]string{"key_name": "sample"}, AccessGroup: &group}
			if err := h.data.Applied(ctx, "sample", before.Revision); err != nil {
				t.Fatal(err)
			}
			// Change only one field in Wyrwood; matching policies cannot hide it.
			binding := h.bound["container-sample"]
			message := "setting value key_name to sample"
			if field == "values" {
				binding.Values = map[string]string{"key_name": "operator-edit"}
			} else {
				other := uint32(4321)
				binding.AccessGroup = &other
				message = "setting access group to 1000"
			}
			h.bound["container-sample"] = binding
			writes, confirmingReads := 0, 0
			assertUnapplied := func() {
				t.Helper()
				selection, err := h.selection(), error(nil)
				if err != nil || selection.AppliedRevision != nil {
					t.Fatalf("unconfirmed settings recorded applied: %+v %v", selection, err)
				}
			}
			client := &observedBindingChange{host: h}
			client.atChange = func(actual operator.Binding, wanted wyrwood.Selection) {
				writes++
				assertUnapplied()
				if !slices.Equal(actual.Policies, policies) || !slices.Equal(wanted.Policies, policies) || !maps.Equal(wanted.Values, map[string]string{"key_name": "sample"}) || wanted.AccessGroup == nil || *wanted.AccessGroup != 1000 {
					t.Fatalf("wrong settings change: actual %+v, wanted %+v", actual, wanted)
				}
			}
			client.beforeConfirm = func() {
				confirmingReads++
				assertUnapplied() // A successful write response is not confirmation.
			}
			jobErr := h.with(Clients{Bindings: client, Agent: sampleAgent, Keys: h}).Start(ctx, folder, h)
			after, err := h.selection(), error(nil)
			if err != nil || writes != 1 || confirmingReads != 1 || after.AppliedRevision == nil || *after.AppliedRevision != before.Revision || after.ApplyFailure != nil {
				t.Fatalf("change/confirmation not recorded: writes %d, reads %d, selection %+v %v; job error %v", writes, confirmingReads, after, err, jobErr)
			}
			if jobErr != nil {
				t.Fatal(jobErr)
			}
			if !strings.Contains(h.logged.String(), message+"\n") {
				t.Fatalf("console did not name the changed field: %q", h.logged.String())
			}
			actual := h.bound["container-sample"]
			if !slices.Equal(actual.Policies, policies) || !maps.Equal(actual.Values, map[string]string{"key_name": "sample"}) || actual.AccessGroup == nil || *actual.AccessGroup != 1000 {
				t.Fatalf("binding did not converge: %+v", actual)
			}
		})
	}
}
func TestPolicyApplyFinishesPendingAndBoundsRetries(t *testing.T) {
	for _, pending := range []int{1, 4} {
		t.Run(fmt.Sprint(pending), func(t *testing.T) {
			h := newPolicyHost(t, []string{"workspace", "ssh"})
			h.existing([]string{"workspace"})
			h.pending = pending
			err := h.steps().ApplyPolicies(context.Background(), folder, h)
			if pending == 4 {
				wantKind(t, err, KindBindingPending)
				if h.selection().AppliedRevision != nil {
					t.Fatal("pending recorded applied")
				}
			} else if err != nil || h.changes != 2 {
				t.Fatalf("%v changes %d", err, h.changes)
			}
		})
	}
}
func TestPolicyApplyDecidesStaleChangeAgainOnce(t *testing.T) {
	for _, stale := range []int{1, 2} {
		t.Run(fmt.Sprint(stale), func(t *testing.T) {
			h := newPolicyHost(t, []string{"workspace", "ssh"})
			h.existing([]string{"workspace"})
			h.stale = stale
			err := h.steps().ApplyPolicies(context.Background(), folder, h)
			if stale == 2 {
				wantKind(t, err, KindBindingChanged)
			} else if err != nil {
				t.Fatal(err)
			}
			if h.changes != 2 {
				t.Fatalf("changes %d", h.changes)
			}
		})
	}
}
func TestPolicyApplyFindsReplacementByName(t *testing.T) {
	h := newPolicyHost(t, []string{"workspace", "ssh"})
	h.existing([]string{"workspace"})
	b := h.bindings["existing"]
	delete(h.bindings, "existing")
	b.ID = "replacement"
	h.bindings[b.ID] = b
	if err := h.steps().ApplyPolicies(context.Background(), folder, h); err != nil {
		t.Fatal(err)
	}
	held := h.held("sample")
	if h.changes != 1 || held.Names[0].BindingID != "replacement" {
		t.Fatalf("changes %d held %+v", h.changes, held)
	}
}
func TestPolicyApplyRefusesHiddenAndOutsidePoliciesBeforeMutation(t *testing.T) {
	for _, hidden := range []bool{true, false} {
		t.Run(fmt.Sprint(hidden), func(t *testing.T) {
			h := newPolicyHost(t, []string{"workspace", "ssh"})
			h.existing([]string{"workspace"})
			kind := KindPolicyOutsideGrant
			if hidden {
				h.hidden = true
				kind = KindBindingOutsideGrant
			} else {
				h.allowed = []string{"workspace"}
			}
			wantKind(t, h.steps().ApplyPolicies(context.Background(), folder, h), kind)
			if h.binds != 0 || h.changes != 0 || h.selection().AppliedRevision != nil {
				t.Fatal("changed or recorded applied")
			}
		})
	}
}
func TestEmptySelectionIsAppliedWithoutACurrentName(t *testing.T) {
	h := newPolicyHost(t, nil)
	if err := h.steps().ApplyPolicies(context.Background(), folder, h); err != nil {
		t.Fatal(err)
	}
	if h.selection().AppliedRevision == nil || h.binds != 0 || h.changes != 0 {
		t.Fatal("empty selection not recorded without binding requests")
	}
}
func TestEmptySelectionRefusalKeepsBindingAndOneLineFailure(t *testing.T) {
	h := newPolicyHost(t, nil)
	h.existing([]string{"workspace"})
	wantKind(t, h.steps().ApplyPolicies(context.Background(), folder, h), KindBindingRefused)
	current := h.selection()
	if h.changes != 1 || current.AppliedRevision != nil || current.ApplyFailure == nil || current.ApplyFailure.Kind != KindBindingRefused || strings.Contains(current.ApplyFailure.Message, "\n") || !strings.Contains(current.ApplyFailure.Message, "choose a policy") || !slices.Equal(h.bindings["existing"].Policies, []string{"workspace"}) {
		t.Fatalf("%+v", current)
	}
}
func TestMissingBindingRequiresAcceptedCurrentDeclaration(t *testing.T) {
	h := newPolicyHost(t, []string{"workspace"})
	h.hold("sample", "old-name", true)
	wantKind(t, h.steps().ApplyPolicies(context.Background(), folder, h), KindInvalid)
	if h.binds != 0 || h.changes != 0 || h.selection().AppliedRevision != nil {
		t.Fatal("changed missing binding with another declared name")
	}
}

func TestMissingBindingEmptySelectionUsesDeclarationThenWyrwoodRefusal(t *testing.T) {
	h := newPolicyHost(t, nil)
	h.hold("sample", "container-sample", true)
	wantKind(t, h.steps().ApplyPolicies(context.Background(), folder, h), KindBindingRefused)
	if h.binds != 1 || h.selection().AppliedRevision != nil || h.selection().ApplyFailure == nil {
		t.Fatal("empty missing binding recorded applied")
	}
}
func TestHiddenReplacementRefusesBothEmptyAndNonemptySelections(t *testing.T) {
	for _, selection := range [][]string{nil, {"workspace"}} {
		t.Run(fmt.Sprint(selection), func(t *testing.T) {
			h := newPolicyHost(t, selection)
			h.existing([]string{"workspace"})
			delete(h.bindings, "existing")
			h.hidden = true
			wantKind(t, h.steps().ApplyPolicies(context.Background(), folder, h), KindBindingOutsideGrant)
			if h.binds != 1 || h.changes != 0 || h.selection().AppliedRevision != nil {
				t.Fatal("hidden replacement changed or recorded applied")
			}
		})
	}
}
func TestPendingBindIsFinishedByChangeAndNextApply(t *testing.T) {
	h := newPolicyHost(t, []string{"workspace"})
	h.hold("sample", "container-sample", true)
	h.pending = 4
	wantKind(t, h.steps().ApplyPolicies(context.Background(), folder, h), KindBindingPending)
	if h.selection().AppliedRevision != nil {
		t.Fatal("pending bind recorded applied")
	}
	if err := h.steps().ApplyPolicies(context.Background(), folder, h); err != nil {
		t.Fatal(err)
	}
	if h.selection().AppliedRevision == nil || h.binds != 1 {
		t.Fatal("next apply did not finish saved bind")
	}
}

func TestImportKeepsRunningBindingSelectionAndLegacyKey(t *testing.T) {
	h := newPolicyHost(t, nil)
	h.existing([]string{"workspace", "ssh"})
	b := h.bindings["existing"]
	b.Settings.Values = map[string]string{"key_name": "legacy-name"}
	h.bindings[b.ID] = b
	// The controller does not have the selection: a job changes nothing, and the agent
	// reads it from the binding.
	h.assignment.SelectionImported = false
	key := "legacy-policy/legacy-name"
	h.assignment.XolotlKey = &key
	wantKind(t, h.steps().ApplyPolicies(context.Background(), folder, h), KindUnavailable)
	read, err := h.steps().Binding(context.Background(), "sample")
	if err != nil || !slices.Equal(read.Policies, []string{"workspace", "ssh"}) || read.Values["key_name"] != "legacy-name" || h.changes != 0 {
		t.Fatalf("%+v %v", read, err)
	}
	h.assignment.SelectionImported, h.assignment.Values = true, read.Values
	h.choose("key", "ssh", "workspace")
	next := h.selection()
	if err = h.steps().ApplyPolicies(context.Background(), folder, h); err != nil {
		t.Fatal(err)
	}
	if h.bindings["existing"].Settings.Values["key_name"] != "legacy-name" || h.selection().AppliedRevision == nil || *h.selection().AppliedRevision != next.Revision || len(h.calls) != 0 {
		t.Fatal("imported running workspace was not changed without a rebuild")
	}
	h.state, h.container = "running", "same-container"
	h.definedErr = errors.New("definition does not parse")
	h.choose("key", "workspace")
	removed := h.selection()
	if err = h.steps().ApplyPolicies(context.Background(), folder, h); err != nil {
		t.Fatal(err)
	}
	binding := h.bindings["existing"]
	current := h.selection()
	if !slices.Equal(binding.Policies, []string{"key", "workspace"}) || binding.Settings.AccessGroup == nil || *binding.Settings.AccessGroup != 4321 || binding.Settings.Values["key_name"] != "legacy-name" || current.AppliedRevision == nil || *current.AppliedRevision != removed.Revision || h.state != "running" || h.container != "same-container" || len(h.calls) != 0 {
		t.Fatalf("removal lost running binding: %+v selection %+v calls %v", binding, current, h.calls)
	}
}

func TestProvisioningIgnoresTemplateIdentityAndNeedsConfiguredKeyPolicy(t *testing.T) {
	h := newHost(t)
	h.definitions[folder] = definition(`{"wyrwood":{"accessGroup":1000,"policies":null,"values":false},"xolotl":"ignored"}`)
	if err := h.steps().Start(context.Background(), folder, h); err != nil {
		t.Fatal(err)
	}
	selection, err := h.selection(), error(nil)
	if err != nil {
		t.Fatal(err)
	}
	if selection.Key == nil || selection.Key.String() != "host-sample/sample" || selection.Values["key_name"] != "sample" {
		t.Fatalf("%+v", selection)
	}
	for _, name := range []string{"wyrwood.policies", "wyrwood.values", "xolotl"} {
		if !strings.Contains(h.logged.String(), "ignoring legacy customizations.menagerie."+name) {
			t.Fatalf("unreported member %s", name)
		}
	}
	other := newHost(t)
	steps := New(Options{Clients: Clients{Bindings: other, Agent: sampleAgent, Keys: other}, Runtime: other, Data: other.data}).For(other.assignment)
	wantKind(t, steps.Start(context.Background(), folder, other), KindUnavailable)
	if len(other.calls) != 0 {
		t.Fatalf("key-policy failure performed operations %v", other.calls)
	}
}

func TestSuccessfulChangeWithMissingConfirmingReadResolvesAgain(t *testing.T) {
	h := newPolicyHost(t, []string{"workspace", "ssh"})
	h.existing([]string{"workspace"})
	h.vanishAfterChange = true
	if err := h.steps().ApplyPolicies(context.Background(), folder, h); err != nil {
		t.Fatal(err)
	}
	if h.changes != 1 || h.binds != 1 || h.selection().AppliedRevision == nil {
		t.Fatal("missing confirming read did not resolve and recreate")
	}
}
func TestMissingEmptyBindingWithoutCurrentDeclarationSendsNothing(t *testing.T) {
	h := newPolicyHost(t, nil)
	h.hold("sample", "old-name", true)
	wantKind(t, h.steps().ApplyPolicies(context.Background(), folder, h), KindInvalid)
	if h.binds != 0 || h.selection().AppliedRevision != nil {
		t.Fatal("empty selection bypassed accepted declaration")
	}
}

func TestPolicyApplyRefreshesGrantBeforeMutation(t *testing.T) {
	h := newPolicyHost(t, []string{"workspace", "ssh"})
	h.existing([]string{"workspace"})
	h.revokeBeforeMutation = true
	wantKind(t, h.steps().ApplyPolicies(context.Background(), folder, h), KindPolicyOutsideGrant)
	if h.changes != 0 || h.selection().AppliedRevision != nil {
		t.Fatal("changed after grant narrowed")
	}
}

func TestProvisioningRefusalInvalidatesPreviouslyAppliedSelection(t *testing.T) {
	ctx := context.Background()
	for _, operation := range []string{"create", "start", "rebuild"} {
		for _, scenario := range []string{"empty-missing", "empty-existing", "hidden"} {
			t.Run(operation+"/"+scenario, func(t *testing.T) {
				selected := []string{}
				if scenario == "hidden" {
					selected = []string{"workspace"}
				}
				h := newPolicyHost(t, selected)
				// With no current name, this revision legitimately counted as applied.
				if err := h.steps().ApplyPolicies(ctx, folder, h); err != nil {
					t.Fatal(err)
				}
				before := h.selection()
				if before.AppliedRevision == nil || *before.AppliedRevision != before.Revision {
					t.Fatal("no-name revision was not applied")
				}
				if scenario != "empty-missing" {
					h.existing([]string{"workspace"})
					// The next job resolves the name, as after a restart with no saved ID.
					if err := h.data.BindingID(ctx, "sample", "container-sample", ""); err != nil {
						t.Fatal(err)
					}
				}
				h.hidden = scenario == "hidden"
				bindings := maps.Clone(h.bindings)
				var err error
				switch operation {
				case "create":
					err = h.steps().Create(ctx, folder, h, func(context.Context) error { t.Fatal("refused create saved"); return nil })
				case "start":
					err = h.steps().Start(ctx, folder, h)
				case "rebuild":
					err = h.steps().Rebuild(ctx, folder, h)
				}
				kind := KindBindingRefused
				if h.hidden {
					kind = KindBindingOutsideGrant
				}
				wantKind(t, err, kind)
				after := h.selection()
				if after.Revision != before.Revision || !slices.Equal(after.Policies, selected) || after.AppliedRevision != nil || after.ApplyFailure == nil || after.ApplyFailure.Kind != kind {
					t.Fatalf("refusal kept an applied selection: %+v", after)
				}
				if strings.ContainsAny(after.ApplyFailure.Message, "\r\n") || !strings.Contains(h.logged.String(), after.ApplyFailure.Message+"\n") {
					t.Fatalf("failure not recorded on one console line: %+v; console %q", after.ApplyFailure, h.logged.String())
				}
				if !reflect.DeepEqual(h.bindings, bindings) {
					t.Fatal("refusal changed the binding")
				}
				if scenario == "empty-existing" {
					if h.changes != 1 || h.binds != 0 {
						t.Fatalf("change %d bind %d", h.changes, h.binds)
					}
				} else if h.binds != 1 || h.changes != 0 {
					t.Fatalf("change %d bind %d", h.changes, h.binds)
				}
				for _, call := range h.calls {
					if call == "build" || call == "create" || call == "up" {
						t.Fatalf("refusal brought up container: %v", h.calls)
					}
				}
			})
		}
	}
}

func TestInitialStaleIDDoesNotConsumeTheChangeRetry(t *testing.T) {
	h := newPolicyHost(t, []string{"workspace", "ssh"})
	h.existing([]string{"workspace"})
	binding := h.bindings["existing"]
	delete(h.bindings, binding.ID)
	binding.ID = "replacement"
	h.bindings[binding.ID] = binding
	h.stale = 1
	if err := h.steps().ApplyPolicies(context.Background(), folder, h); err != nil {
		t.Fatal(err)
	}
	if h.changes != 2 || h.binds != 0 || h.selection().AppliedRevision == nil {
		t.Fatalf("changes %d binds %d selection %+v", h.changes, h.binds, h.selection())
	}
}

func TestPolicyApplyKeepsAnAbsentAccessGroupWithoutReadingDefinition(t *testing.T) {
	h := newPolicyHost(t, []string{"workspace", "ssh"})
	h.existing([]string{"workspace"})
	binding := h.bindings["existing"]
	binding.Settings.AccessGroup = nil
	h.bindings[binding.ID] = binding
	h.definedErr = errors.New("definition cannot be parsed")
	if err := h.steps().ApplyPolicies(context.Background(), folder, h); err != nil {
		t.Fatal(err)
	}
	binding = h.bindings["existing"]
	if h.changes != 1 || binding.Settings.AccessGroup != nil || !slices.Equal(binding.Policies, []string{"ssh", "workspace"}) || h.selection().AppliedRevision == nil {
		t.Fatalf("binding %+v selection %+v", binding, h.selection())
	}
}

// interruptedPolicyWrite stops after Wyrwood saves a pending mutation but before
// applySelection receives its outcome. A panic also bypasses error-only cleanup.
type interruptedPolicyWrite struct {
	*policyHost
	beforeWrite func()
}

func (h interruptedPolicyWrite) Bind(ctx context.Context, name string, wanted wyrwood.Selection) (operator.Binding, error) {
	h.beforeWrite()
	_, _ = h.policyHost.Bind(ctx, name, wanted)
	panic("stopped after pending write")
}

func (h interruptedPolicyWrite) Change(ctx context.Context, binding operator.Binding, wanted wyrwood.Selection) (operator.Binding, error) {
	h.beforeWrite()
	_, _ = h.policyHost.Change(ctx, binding, wanted)
	panic("stopped after pending write")
}

func TestInterruptedPolicyWriteIsUnappliedBeforeMutation(t *testing.T) {
	ctx := context.Background()
	for _, operation := range []string{"bind", "change"} {
		t.Run(operation, func(t *testing.T) {
			h := newPolicyHost(t, []string{"workspace", "ssh"})
			// A nameless apply or an earlier successful job applied this revision.
			if err := h.steps().ApplyPolicies(ctx, folder, h); err != nil {
				t.Fatal(err)
			}
			revision := h.selection().Revision
			if operation == "change" {
				h.existing([]string{"workspace"})
			} else {
				h.hold("sample", "container-sample", true)
			}
			// Model a previously confirmed binding which Wyrwood later removed
			// or edited. HoldName itself now invalidates a new current name.
			if err := h.data.Applied(ctx, "sample", revision); err != nil {
				t.Fatal(err)
			}
			h.pending = 1
			var atWrite selection
			steps := h.steps()
			steps.opts.Bindings = interruptedPolicyWrite{h, func() { atWrite = h.selection() }}
			func() {
				defer func() {
					if got := recover(); got != "stopped after pending write" {
						t.Fatalf("interruption: %v", got)
					}
				}()
				_ = steps.ApplyPolicies(ctx, folder, h)
				t.Fatal("write was not interrupted")
			}()
			after := h.selection()
			if atWrite.AppliedRevision != nil || after.AppliedRevision != nil || after.ApplyFailure != nil || after.Revision != revision {
				t.Fatalf("interrupted write still applied: at write %+v, after %+v", atWrite, after)
			}
			if len(h.bindings) != 1 {
				t.Fatalf("pending bindings: %+v", h.bindings)
			}
			for _, binding := range h.bindings {
				if binding.Applied {
					t.Fatal("interruption did not leave a pending binding")
				}
			}
			// The next apply can finish the saved mutation at the same revision.
			if err := h.steps().ApplyPolicies(ctx, folder, h); err != nil {
				t.Fatal(err)
			}
			repaired := h.selection()
			if repaired.AppliedRevision == nil || *repaired.AppliedRevision != revision {
				t.Fatalf("retry did not repair selection: %+v", repaired)
			}
		})
	}
}

func TestPlainJobsRecordNamelessSelectionImmediately(t *testing.T) {
	for _, operation := range []string{"create", "start", "rebuild"} {
		t.Run(operation, func(t *testing.T) {
			h := newPolicyHost(t, []string{"workspace"})
			plain := h.definitions[folder]
			plain.Block = nil
			plain.ContainerName = ""
			h.definitions[folder] = plain
			steps := h.steps()
			var err error
			switch operation {
			case "create":
				err = steps.Create(context.Background(), folder, h, func(context.Context) error { return nil })
			case "start":
				err = steps.Start(context.Background(), folder, h)
			case "rebuild":
				err = steps.Rebuild(context.Background(), folder, h)
			}
			if err != nil {
				t.Fatal(err)
			}
			got := h.selection()
			if got.AppliedRevision == nil || *got.AppliedRevision != got.Revision || got.ApplyFailure != nil || h.held("sample").Current() != "" {
				t.Fatalf("successful plain job left policies pending: %+v", got)
			}
			if h.policyReads != 1 || h.binds != 0 || h.changes != 0 {
				t.Fatal("nameless job did not check grant or contacted binding")
			}
		})
	}
}

// interruptedNameChange stops on the first network call after HoldName, before
// applySelection can reach Applying or any binding write.
type interruptedNameChange struct{ *policyHost }

func (h interruptedNameChange) Policies(context.Context) (operator.Grant, []operator.Policy, error) {
	panic("stopped after holding current name")
}

func TestInterruptedCurrentNameChangeIsUnappliedBeforeNetwork(t *testing.T) {
	ctx := context.Background()
	for _, previous := range []string{"nameless", "bound"} {
		t.Run(previous, func(t *testing.T) {
			h := newPolicyHost(t, []string{"workspace"})
			if previous == "bound" {
				h.existing([]string{"workspace"})
			}
			if err := h.steps().ApplyPolicies(ctx, folder, h); err != nil {
				t.Fatal(err)
			}
			revision := h.selection().Revision
			if h.selection().AppliedRevision == nil {
				t.Fatal("setup not applied")
			}
			def := h.definitions[folder]
			def.ContainerName = "container-b"
			h.definitions[folder] = def
			steps := h.steps()
			steps.opts.Bindings = interruptedNameChange{h}
			func() {
				defer func() {
					if got := recover(); got != "stopped after holding current name" {
						t.Fatalf("interruption: %v", got)
					}
				}()
				_ = steps.Rebuild(ctx, folder, h)
				t.Fatal("name change was not interrupted")
			}()
			// Read through a fresh database handle, as the next process would.
			reopened, err := agentstore.Open(h.data.Path())
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			after, err := reopened.Holding(ctx, "sample")
			if err != nil {
				t.Fatal(err)
			}
			held := after.Held
			if held.Current() != "container-b" || after.AppliedRevision != nil || after.Failure != nil || h.binds != 0 || h.changes != 0 {
				t.Fatalf("interruption left old observation: %+v held %+v writes %d/%d", after, held, h.binds, h.changes)
			}
			if err := h.steps().ApplyPolicies(ctx, folder, h); err != nil {
				t.Fatal(err)
			}
			repaired := h.selection()
			binding, found, err := h.Read(ctx, "container-b")
			if err != nil || !found || !binding.Applied || repaired.AppliedRevision == nil || *repaired.AppliedRevision != revision {
				t.Fatalf("retry: %+v binding %+v, %v", repaired, binding, err)
			}
		})
	}
}

func TestPlainJobKeepsOutsideGrantFailure(t *testing.T) {
	ctx := context.Background()
	h := newPolicyHost(t, []string{"ssh"})
	plain := h.definitions[folder]
	plain.Block = nil
	plain.ContainerName = ""
	h.definitions[folder] = plain
	h.allowed = []string{"workspace"}
	wantKind(t, h.steps().ApplyPolicies(ctx, folder, h), KindPolicyOutsideGrant)
	before := h.selection()
	if err := h.steps().Start(ctx, folder, h); err != nil {
		t.Fatal(err)
	}
	after := h.selection()
	if after.AppliedRevision != nil || after.ApplyFailure == nil || !reflect.DeepEqual(after.ApplyFailure, before.ApplyFailure) {
		t.Fatalf("failure lost: before %+v after %+v", before, after)
	}
}

func TestReplacedBindingChangeRetriesOnce(t *testing.T) {
	for _, replacements := range []int{1, 2} {
		t.Run(fmt.Sprint(replacements), func(t *testing.T) {
			h := newPolicyHost(t, []string{"workspace", "ssh"})
			h.existing([]string{"workspace"})
			h.replacements = replacements
			err := h.steps().ApplyPolicies(context.Background(), folder, h)
			if replacements == 1 {
				if err != nil {
					t.Fatal(err)
				}
				b := h.bindings["replacement-1"]
				if h.changes != 2 || h.binds != 0 || h.selection().AppliedRevision == nil || !slices.Equal(b.Policies, []string{"ssh", "workspace"}) {
					t.Fatalf("binding %+v selection %+v changes %d", b, h.selection(), h.changes)
				}
			} else {
				wantKind(t, err, KindBindingRefused)
				if h.changes != 2 || h.selection().AppliedRevision != nil {
					t.Fatalf("changes %d selection %+v", h.changes, h.selection())
				}
			}
		})
	}
}

// While the controller does not have a workspace's selection, a job that could change
// its binding fails before it does anything, also when the definition no longer
// declares it and the job would retire it.
func TestNoJobChangesABindingWhoseSelectionIsNotImported(t *testing.T) {
	for name, job := range map[string]func(*Steps, *policyHost) error{
		"start":   func(s *Steps, h *policyHost) error { return s.Start(t.Context(), folder, h) },
		"rebuild": func(s *Steps, h *policyHost) error { return s.Rebuild(t.Context(), folder, h) },
		"apply":   func(s *Steps, h *policyHost) error { return s.ApplyPolicies(t.Context(), folder, h) },
	} {
		for _, declared := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s declared=%t", name, declared), func(t *testing.T) {
				h := newPolicyHost(t, nil)
				h.existing([]string{"workspace", "ssh"})
				h.assignment.SelectionImported = false
				if !declared {
					h.definitions[folder] = devcontainer.Definition{}
				}
				wantKind(t, job(h.steps(), h), KindUnavailable)
				if h.changes != 0 || h.binds != 0 || len(h.unbound) != 0 || len(h.calls) != 0 || h.held("sample").Current() != "container-sample" || h.selection().AppliedRevision != nil {
					t.Fatalf("changes %d, binds %d, unbound %v, calls %v", h.changes, h.binds, h.unbound, h.calls)
				}
			})
		}
	}
}

// identified has the host know a binding of a name by this ID.
func (h *policyHost) identified(name, id string) {
	h.t.Helper()
	if err := h.data.BindingID(context.Background(), "sample", name, id); err != nil {
		h.t.Fatal(err)
	}
}

// What stands for a workspace's binding is what Wyrwood shows of its current name, and
// what its definition declared to an earlier release when that is nothing. When Wyrwood
// does not answer, or cannot be asked, there is no answer either.
func TestABindingIsReadForTheController(t *testing.T) {
	declared := agentstore.Declared{Policies: []string{"legacy"}, Values: map[string]string{"account": "crew"}}
	for name, tc := range map[string]struct {
		prepare func(*policyHost)
		want    []string
	}{
		"its binding":      {func(h *policyHost) { h.existing([]string{"workspace", "ssh"}) }, []string{"workspace", "ssh"}},
		"no binding shown": {func(h *policyHost) { h.hold("sample", "container-sample", true) }, []string{"legacy"}},
		"one hidden that is not known": {func(h *policyHost) {
			h.existing([]string{"workspace"})
			h.identified("container-sample", "")
			h.hidden = true
		}, []string{"legacy"}},
		"by the ID of one that is gone": {func(h *policyHost) {
			h.hold("sample", "container-sample", true)
			h.identified("container-sample", "binding-of-another-time")
		}, []string{"legacy"}},
		"no current name": {func(h *policyHost) { h.hold("sample", "container-old", false) }, []string{"legacy"}},
	} {
		h := newPolicyHost(t, nil)
		if err := h.data.Update(t.Context(), func(tx *agentstore.Tx) error {
			return tx.Add(agentstore.Workspace{Name: "sample", Declared: &declared})
		}); err != nil {
			t.Fatal(err)
		}
		tc.prepare(h)
		got, err := h.steps().Binding(t.Context(), "sample")
		if err != nil || !slices.Equal(got.Policies, tc.want) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
		if len(h.calls) != 0 || h.changes != 0 || h.binds != 0 {
			t.Errorf("%s: reading it changed something: %v", name, h.calls)
		}
	}
	h := newPolicyHost(t, nil)
	h.existing([]string{"workspace"})
	if _, err := New(Options{Runtime: h.host, Data: h.data}).Binding(t.Context(), "sample"); err == nil {
		t.Error("a host without Wyrwood read a binding")
	}
	// The host knows that there is one, and nobody shows what it holds.
	h.hidden = true
	if got, err := h.steps().Binding(t.Context(), "sample"); !errors.Is(err, operator.ErrOutsideGrant) {
		t.Errorf("a binding that the grant hides holds %+v, %v", got, err)
	}
	away := newHost(t)
	away.hold("sample", "container-sample", true)
	away.readErr = operator.ErrUnreachable
	if _, err := away.steps().Binding(t.Context(), "sample"); !errors.Is(err, operator.ErrUnreachable) {
		t.Errorf("while Wyrwood is away: %v", err)
	}
}
