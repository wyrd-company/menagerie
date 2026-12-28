package provisioning

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// holderID is the workspace of another host that has the name sample.
var holderID = strings.Repeat("e", 32)

// aCopy is a host with a folder sample, with a repository and work in it, whose name the workspace
// of another host has. This host holds a name and a key for it.
func aCopy(t *testing.T) (*host, *Steps, string) {
	t.Helper()
	h := newHost(t)
	h.provisioned()
	h.volumes = []string{"sample-cache", "sample-data"}
	at := sampleAt(t, h, true)
	for name, content := range map[string]string{".git/HEAD": "ref: refs/heads/sample\n", "work.txt": "not committed\n"} {
		if err := os.WriteFile(filepath.Join(at, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.data.Update(t.Context(), func(tx *agentstore.Tx) error { return tx.HasFolders([]string{"sample"}, "") }); err != nil {
		t.Fatal(err)
	}
	h.assignment = agentprotocol.Assignment{Workspace: "sample", WorkspaceID: holderID, Role: agentprotocol.RoleOldCopy}
	// The host has seen its root.
	if there, err := h.steps().there(t.Context(), at); err != nil || !there {
		t.Fatalf("the folder is there: %t, %v", there, err)
	}
	return h, h.steps(), at
}

func (h *host) removesCopy(s *Steps, at string) error {
	is, err := s.Copy(h.t.Context(), at)
	if err != nil {
		return err
	}
	return s.RemoveCopy(h.t.Context(), at, is, h)
}

func (h *host) assigns(ids ...string) {
	h.t.Helper()
	var assignments []agentprotocol.Assignment
	for _, id := range ids {
		assignments = append(assignments, agentprotocol.Assignment{Workspace: "sample", WorkspaceID: id, Role: agentprotocol.RoleActive, SelectionImported: true})
	}
	revision, err := h.data.Revision(h.t.Context())
	if err == nil {
		_, _, err = h.data.Assign(h.t.Context(), revision+1, assignments, "")
	}
	if err != nil {
		h.t.Fatal(err)
	}
}

// TestRemovingACopyLeavesWhatIsTheOtherWorkspaces removes the folder, its containers and its
// binding. It saves nothing and revokes nothing, and the console names what it left.
func TestRemovingACopyLeavesWhatIsTheOtherWorkspaces(t *testing.T) {
	h, s, at := aCopy(t)
	if err := h.removesCopy(s, at); err != nil {
		t.Fatal(err)
	}
	h.wantCalls(t, "unbind container-sample", "remove-containers", "remove-folder")
	if h.phases[0] != "unbind" || slices.Contains(h.phases, "revoke-key") {
		t.Errorf("the phases are %v", h.phases)
	}
	if !slices.Equal(h.unbound, []string{sampleAgent + "/container-sample"}) {
		t.Errorf("unbound %v", h.unbound)
	}
	h.wantGone(t, "sample")
	if _, err := os.Lstat(at); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder is there: %v", err)
	}
	for _, says := range []string{"it is not backed up", "left the named volumes sample-cache, sample-data\n", "left the Xolotl key host-sample/sample, which the workspace on the other host has\n", "left the backup branch sample,"} {
		if !strings.Contains(h.logged.String(), says) {
			t.Errorf("the console does not say %q:\n%s", says, h.logged.String())
		}
	}
}

// TestARemovalOfACopyThatStoppedCanBeRepeated fails each step. The same request finishes it, and
// asks for nothing twice that is gone.
func TestARemovalOfACopyThatStoppedCanBeRepeated(t *testing.T) {
	for step, repeated := range map[string][]string{
		"unbind container-sample": {"unbind container-sample", "remove-containers", "remove-folder"},
		"remove-containers":       {"remove-containers", "remove-folder"},
		"remove-folder":           {"remove-containers", "remove-folder"},
	} {
		t.Run(step, func(t *testing.T) {
			h, s, at := aCopy(t)
			h.failOn[step] = errors.New("step failed")
			if err := h.removesCopy(s, at); err == nil {
				t.Fatal("no failure")
			}
			if _, err := os.Lstat(filepath.Join(at, "work.txt")); err != nil {
				t.Errorf("the work is gone by a step before the last: %v", err)
			}
			// That this folder goes was decided and stored before the first step.
			if removing, err := h.data.Removing(t.Context(), "sample"); err != nil || removing != idOf(t, at) {
				t.Errorf("the data say that %q is being removed, %v", removing, err)
			}
			h.failOn, h.calls = map[string]error{}, nil
			if err := h.removesCopy(s, at); err != nil {
				t.Fatal(err)
			}
			h.wantCalls(t, repeated...)
			h.wantGone(t, "sample")
		})
	}
}

// TestAFolderInThePlaceOfOneThatBeganToGoStaysOnce has a removal stop once the folder is known by its
// identity, and somebody put another folder there. The request that would finish the removal says
// so and removes nothing, whatever stopped in between, and the one after it removes this folder.
func TestAFolderInThePlaceOfOneThatBeganToGoStaysOnce(t *testing.T) {
	h, s, at := aCopy(t)
	h.failOn["remove-containers"] = errors.New("stopped here")
	if err := h.removesCopy(s, at); err == nil {
		t.Fatal("no failure")
	}
	// Both are there for a moment, so that the second is not the first by its number.
	if err := errors.Join(os.Rename(at, at+".old"), os.MkdirAll(filepath.Join(at, ".git"), 0o755), os.WriteFile(filepath.Join(at, "work.txt"), []byte("somebody's\n"), 0o644), os.RemoveAll(at+".old")); err != nil {
		t.Fatal(err)
	}
	h.failOn, h.calls = map[string]error{}, nil
	err := h.removesCopy(s, at)
	if !errors.Is(err, agentstore.ErrReplacedCopy) {
		t.Fatalf("the request comes to %v", err)
	}
	for _, says := range []string{"nothing was removed", "the folder sample is another one than the one whose removal had begun", "the same request again removes this one"} {
		if !strings.Contains(err.Error(), says) {
			t.Errorf("%q does not say %q", err, says)
		}
	}
	if _, err := os.Lstat(filepath.Join(at, "work.txt")); err != nil || len(h.calls) != 0 {
		t.Errorf("the work is gone: %v, with the calls %v", err, h.calls)
	}
	if removing, err := h.data.Removing(t.Context(), "sample"); err != nil || removing != "" {
		t.Errorf("the data say that %q is being removed, %v", removing, err)
	}
	if err := h.removesCopy(s, at); err != nil {
		t.Fatal(err)
	}
	h.wantGone(t, "sample")
	if _, err := os.Lstat(at); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder is there: %v", err)
	}
}

// TestAFolderThatIsNoCopyStays asks for the removal of a folder that this host does not know as
// one whose name another host has, before the command is taken and once its turn comes. Nothing
// is changed.
func TestAFolderThatIsNoCopyStays(t *testing.T) {
	refused := map[string]func(h *host, at string){
		"it is a workspace of this host": func(h *host, _ string) { h.assigns(strings.Repeat("a", 32)) },
		"it is that very workspace":      func(h *host, _ string) { h.assigns(holderID); h.assigns() },
		"an offer waits": func(h *host, _ string) {
			if err := h.data.Offers(h.t.Context(), "offer", nil); err != nil {
				h.t.Fatal(err)
			}
		},
	}
	for name, change := range refused {
		t.Run(name, func(t *testing.T) {
			h, s, at := aCopy(t)
			change(h, at)
			if err := h.removesCopy(s, at); !errors.Is(err, agentstore.ErrNoCopy) {
				t.Errorf("the command is taken: %v", err)
			}
			h.keeps(at)
		})
		t.Run(name+", once it was taken", func(t *testing.T) {
			h, s, at := aCopy(t)
			is, err := s.Copy(t.Context(), at)
			if err != nil {
				t.Fatal(err)
			}
			change(h, at)
			if err := s.RemoveCopy(t.Context(), at, is, h); !errors.Is(err, agentstore.ErrNoCopy) || !strings.Contains(err.Error(), "nothing was removed") {
				t.Errorf("the job comes to %v", err)
			}
			h.keeps(at)
		})
	}
	t.Run("this host has not found it", func(t *testing.T) {
		h := newHost(t)
		h.assignment = agentprotocol.Assignment{Workspace: "sample", WorkspaceID: holderID, Role: agentprotocol.RoleOldCopy}
		if err := h.removesCopy(h.steps(), sampleAt(t, h, true)); !errors.Is(err, agentstore.ErrNoCopy) || len(h.calls) != 0 {
			t.Errorf("the command is taken: %v, with the calls %v", err, h.calls)
		}
	})
	t.Run("somebody made another one", func(t *testing.T) {
		h, s, at := aCopy(t)
		is, err := s.Copy(t.Context(), at)
		if err != nil {
			t.Fatal(err)
		}
		// Both are there for a moment, so that the second is not the first by its number.
		if err := errors.Join(os.Rename(at, at+".old"), os.MkdirAll(filepath.Join(at, ".git"), 0o755), os.WriteFile(filepath.Join(at, "work.txt"), []byte("somebody's\n"), 0o644), os.RemoveAll(at+".old")); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveCopy(t.Context(), at, is, h); err == nil || !strings.Contains(err.Error(), "another one than when this was asked for; nothing was removed") {
			t.Errorf("the job comes to %v", err)
		}
		h.keeps(at)
	})
	t.Run("it went meanwhile", func(t *testing.T) {
		h, s, at := aCopy(t)
		is, err := s.Copy(t.Context(), at)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(at); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveCopy(t.Context(), at, is, h); err == nil || !strings.Contains(err.Error(), "nothing was removed") {
			t.Errorf("the job comes to %v", err)
		}
		if len(h.calls) != 0 {
			t.Errorf("calls %v", h.calls)
		}
	})
	t.Run("the host has no Wyrwood any more", func(t *testing.T) {
		h, _, at := aCopy(t)
		err := h.removesCopy(h.with(Clients{Keys: h}), at)
		var failure *jobs.Failure
		if !errors.As(err, &failure) || failure.Kind != KindUnavailable || !strings.Contains(err.Error(), "nothing was removed") {
			t.Errorf("the job comes to %v", err)
		}
		h.keeps(at)
	})
	t.Run("Docker does not list the volumes", func(t *testing.T) {
		h, s, at := aCopy(t)
		h.volumesErr = errors.New("no answer")
		if err := h.removesCopy(s, at); err == nil || !strings.Contains(err.Error(), "nothing was removed") {
			t.Errorf("the job comes to %v", err)
		}
		h.keeps(at)
	})
}

// keeps checks that nothing of a folder was touched.
func (h *host) keeps(at string) {
	h.t.Helper()
	if len(h.calls) != 0 {
		h.t.Errorf("calls %v", h.calls)
	}
	if _, err := os.Lstat(filepath.Join(at, "work.txt")); err != nil {
		h.t.Errorf("the work is gone: %v", err)
	}
	if held := h.held("sample"); len(held.Names) != 1 || len(held.Keys) != 1 {
		h.t.Errorf("the host holds %+v", held)
	}
	if removing, err := h.data.Removing(h.t.Context(), "sample"); err != nil || removing != "" {
		h.t.Errorf("the data say that %q is being removed, %v", removing, err)
	}
}

// TestACopyThatBecameAWorkspaceOfThisHostStays gives the folder to a workspace of this host while
// its removal has stopped. The same request is refused then.
func TestACopyThatBecameAWorkspaceOfThisHostStays(t *testing.T) {
	h, s, at := aCopy(t)
	h.failOn["remove-containers"] = errors.New("stopped here")
	if err := h.removesCopy(s, at); err == nil {
		t.Fatal("no failure")
	}
	h.assigns(strings.Repeat("b", 32))
	h.failOn = map[string]error{}
	if err := h.removesCopy(s, at); !errors.Is(err, agentstore.ErrNoCopy) {
		t.Errorf("a workspace of this host is removed as a copy: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(at, "work.txt")); err != nil {
		t.Errorf("the work is gone: %v", err)
	}
}
