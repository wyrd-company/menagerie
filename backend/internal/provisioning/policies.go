// ---
// relationships:
//   implements: menagerie
//   references: workspace-api
// ---

package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/grant"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/wyrwood"
	"github.com/wyrd-company/wyrwood/operator"
)

// PolicyBindings provides revisioned binding reads and changes, and a fresh
// grant for every decision. The name-only Read can omit hidden bindings.
type PolicyBindings interface {
	Bindings
	Get(context.Context, string) (operator.Binding, error)
	Change(context.Context, operator.Binding, wyrwood.Selection) (operator.Binding, error)
	Policies(context.Context) (operator.Grant, []operator.Policy, error)
}

const (
	KindPolicyOutsideGrant = "policy-outside-grant"
	KindBindingChanged     = "binding-changed"
	KindBindingPending     = "binding-pending"
	KindBindingRefused     = "binding-refused"
)

func fail(kind, message string) error { return &jobs.Failure{Kind: kind, Err: errors.New(message)} }

// ApplyPolicies applies the assignment's selection without changing workspace files or
// starting its container. Existing bindings supply their own access group.
func (s *Steps) ApplyPolicies(ctx context.Context, folder string, p devcontainer.Progress) error {
	if err := p.Phase("bind"); err != nil {
		return err
	}
	workspace := filepath.Base(folder)
	if err := s.imported(ctx, workspace); err != nil {
		return err
	}
	held, err := s.opts.Data.Held(ctx, workspace)
	if err != nil {
		return err
	}
	return s.applySelection(ctx, folder, held.Current(), nil, p)
}

func (s *Steps) policyClient() (PolicyBindings, error) {
	client, ok := s.opts.Bindings.(PolicyBindings)
	if !ok {
		return nil, fail(KindUnavailable, "Configure provisioning.wyrwood with a controller that supports binding changes.")
	}
	return client, nil
}

// imported fails a job of a workspace whose selection the controller does not have, so
// that no binding is changed from one it never had. It says why the binding could not
// be read, when it still cannot.
func (s *Steps) imported(ctx context.Context, workspace string) error {
	if s.assignment.SelectionImported {
		return nil
	}
	if _, err := s.Binding(ctx, workspace); err != nil {
		return fail(KindUnavailable, err.Error())
	}
	return fail(KindUnavailable, "The workspace's policy selection still needs to be imported from Wyrwood; run the job again.")
}

// Binding reads what the binding of a workspace's current name holds. When it has no
// such name, or Wyrwood shows no binding of it, that is what the workspace's definition
// declared to an earlier release. The controller takes its selection from it. An
// error says nothing of the binding. Neither does a name that Wyrwood does not list when the
// binding is known by its ID and the grant hides it: that is an error too.
func (s *Steps) Binding(ctx context.Context, workspace string) (agentprotocol.Binding, error) {
	holding, err := s.opts.Data.Holding(ctx, workspace)
	if err != nil {
		return agentprotocol.Binding{}, err
	}
	declared := agentprotocol.Binding{Policies: holding.Declared.Policies, Values: holding.Declared.Values}
	name := holding.Held.Current()
	if name == "" {
		return declared, nil
	}
	client, err := s.policyClient()
	if err != nil {
		return agentprotocol.Binding{}, err
	}
	for _, n := range holding.Held.Names {
		if n.Name != name || n.BindingID == "" || n.Agent != s.opts.Agent {
			continue
		}
		binding, err := client.Get(ctx, n.BindingID)
		if err == nil && binding.Key.Kind == operator.KeyName && binding.Key.Value == name {
			return agentprotocol.Binding{Policies: binding.Policies, Values: binding.Settings.Values}, nil
		}
		if err != nil && !errors.Is(err, operator.ErrNotFound) {
			return agentprotocol.Binding{}, err
		}
	}
	binding, found, err := client.Read(ctx, name)
	if err != nil {
		return agentprotocol.Binding{}, err
	}
	if !found {
		return declared, nil
	}
	if err := s.opts.Data.BindingID(ctx, workspace, name, binding.ID); err != nil {
		return agentprotocol.Binding{}, err
	}
	return agentprotocol.Binding{Policies: binding.Policies, Values: binding.Settings.Values}, nil
}

