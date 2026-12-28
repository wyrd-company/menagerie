package provisioning

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// leftBy is the progress of a job whose workspace root has gone once gone says so.
type leftBy struct {
	*host
	gone func() bool
}

func (l leftBy) Here() error {
	if l.gone() {
		return &workspace.Unusable{Message: "the root went"}
	}
	return nil
}

func (l leftBy) Phase(name string) error {
	if err := l.Here(); err != nil {
		return err
	}
	return l.host.Phase(name)
}

// What a definition no longer declares is released one after another, and each answer takes
// its time. Once the root has gone, nothing more is.
func TestNothingMoreIsReleasedOnceTheRootHasGone(t *testing.T) {
	every := []string{"plain-start", "unbind container-old", "unbind container-sample", "revoke host-sample/sample"}
	for i, at := range every {
		t.Run(at, func(t *testing.T) {
			h := newHost(t)
			h.definitions[folder] = devcontainer.Definition{ContainerName: "container-sample"}
			h.provisioned()
			h.hold("sample", "container-old", false)
			err := h.steps().Start(context.Background(), folder, leftBy{h, func() bool {
				h.Lock()
				defer h.Unlock()
				return slices.Contains(h.calls, at)
			}})
			if i < len(every)-1 && !errors.As(err, new(*workspace.Unusable)) {
				t.Errorf("the job ended with %v", err)
			}
			h.wantCalls(t, every[:i+1]...)
			held := h.held("sample")
			if left := len(held.Names) + len(held.Keys); left != len(every)-1-i {
				t.Errorf("the host holds %+v", held)
			}
		})
	}
}

func TestNoBindingChangesOnceTheRootHasGone(t *testing.T) {
	h := newPolicyHost(t, []string{"workspace", "ssh"})
	h.existing([]string{"workspace"})
	err := h.steps().ApplyPolicies(context.Background(), folder, leftBy{h.host, func() bool { return h.policyReads > 1 }})
	if !errors.As(err, new(*workspace.Unusable)) {
		t.Errorf("the job ended with %v", err)
	}
	if h.policyReads < 2 || h.changes != 0 || h.binds != 0 || h.selection().AppliedRevision != nil {
		t.Errorf("after %d reads the binding changed %d times, and was made %d times", h.policyReads, h.changes, h.binds)
	}
}

// The definition is read for a binding that is missing. When the root went as Wyrwood answered,
// or as it was read, it is the root that is away, and not the definition that is not valid.
func TestAMissingBindingWithoutTheRootBlamesNoDefinition(t *testing.T) {
	for name, c := range map[string]struct {
		gone  func(h *policyHost) bool
		reads int
	}{
		"before it is read": {func(h *policyHost) bool { return h.policyReads > 0 }, 0},
		"as it is read":     {func(h *policyHost) bool { return h.defined > 0 }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHost(t, []string{"workspace"})
			h.hold("sample", "container-sample", true)
			h.definedErr = errors.New("no such file")
			err := h.steps().ApplyPolicies(context.Background(), folder, leftBy{h.host, func() bool { return c.gone(h) }})
			if !errors.As(err, new(*workspace.Unusable)) || h.defined != c.reads {
				t.Errorf("the job ended with %v, and read the definition %d times", err, h.defined)
			}
			if failure := h.selection().ApplyFailure; failure == nil || failure.Kind == KindInvalid {
				t.Errorf("the host reports %+v", failure)
			}
		})
	}
}
