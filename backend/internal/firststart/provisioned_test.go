package firststart

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
)

func bound(name string, current bool) agentstore.Name {
	return agentstore.Name{Name: name, Agent: sampleAgent, Current: current}
}

// A host of an earlier release with provisioned workspaces starts with each
// workspace's declared name imported as its current name, recorded on
// provisioning.wyrwood.agent, beside what its retirement record names.
func TestAHostOfAnEarlierReleaseIsTakenOver(t *testing.T) {
	h := newHost(t)
	h.provisioned("alpha", "beta")
	// alpha's upgrade changed its name and key, and its job did not retire the
	// old ones yet.
	h.record("alpha", `{"names":["container-old"],"keys":[{"policy":"host-sample","name":"old"}]}`)
	d := h.started(sampleAgent)
	alpha, beta := d.holds(t, "alpha"), d.holds(t, "beta")
	if !slices.Equal(alpha.Names, []agentstore.Name{bound("container-alpha", true), bound("container-old", false)}) ||
		!slices.Equal(alpha.Keys, []provisioning.Key{{Policy: "host-sample", Name: "alpha"}, {Policy: "host-sample", Name: "old"}}) {
		t.Fatalf("alpha holds %+v", alpha)
	}
	if !slices.Equal(beta.Names, []agentstore.Name{bound("container-beta", true)}) || !slices.Equal(beta.Keys, []provisioning.Key{{Policy: "host-sample", Name: "beta"}}) {
		t.Fatalf("beta holds %+v", beta)
	}
	if left, err := h.records.Workspaces(); err != nil || len(left) != 0 {
		t.Fatalf("records left %v %v", left, err)
	}
	h.logged("imported 3 container names and 3 Xolotl keys")
}

// Each import runs once: a later start takes nothing over again, so a
// definition edited after the upgrade gives the workspace nothing.
func TestTheImportRunsAtTheFirstStartOnly(t *testing.T) {
	h := newHost(t)
	h.provisioned("alpha")
	if err := h.started(sampleAgent).close(); err != nil {
		t.Fatal(err)
	}
	h.declare("alpha", "container-later", "later")
	h.record("alpha", `{"names":["container-recorded-later"]}`)
	if err := os.MkdirAll(h.folder("gamma"), 0o755); err != nil {
		t.Fatal(err)
	}
	again := h.started(sampleAgent)
	if held := again.holds(t, "alpha"); !slices.Equal(held.Names, []agentstore.Name{bound("container-alpha", true)}) || len(held.Keys) != 1 {
		t.Fatalf("alpha holds %+v", held)
	}
	if exists, _ := again.decided.Exists(t.Context(), "gamma"); exists {
		t.Fatal("import 1 ran again")
	}
}

// A name that two workspaces would hold goes to the one whose declaration names
// it; when both do, to the one whose container holds it, else to the first in
// name order. The start log names both.
func TestANameBothDeclarationsNameGoesToOne(t *testing.T) {
	for name, tc := range map[string]struct {
		holder string
		won    string
		why    string
	}{
		"the container's":   {"beta", "beta", "its container holds the name"},
		"the first by name": {"", "alpha", "first in name order"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.provisioned("alpha", "beta")
			h.declare("alpha", "container-shared", "")
			h.declare("beta", "container-shared", "")
			if tc.holder != "" {
				h.holders["container-shared"] = h.folder(tc.holder)
			}
			d := h.started(sampleAgent)
			lost := map[string]string{"alpha": "beta", "beta": "alpha"}[tc.won]
			if held := d.holds(t, tc.won); held.Current() != "container-shared" {
				t.Fatalf("%s holds %+v", tc.won, held)
			}
			if held := d.holds(t, lost); !held.Empty() {
				t.Fatalf("%s holds %+v", lost, held)
			}
			h.logged("container name container-shared", "alpha and beta", "goes to "+tc.won, tc.why)
		})
	}
}

