// ---
// relationships:
//   validates: workspace-moves
// ---

package provisioning

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
)

const sampleMove = "ffffffffffffffffffffffffffffffff"

// anOldCopy is what a move left on its source: a folder and two volumes, and nothing that the host
// holds.
func anOldCopy(t *testing.T) (*host, *Steps, string) {
	t.Helper()
	h, s, at := aCopy(t)
	ctx := t.Context()
	if err := h.data.Hold(ctx, "sample", agentstore.Move{ID: sampleMove, Side: "source", Containers: []byte(`[]`)}); err != nil {
		t.Fatal(err)
	}
	if err := s.LetGo(ctx, at, h); err != nil {
		t.Fatal(err)
	}
	if err := h.data.Leave(ctx, "sample", agentstore.Copy{MoveID: sampleMove, Made: map[string]string{"sample-cache": "one", "sample-data": "two"}, Copy: agentprotocol.Copy{State: "old", Bytes: 10}}); err != nil {
		t.Fatal(err)
	}
	return h, s, at
}

// TestLettingGoKeepsTheKey removes the containers before anything else, revokes nothing and
// forgets what this host held.
func TestLettingGoKeepsTheKey(t *testing.T) {
	h, _, _ := anOldCopy(t)
	h.wantCalls(t, "remove-containers", "unbind container-sample", "remove-socket")
	held, err := h.data.Held(t.Context(), "sample")
	if err != nil || !held.Empty() {
		t.Errorf("the host still holds %+v, %v", held, err)
	}
}

func TestRemovingAnOldCopyRemovesItsVolumes(t *testing.T) {
	h, s, at := anOldCopy(t)
	h.usedVolume = "sample-data"
	if err := h.removesCopy(s, at); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(h.calls, "remove-volume sample-cache of one") || !slices.Contains(h.calls, "remove-folder") {
		t.Errorf("did %v", h.calls)
	}
	if text := h.logged.String(); !strings.Contains(text, "left the volume sample-data") || !strings.Contains(text, "removed the volume sample-cache") {
		t.Errorf("the console says %s", text)
	}
	if c, err := h.data.Copy(t.Context(), "sample"); err != nil || c != nil {
		t.Errorf("the host still has the copy %+v, %v", c, err)
	}
}

// TestACopyThatIsBeingMadeStays is of a move that this host takes part in.
func TestACopyThatIsBeingMadeStays(t *testing.T) {
	h, s, at := anOldCopy(t)
	if err := h.data.Hold(t.Context(), "sample", agentstore.Move{ID: strings.Repeat("9", 32), Side: "destination", Containers: []byte(`[]`)}); err != nil {
		t.Fatal(err)
	}
	if err := h.removesCopy(s, at); !errors.Is(err, agentstore.ErrNoCopy) {
		t.Errorf("the copy was removed: %v", err)
	}
}

// TestAMovedStartHoldsItsContainersBeforeTheyRun is of both kinds of definition.
func TestAMovedStartHoldsItsContainersBeforeTheyRun(t *testing.T) {
	for name, provisioned := range map[string]bool{"with a declaration": true, "without one": false} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			if provisioned {
				h.provisioned()
			}
			at := sampleAt(t, h, true)
			err := h.steps().StartMoved(t.Context(), at, h, func(context.Context) error { return h.note("hold") })
			if err != nil {
				t.Fatal(err)
			}
			created, held, up := slices.Index(h.calls, "create"), slices.Index(h.calls, "hold"), slices.Index(h.calls, "up")
			if created < 0 || held < created || up < held {
				t.Errorf("did %v", h.calls)
			}
			h = newHost(t)
			if err := h.steps().StartMoved(t.Context(), sampleAt(t, h, true), h, func(context.Context) error { return errors.New("no") }); err == nil || slices.Contains(h.calls, "up") {
				t.Errorf("the workspace was started without the hold: %v", err)
			}
		})
	}
}
