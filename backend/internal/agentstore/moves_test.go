// ---
// relationships:
//   validates: workspace-moves
// ---

package agentstore

import (
	"path/filepath"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// TestOnlyAWorkspaceTakesACopy assigns the name of a copy, first for a create, whose workspace no
// folder that is there is.
func TestOnlyAWorkspaceTakesACopy(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	if err := s.Update(ctx, func(tx *Tx) error { return tx.HasFolders([]string{"alpha"}, "root") }); err != nil {
		t.Fatal(err)
	}
	if err := s.Leave(ctx, "alpha", Copy{MoveID: "one", Copy: agentprotocol.Copy{State: agentprotocol.CopyOld}}); err != nil {
		t.Fatal(err)
	}
	for revision, c := range []struct {
		role string
		copy bool
	}{{agentprotocol.RoleCreating, true}, {agentprotocol.RoleActive, false}} {
		_, added, err := s.Assign(ctx, int64(revision+1), []agentprotocol.Assignment{{Workspace: "alpha", WorkspaceID: "new", Role: c.role}}, "process")
		if err != nil {
			t.Fatal(err)
		}
		is, err := s.Copy(ctx, "alpha")
		if err != nil || (is != nil) != c.copy || len(added) != 1 {
			t.Errorf("once it is assigned as %s the copy is %+v, %v, and %v are looked at", c.role, is, err, added)
		}
	}
}
