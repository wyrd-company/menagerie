package firststart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

const sampleAgent = "sample-host"

// host is a host of an earlier release: a workspace root with real folders, the
// definitions and containers its runtime reads, its retirement records, its data folder and
// the start log.
type host struct {
	t           testing.TB
	root        *workspace.Root
	records     Records
	state       string
	definitions map[string]devcontainer.Definition
	unreadable  map[string]bool
	containers  map[string][]string
	holders     map[string]string
	// docker is what Docker Engine says that its host is called.
	docker struct {
		name string
		err  error
	}
	repository string

	mu  sync.Mutex
	log []string
	// asked is how often a start asked its host for something, and at is called at each.
	asked int
	at    func(i int)
}

func newHost(t testing.TB, workspaces ...string) *host {
	t.Helper()
	root, err := workspace.NewRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &host{t: t, root: root, records: Records{Folder: filepath.Join(t.TempDir(), "provisioning")}, state: filepath.Join(t.TempDir(), "state"),
		definitions: map[string]devcontainer.Definition{}, unreadable: map[string]bool{}, containers: map[string][]string{}, holders: map[string]string{}}
	h.folders(workspaces...)
	return h
}

func (h *host) folder(name string) string { return filepath.Join(h.root.Path(), name) }

func (h *host) folders(names ...string) {
	h.t.Helper()
	for _, name := range names {
		git := filepath.Join(h.folder(name), ".git")
		if err := errors.Join(os.MkdirAll(git, 0o755), os.WriteFile(filepath.Join(git, "HEAD"), nil, 0o644)); err != nil {
			h.t.Fatal(err)
		}
	}
}

// provisioned gives each workspace a folder with a declaration of the container name
// container-<name> and the key host-sample/<name>.
func (h *host) provisioned(names ...string) {
	h.t.Helper()
	h.folders(names...)
	for _, name := range names {
		h.declare(name, "container-"+name, name)
	}
}

func (h *host) declare(name, container, key string) {
	block := `{"wyrwood":{"accessGroup":1000,"policies":["workspace"]}}`
	if key != "" {
		block = fmt.Sprintf(`{"wyrwood":{"accessGroup":1000,"policies":["workspace"]},"xolotl":{"keyPolicy":"host-sample","keyName":%q}}`, key)
	}
	h.define(name, container, block)
}

func (h *host) define(name, container, block string) {
	h.definitions[h.folder(name)] = devcontainer.Definition{Block: json.RawMessage(block), ContainerName: container}
}

// record writes a retirement record as an earlier release did.
func (h *host) record(name, content string) {
	h.t.Helper()
	h.write(filepath.Join(h.records.Folder, name+".json"), content)
}

func (h *host) write(path, content string) {
	h.t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(content), 0o600)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) controller() string { return filepath.Join(h.state, "menagerie.db") }
func (h *host) agent() string      { return filepath.Join(h.state, "agent.db") }

func (h *host) options(agent string) Options {
	return Options{Controller: h.controller(), Agent: h.agent(), Runtime: h, Workspaces: h.root, Records: h.records, WyrwoodAgent: agent, WorkspaceRepository: h.repository,
		Logf: func(format string, args ...any) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.log = append(h.log, fmt.Sprintf(format, args...))
		}}
}

// data are the two databases of a started process.
type data struct {
	decided *store.Store
	held    *agentstore.Store
}

func (d data) close() error { return errors.Join(d.decided.Close(), d.held.Close()) }

// start starts Menagerie with this Wyrwood agent, and closes its data when the test ends.
func (h *host) start(agent string) (data, error) {
	decided, held, err := Run(context.Background(), h.options(agent))
	if err != nil {
		return data{}, err
	}
	d := data{decided, held}
	if t, ok := h.t.(*testing.T); ok {
		t.Cleanup(func() { _ = d.close() })
	}
	return d, nil
}

func (h *host) started(agent string) data {
	h.t.Helper()
	d, err := h.start(agent)
	if err != nil {
		h.t.Fatal(err)
	}
	return d
}

func (d data) holds(t *testing.T, name string) agentstore.Held {
	t.Helper()
	held, err := d.held.Held(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

func (h *host) logged(parts ...string) {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, line := range h.log {
		if all(line, parts) {
			return
		}
	}
	h.t.Errorf("no start log line has %q:\n%s", parts, strings.Join(h.log, "\n"))
}

func all(line string, parts []string) bool {
	for _, part := range parts {
		if !strings.Contains(line, part) {
			return false
		}
	}
	return true
}

// waits counts what a start asks of its host, and has at called with each.
func (h *host) waits() {
	h.asked++
	if h.at != nil {
		h.at(h.asked - 1)
	}
}

func (h *host) Definition(folder string) (devcontainer.Definition, error) {
	h.waits()
	if _, err := os.Stat(folder); err != nil {
		return devcontainer.Definition{}, err
	}
	if h.unreadable[folder] {
		return devcontainer.Definition{}, errors.New("devcontainer.json: invalid character")
	}
	return h.definitions[folder], nil
}

func (h *host) ContainerHolder(_ context.Context, name string) (string, bool, error) {
	h.waits()
	folder, found := h.holders[name]
	return folder, found, nil
}

func (h *host) HostName(context.Context) (string, error) { return h.docker.name, h.docker.err }

func (h *host) ContainerNames(_ context.Context, folder string) ([]string, error) {
	h.waits()
	return h.containers[folder], nil
}