// desired is what the binding is to hold: the assignment's policies and the values that
// they read. A value that no job has named yet is named here.
func (s *Steps) desired(ctx context.Context, workspace string) (wyrwood.Selection, error) {
	selected := s.assignment.Policies
	if s.opts.Bindings == nil && len(selected) == 0 {
		return wyrwood.Selection{Policies: []string{}, Values: map[string]string{}}, nil
	}
	client, err := s.policyClient()
	if err != nil {
		return wyrwood.Selection{}, err
	}
	_, policies, err := client.Policies(ctx)
	if err != nil {
		return wyrwood.Selection{}, err
	}
	valueNames := []string{}
	for _, p := range policies {
		if slices.Contains(selected, p.Name) {
			valueNames = append(valueNames, p.ValueNames...)
		}
	}
	if err := covered(selected, policies); err != nil {
		return wyrwood.Selection{}, err
	}
	named, err := s.opts.Data.NameFor(ctx, s.assignment, valueNames, "")
	if err != nil {
		return wyrwood.Selection{}, err
	}
	values := map[string]string{}
	for _, name := range valueNames {
		values[name] = named.Values[name]
	}
	return wyrwood.Selection{Policies: selected, Values: values}, nil
}

// covered refuses a selection with a policy that Wyrwood's current list lacks.
func covered(selected []string, policies []operator.Policy) error {
	outside := grant.Outside(selected, PolicyNames(policies))
	if len(outside) == 0 {
		return nil
	}
	return fail(KindPolicyOutsideGrant, grant.Refusal(outside))
}