// Neither declaration names it: a retirement record against a name only a
// container holds, of a workspace whose definition cannot be read.
func TestANameNeitherDeclarationNamesGoesToOne(t *testing.T) {
	for name, tc := range map[string]struct {
		container bool
		won       string
		why       string
	}{
		"the container's":   {true, "beta", "its container holds the name"},
		"the first by name": {false, "alpha", "first in name order"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.provisioned("alpha", "beta")
			h.record("alpha", `{"names":["container-shared"]}`)
			h.unreadable[h.folder("beta")] = true
			if tc.container {
				h.containers[h.folder("beta")] = []string{"container-shared"}
				h.holders["container-shared"] = h.folder("beta")
			} else {
				h.record("beta", `{"names":["container-shared"]}`)
			}
			d := h.started(sampleAgent)
			held := d.holds(t, tc.won)
			if !slices.Contains(held.Names, bound("container-shared", false)) {
				t.Fatalf("%s holds %+v", tc.won, held)
			}
			h.logged("container name container-shared", "alpha and beta", "goes to "+tc.won, tc.why)
		})
	}
}

// A key goes to the workspace whose declaration names it, else to the first in
// name order, and the start log names both.
func TestAKeyTwoWorkspacesWouldHoldGoesToOne(t *testing.T) {
	h := newHost(t)
	h.provisioned("alpha", "beta", "gamma")
	h.record("alpha", `{"keys":[{"policy":"host-sample","name":"beta"}]}`)
	h.declare("gamma", "container-gamma", "shared")
	h.record("beta", `{"keys":[{"policy":"host-sample","name":"shared"}]}`)
	d := h.started(sampleAgent)
	if held := d.holds(t, "beta"); !slices.Contains(held.Keys, provisioning.Key{Policy: "host-sample", Name: "beta"}) || slices.Contains(held.Keys, provisioning.Key{Policy: "host-sample", Name: "shared"}) {
		t.Fatalf("beta holds %+v", held)
	}
	if held := d.holds(t, "gamma"); !slices.Equal(held.Keys, []provisioning.Key{{Policy: "host-sample", Name: "shared"}}) {
		t.Fatalf("gamma holds %+v", held)
	}
	h.logged("Xolotl key host-sample/beta", "alpha and beta", "goes to beta", "its declaration names it")
	h.logged("Xolotl key host-sample/shared", "beta and gamma", "goes to gamma")
}

func TestADeclaredNameAContainerOutsideHoldsIsNotTaken(t *testing.T) {
	h := newHost(t)
	h.provisioned("alpha")
	h.holders["container-alpha"] = "/elsewhere"
	d := h.started(sampleAgent)
	if held := d.holds(t, "alpha"); len(held.Names) != 0 || len(held.Keys) != 1 {
		t.Fatalf("alpha holds %+v", held)
	}
	h.logged("alpha declares container name container-alpha", "a container outside it holds")
}

// A container of another workspace that holds the declared name keeps it from
// the declaration, and the name goes to the container's workspace when it
// claims it otherwise, from its record.
func TestADeclaredNameAnotherWorkspacesContainerHoldsGoesToThatWorkspace(t *testing.T) {
	h := newHost(t)
	h.provisioned("alpha", "beta")
	h.declare("alpha", "container-beta", "")
	h.holders["container-beta"] = h.folder("beta")
	h.declare("beta", "container-new", "")
	h.record("beta", `{"names":["container-beta"]}`)
	h.record("alpha", `{"names":["container-alpha"]}`)
	d := h.started(sampleAgent)
	if held := d.holds(t, "beta"); !slices.Contains(held.Names, bound("container-beta", false)) {
		t.Fatalf("beta holds %+v", held)
	}
	// alpha keeps what its record names, and declares no current name it can hold.
	if held := d.holds(t, "alpha"); !slices.Equal(held.Names, []agentstore.Name{bound("container-alpha", false)}) {
		t.Fatalf("alpha holds %+v", held)
	}
}