func (s *Steps) applySelection(ctx context.Context, folder, name string, group *uint32, p devcontainer.Progress) (err error) {
	workspace := filepath.Base(folder)
	revision := s.assignment.SelectionRevision
	wanted, err := s.desired(ctx, workspace)
	defer func() {
		if err != nil {
			kind := "operation-failed"
			var failure *jobs.Failure
			if errors.As(err, &failure) {
				kind = failure.Kind
			}
			message := wyrwood.OneLine(err.Error())
			fmt.Fprintln(p.Log(""), message)
			// The job's context may have ended; saving its observed failure is bounded
			// separately so the workspace still shows why its selection was not applied.
			recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			err = errors.Join(err, s.opts.Data.ApplyFailed(recordCtx, workspace, revision, agentstore.ApplyFailure{Kind: kind, Message: message}))
		}
	}()
	if err != nil {
		return err
	}
	if name == "" {
		return s.opts.Data.Applied(ctx, workspace, revision)
	}
	client, err := s.policyClient()
	if err != nil {
		return err
	}
	waitCtx, cancel := context.WithTimeout(ctx, s.opts.Wait)
	defer cancel()
	changed, pending := 0, 0
	wrote := false
	for {
		binding, found, e := s.resolve(waitCtx, client, workspace, name)
		if errors.Is(e, operator.ErrNotFound) {
			// A stale ID before any mutation only changes how we resolve the
			// name. The once-only retry bounds races after a write attempt.
			if !wrote {
				continue
			}
			if changed >= 1 {
				return fail(KindBindingChanged, "The binding of "+name+" disappeared again while Menagerie was applying its selection. Retry the job.")
			}
			changed++
			continue
		}
		if e != nil {
			return bindingFailure(name, e)
		}
		if group != nil {
			wanted.AccessGroup = group
		} else if found {
			wanted.AccessGroup = binding.Settings.AccessGroup
		} else {
			if e := p.Here(); e != nil {
				return e
			}
			definition, e := s.opts.Runtime.Definition(folder)
			if gone := p.Here(); gone != nil {
				return gone
			}
			if e != nil {
				return fail(KindInvalid, "Cannot read the definition for missing binding "+name+": "+e.Error())
			}
			declaration, e := Parse(definition)
			if e != nil {
				return fail(KindInvalid, "Cannot read a declaration for missing binding "+name+": "+e.Error())
			}
			if declaration == nil || declaration.ContainerName != name {
				return fail(KindInvalid, "The missing binding of "+name+" needs an accepted declaration naming that container.")
			}
			wanted.AccessGroup = &declaration.Wyrwood.AccessGroup
		}
		if found && matches(binding, wanted) && binding.Applied {
			return s.opts.Data.Applied(ctx, workspace, revision)
		}
		// Refresh the grant immediately before every mutation, including retries.
		_, policies, e := client.Policies(waitCtx)
		if e != nil {
			return e
		}
		if e = covered(wanted.Policies, policies); e != nil {
			return e
		}
		if e = p.Here(); e != nil {
			return e
		}
		// Persist before the external write: even a crash or panic before its
		// outcome must leave this revision unapplied for startup to retry.
		if e = s.opts.Data.Applying(ctx, workspace, revision); e != nil {
			return e
		}
		wrote = true
		if found {
			reportChanges(binding, wanted, p)
			binding, e = client.Change(waitCtx, binding, wanted)
		} else {
			binding, e = client.Bind(waitCtx, name, wanted)
		}
		if binding.ID != "" {
			if recordErr := s.opts.Data.BindingID(ctx, workspace, name, binding.ID); recordErr != nil {
				return recordErr
			}
		}
		switch {
		case found && errors.Is(e, operator.ErrNotFound):
			if changed >= 1 {
				return bindingFailure(name, e)
			}
			changed++
			if err = s.opts.Data.BindingID(ctx, workspace, name, ""); err != nil {
				return err
			}
			continue
		case errors.Is(e, operator.ErrRevisionDiffers), errors.Is(e, operator.ErrBindingDiffers):
			if changed >= 1 {
				return fail(KindBindingChanged, "The binding of "+name+" changed twice while Menagerie was applying its selection. Retry the job.")
			}
			changed++
			// BindingDiffers means a different binding appeared under the name.
			if errors.Is(e, operator.ErrBindingDiffers) {
				if err = s.opts.Data.BindingID(ctx, workspace, name, ""); err != nil {
					return err
				}
			}
			continue
		case errors.Is(e, operator.ErrPending):
			if pending >= 3 {
				return fail(KindBindingPending, "Wyrwood saved the binding of "+name+" but OpenBao has not applied it after three retries. Retry the apply to finish it.")
			}
			pending++
			timer := time.NewTimer(s.opts.Poll)
			select {
			case <-waitCtx.Done():
				timer.Stop()
				return fail(KindBindingPending, "Wyrwood's binding of "+name+" is still pending: "+waitCtx.Err().Error())
			case <-timer.C:
			}
			continue
		case e != nil:
			return bindingFailure(name, e)
		}
		// Success is proved by the next read, never by the write's response alone.
	}
}

func (s *Steps) resolve(ctx context.Context, client PolicyBindings, workspace, name string) (operator.Binding, bool, error) {
	held, err := s.opts.Data.Held(ctx, workspace)
	if err != nil {
		return operator.Binding{}, false, err
	}
	for _, n := range held.Names {
		if n.Name != name {
			continue
		}
		if n.Agent != "" && n.Agent != s.opts.Agent {
			return operator.Binding{}, false, operator.ErrOutsideGrant
		}
		if n.BindingID != "" {
			binding, e := client.Get(ctx, n.BindingID)
			if e == nil {
				if binding.Agent != s.opts.Agent || binding.Key.Kind != operator.KeyName || binding.Key.Value != name {
					return operator.Binding{}, false, operator.ErrOutsideGrant
				}
				return binding, true, nil
			}
			if !errors.Is(e, operator.ErrNotFound) {
				return operator.Binding{}, false, e
			}
			if e = s.opts.Data.BindingID(ctx, workspace, name, ""); e != nil {
				return operator.Binding{}, false, e
			}
			return operator.Binding{}, false, operator.ErrNotFound
		}
	}
	binding, found, err := client.Read(ctx, name)
	if err == nil && found {
		err = s.opts.Data.BindingID(ctx, workspace, name, binding.ID)
	}
	return binding, found, err
}

func matches(binding operator.Binding, wanted wyrwood.Selection) bool {
	actual := slices.Clone(binding.Policies)
	desired := slices.Clone(wanted.Policies)
	slices.Sort(actual)
	slices.Sort(desired)
	return slices.Equal(actual, desired) && maps.Equal(binding.Settings.Values, wanted.Values) && sameAccessGroup(binding.Settings.AccessGroup, wanted.AccessGroup)
}

func sameAccessGroup(a, b *uint32) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func bindingFailure(name string, err error) error {
	if errors.Is(err, operator.ErrOutsideGrant) {
		return fail(KindBindingOutsideGrant, "Wyrwood answers that the binding of "+name+" is outside the operator key's grant; edit the key's grant in the Wyrwood web interface, then retry the job.")
	}
	// Task 23's operator-key diagnostics stay intact.
	if errors.Is(err, operator.ErrNotApproved) || errors.Is(err, operator.ErrKeySelection) || errors.Is(err, operator.ErrUnreachable) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fail(KindBindingRefused, wyrwood.OneLine(err.Error()))
}

func reportChanges(before operator.Binding, wanted wyrwood.Selection, p devcontainer.Progress) {
	out := p.Log("")
	for _, policy := range wanted.Policies {
		if !slices.Contains(before.Policies, policy) {
			fmt.Fprintln(out, "adding policy", policy)
		}
	}
	for _, policy := range before.Policies {
		if !slices.Contains(wanted.Policies, policy) {
			fmt.Fprintln(out, "removing policy", policy)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(wanted.Values)) {
		value := wanted.Values[name]
		if old, ok := before.Settings.Values[name]; !ok || old != value {
			fmt.Fprintln(out, "setting value", name, "to", value)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(before.Settings.Values)) {
		if _, ok := wanted.Values[name]; !ok {
			fmt.Fprintln(out, "removing value", name)
		}
	}
	if !sameAccessGroup(before.Settings.AccessGroup, wanted.AccessGroup) {
		if wanted.AccessGroup == nil {
			fmt.Fprintln(out, "clearing access group")
		} else {
			fmt.Fprintln(out, "setting access group to", *wanted.AccessGroup)
		}
	}
	if !before.Applied {
		fmt.Fprintln(out, "finishing Wyrwood's pending assignment")
	}
}

// PolicyNames is the sorted list returned by a fresh policy-list.
func PolicyNames(policies []operator.Policy) []string {
	names := []string{}
	for _, policy := range policies {
		names = append(names, policy.Name)
	}
	slices.Sort(names)
	return names
}

// ValidWorkspaceIdentity is shared by the create request and key issuance.
func ValidWorkspaceIdentity(name string) bool {
	return len(name) > 0 && len(name) <= 63 && xolotlNamePattern.MatchString(name)
}

// DeclaredSelection reads what a definition declares of its workspace's selection and
// key to an earlier release, independent of whether today's declaration parser accepts
// the rest of the block.
func DeclaredSelection(def devcontainer.Definition) ([]string, map[string]string, *Key) {
	var raw struct {
		Wyrwood struct {
			Policies []string          `json:"policies"`
			Values   map[string]string `json:"values"`
		} `json:"wyrwood"`
	}
	_ = json.Unmarshal(def.Block, &raw)
	var key *Key
	if k, ok := DeclaredKey(def.Block); ok {
		key = &k
	}
	return raw.Wyrwood.Policies, raw.Wyrwood.Values, key
}