// A block that is not valid still names what an earlier definition may have
// provisioned, and its name is current, so a delete removes them.
func TestABlockThatIsNotValidIsImported(t *testing.T) {
	h := newHost(t)
	h.provisioned("alpha")
	h.definitions[h.folder("alpha")] = devcontainer.Definition{
		Block:         json.RawMessage(`{"wyrwood":{"accessGroup":"wrong"},"xolotl":{"keyPolicy":"host-sample","keyName":"alpha"}}`),
		ContainerName: "container-alpha",
	}
	d := h.started(sampleAgent)
	if held := d.holds(t, "alpha"); !slices.Equal(held.Names, []agentstore.Name{bound("container-alpha", true)}) || len(held.Keys) != 1 {
		t.Fatalf("alpha holds %+v", held)
	}
}

// Without provisioning.wyrwood, the names are kept with no agent, and the
// first start that has the section records it.
func TestNamesImportedWithoutTheSectionWaitForItsAgent(t *testing.T) {
	h := newHost(t)
	h.provisioned("alpha", "beta")
	h.unreadable[h.folder("beta")] = true
	h.containers[h.folder("beta")] = []string{"container-beta"}
	d := h.started("")
	if held := d.holds(t, "alpha"); !slices.Equal(held.Names, []agentstore.Name{{Name: "container-alpha", Current: true}}) {
		t.Fatalf("alpha holds %+v", held)
	}
	// Without the section, the names of beta's containers are not imported.
	if held := d.holds(t, "beta"); !held.Empty() {
		t.Fatalf("beta holds %+v", held)
	}
	h.logged("have no Wyrwood agent")

	if err := d.close(); err != nil {
		t.Fatal(err)
	}
	d = h.started(sampleAgent)
	if held := d.holds(t, "alpha"); !slices.Equal(held.Names, []agentstore.Name{bound("container-alpha", true)}) {
		t.Fatalf("alpha holds %+v", held)
	}
	h.logged("recorded Wyrwood agent " + sampleAgent + " on 1 imported container names")
}

// What a record names for a workspace whose folder is gone is still the
// workspace's, so the list shows it and a delete removes it; the folder a
// delete began to remove carries over.
func TestARecordWithNoFolderAndARemovalCarryOver(t *testing.T) {
	h := newHost(t)
	h.provisioned("alpha")
	h.record("gone", `{"names":["container-gone"],"keys":[{"policy":"host-sample","name":"gone"}]}`)
	h.record("alpha", `{"removing":"1:2"}`)
	d := h.started(sampleAgent)
	if removing, err := d.held.Removing(t.Context(), "alpha"); err != nil || removing != "1:2" {
		t.Fatalf("removing %q %v", removing, err)
	}
	if held := d.holds(t, "gone"); !slices.Equal(held.Names, []agentstore.Name{bound("container-gone", false)}) || len(held.Keys) != 1 {
		t.Fatalf("gone holds %+v", held)
	}
	if host, err := d.decided.Host(t.Context(), "gone"); err != nil || host != "local" {
		t.Fatalf("gone is on %q, %v", host, err)
	}
}

// A record the import cannot read fails the start, and nothing is imported or
// removed, so the next start tries again.
func TestAnUnreadableRecordFailsTheImportWhole(t *testing.T) {
	h := newHost(t)
	h.provisioned("alpha")
	h.record("alpha", `{`)
	if _, err := h.start(sampleAgent); err == nil || !strings.Contains(err.Error(), "retirement record of alpha") {
		t.Fatalf("%v", err)
	}
	if left, _ := h.records.Workspaces(); !slices.Equal(left, []string{"alpha"}) {
		t.Fatalf("records left %v", left)
	}
	h.record("alpha", `{}`)
	d := h.started(sampleAgent)
	if held := d.holds(t, "alpha"); held.Current() != "container-alpha" {
		t.Fatalf("alpha holds %+v", held)
	}
}
