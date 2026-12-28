package firststart

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// The databases that Menagerie 0.6.2 wrote; testdata/README.md says how. One is of a
// running install whose process was killed, with its log. The other has each state that
// a workspace of that release can be stopped in.
var releases = []string{"0.6.2-running", "0.6.2-states"}

// released is a host with a copy of a database that 0.6.2 wrote.
func released(t testing.TB, name string) *host {
	t.Helper()
	h := newHost(t)
	files, err := filepath.Glob(filepath.Join("testdata", name, "menagerie.db*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no database of %s: %v", name, err)
	}
	for _, file := range files {
		h.copy(file, filepath.Join(h.state, filepath.Base(file)))
	}
	return h
}

func (h *host) copy(from, to string) {
	h.t.Helper()
	content, err := os.ReadFile(from)
	if err != nil {
		h.t.Fatal(err)
	}
	h.write(to, string(content))
}

func (h *host) removeAgent() {
	h.t.Helper()
	for _, of := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(h.agent() + of); err != nil && !errors.Is(err, os.ErrNotExist) {
			h.t.Fatal(err)
		}
	}
}

// facts are what a database says, each once and in words of no schema.
type facts map[string]string

// query adds a fact for each row: its first column names it, and the rest is what is so.
func (f facts) query(t testing.TB, db *sql.DB, of, query string) {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", of, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		values, into := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			t.Fatal(err)
		}
		key := fmt.Sprintf("%s %v", of, values[0])
		if _, twice := f[key]; twice {
			t.Fatalf("%s is there twice", key)
		}
		f[key] = fmt.Sprint(values[1:]...)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

const (
	registrations = `SELECT id, name, address, source, coalesce(runner_image, '-'), current_version, current_tag, coalesce(current_commit, '-'), coalesce(checked_at, '-'), coalesce(check_failure, '-'), coalesce(credential_app, '-'), coalesce(credential_key, '-'), credential_changes FROM templates`
	versions      = `SELECT template || ' ' || position, version, tag, commit_id FROM template_versions`
	repositories  = `SELECT id, name, url, coalesce(removed_at, '-'), coalesce(credential_app, '-'), coalesce(credential_key, '-') FROM backup_repositories`
	settings      = `SELECT id, document, next_group_id FROM policy_settings`
	imports       = `SELECT id, 'done' FROM imports`
	selected      = `SELECT workspace || ' ' || policy, 'selected' FROM workspace_policies`
	names         = `SELECT name, workspace, coalesce(agent, '-'), current, coalesce(binding_id, '-') FROM container_names`
	keys          = `SELECT policy || '/' || name, workspace FROM xolotl_keys`
)

func open(t testing.TB, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	return db
}

func version(t testing.TB, path string) (v int) {
	t.Helper()
	db := open(t, path)
	defer db.Close()
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// before reads the facts of a database of 0.6.2.
func before(t testing.TB, path string) facts {
	t.Helper()
	db, f := open(t, path), facts{}
	defer db.Close()
	for of, query := range map[string]string{"template": registrations, "version": versions, "repository": repositories, "settings": settings, "import": imports, "policy": selected, "container name": names, "key": keys,
		"workspace": `SELECT name, creating, coalesce(template, '-'), coalesce(backup_repository, '-'), coalesce(applied_version, '-'), coalesce(applied_commit, '-'), selection_revision, selection_imported FROM workspaces`,
		"held": `SELECT name, coalesce(removing, '-'), coalesce(applied_revision, '-'), coalesce(apply_failure, '-'), CASE WHEN apply_failure IS NULL THEN '-' ELSE selection_revision END,
			CASE WHEN selection_imported THEN '-' ELSE selection_import_fallback END FROM workspaces`,
		"named":       `SELECT name, policy_values, CASE WHEN xolotl_identity IS NULL THEN '-' ELSE json_extract(xolotl_identity, '$.Policy') || '/' || json_extract(xolotl_identity, '$.Name') END FROM workspaces`,
		"agent named": `SELECT name, policy_values, CASE WHEN xolotl_identity IS NULL THEN '-' ELSE json_extract(xolotl_identity, '$.Policy') || '/' || json_extract(xolotl_identity, '$.Name') END FROM workspaces`,
	} {
		f.query(t, db, of, query)
	}
	return f
}

// after reads the facts of the two databases that a division made. Each part is in the
// database that owns it.
func after(t testing.TB, h *host) facts {
	t.Helper()
	return afterOn(t, h, "local")
}

// afterOn is after for a host that the service has named.
func afterOn(t testing.TB, h *host, name string) facts {
	t.Helper()
	f := facts{}
	decided := open(t, h.controller())
	defer decided.Close()
	for of, query := range map[string]string{"template": registrations, "version": versions, "repository": repositories, "settings": settings, "import": imports, "policy": selected,
		"workspace": `SELECT name, creating, coalesce(template, '-'), coalesce(backup_repository, '-'), coalesce(applied_version, '-'), coalesce(applied_commit, '-'), selection_revision, selection_imported FROM workspaces WHERE host = '` + name + `'`,
		"named":     `SELECT name, policy_values, coalesce(xolotl_key, '-') FROM workspaces`,
	} {
		f.query(t, decided, of, query)
	}
	held := open(t, h.agent())
	defer held.Close()
	for of, query := range map[string]string{"container name": names, "key": keys,
		"held": `SELECT name, coalesce(removing, '-'), coalesce(applied_revision, '-'), coalesce(apply_failure, '-'), coalesce(failed_revision, '-'), coalesce(declared, '-') FROM workspaces`,
		// The agent has them too: the controller owns them.
		"agent named": `SELECT name, policy_values, coalesce(xolotl_key, '-') FROM workspaces`,
	} {
		f.query(t, held, of, query)
	}
	return f
}

func compare(t testing.TB, got, want facts) {
	t.Helper()
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if value, ok := got[key]; !ok {
			t.Errorf("%s is lost: %s", key, want[key])
		} else if value != want[key] {
			t.Errorf("%s is %s, not %s", key, value, want[key])
		}
	}
	for key, value := range got {
		if _, ok := want[key]; !ok {
			t.Errorf("%s is new: %s", key, value)
		}
	}
}

// divided checks what a start left of a database whose facts were want: both parts, the
// copy, the assignments the agent works from, and nothing else in the folder.
func (h *host) divided(want facts) {
	t := h.t
	t.Helper()
	compare(t, after(t, h), want)
	compare(t, before(t, h.controller()+".before-split"), want)
	if v := version(t, h.controller()+".before-split"); v != 8 {
		t.Errorf("the copy has schema version %d", v)
	}
	decided, err := store.Open(h.controller())
	if err != nil {
		t.Fatal(err)
	}
	defer decided.Close()
	held, err := OpenAgent(context.Background(), h.options(""), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	var assignments int
	for key := range want {
		name, ok := strings.CutPrefix(key, "workspace ")
		if !ok {
			continue
		}
		assignments++
		now, err := controller.Assignment(context.Background(), decided, name)
		if err != nil {
			t.Fatal(err)
		}
		has, err := held.Assignment(context.Background(), name)
		if now.Role == agentprotocol.RoleCreating {
			// Its create had made no folder, so none is it.
			if !errors.Is(err, agentstore.ErrNotAssigned) {
				t.Errorf("a folder is the workspace that was being created: %+v, %v", has, err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(has, now) {
			t.Errorf("the agent has the assignment %+v, %v, and the controller %+v", has, err, now)
		}
	}
	db := open(t, h.agent())
	defer db.Close()
	var stored int
	if err := db.QueryRow(`SELECT count(*) FROM assignments`).Scan(&stored); err != nil || stored != assignments {
		t.Errorf("the agent has %d assignments for %d workspaces, %v", stored, assignments, err)
	}
	entries, err := os.ReadDir(h.state)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		switch name := strings.TrimSuffix(strings.TrimSuffix(e.Name(), "-wal"), "-shm"); name {
		case "menagerie.db", "menagerie.db.before-split", "agent.db":
		default:
			t.Errorf("%s is left over", e.Name())
		}
	}
	for path := range map[string]bool{h.controller(): true, h.agent(): true, h.controller() + ".before-split": true} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// TestADatabaseOfTheLastReleaseIsDividedWithNothingLost reads every fact of a database that
// 0.6.2 wrote in what a start makes of it, and starts once more, which changes nothing.
func TestADatabaseOfTheLastReleaseIsDividedWithNothingLost(t *testing.T) {
	for _, name := range releases {
		t.Run(name, func(t *testing.T) {
			h := released(t, name)
			original := released(t, name)
			want := before(t, original.controller())
			if len(want) < 40 {
				t.Fatalf("the database says only %d things", len(want))
			}
			for range 2 {
				if err := h.started("").close(); err != nil {
					t.Fatal(err)
				}
				h.divided(want)
			}
			h.logged("kept as " + h.controller() + ".before-split")
		})
	}
}

// killAt has the test's process killed when a start comes to a step.
const killAt = "MENAGERIE_TEST_KILL_AT"

// TestMain runs a start in a process that is killed at a step, when it is asked to.
func TestMain(m *testing.M) {
	if raw := os.Getenv(joiningEnv); raw != "" {
		fmt.Fprintln(os.Stderr, "the agent was not killed:", joins(raw))
		os.Exit(3)
	}
	step := os.Getenv(killAt)
	if step == "" {
		os.Exit(m.Run())
	}
	var o Options
	if err := json.Unmarshal([]byte(os.Getenv("MENAGERIE_TEST_OPTIONS")), &o); err != nil {
		panic(err)
	}
	root, err := workspace.NewRoot(os.Getenv("MENAGERIE_TEST_ROOT"))
	if err != nil {
		panic(err)
	}
	o.Workspaces, o.Runtime = root, &host{root: root}
	o.Logf = func(string, ...any) {}
	full := func(at string) {
		if of, bytes, _ := strings.Cut(os.Getenv(fullAt), ":"); bytes != "" && of == at {
			fillsUp(bytes)
		}
	}
	full("")
	o.reached = func(at string) error {
		full(at)
		if at == step {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
		return nil
	}
	_, _, err = Run(context.Background(), o)
	fmt.Fprintln(os.Stderr, "the start was not killed:", err)
	if os.Getenv(fullAt) != "" && err == nil {
		os.Exit(0)
	}
	os.Exit(3)
}

// fullAt has the disk be full once a start comes to a step, "" for from the first on: no file
// grows beyond these bytes, as step:bytes.
const fullAt = "MENAGERIE_TEST_FULL_AT"

func fillsUp(bytes string) {
	limit, err := strconv.ParseUint(bytes, 10, 64)
	if err != nil {
		panic(err)
	}
	// Without the signal a write fails as on a full disk.
	signal.Ignore(syscall.SIGXFSZ)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: limit, Max: limit}); err != nil {
		panic(err)
	}
}

// killedAt starts Menagerie in a process of its own, which is killed at a step.
func (h *host) killedAt(step string) {
	h.t.Helper()
	output, err := h.apart(killAt + "=" + step)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		h.t.Fatalf("a start that is to be killed at %q: %v\n%s", step, err, output)
	}
}

// apart starts Menagerie in a process of its own, with this in its environment.
func (h *host) apart(env ...string) (output []byte, err error) {
	h.t.Helper()
	o := h.options("")
	o.Workspaces, o.Runtime, o.Logf = nil, nil, nil
	raw, err := json.Marshal(struct {
		Controller, Agent string
		Records           Records
	}{o.Controller, o.Agent, o.Records})
	if err != nil {
		h.t.Fatal(err)
	}
	command := exec.Command(os.Args[0])
	command.Env = slices.Concat(os.Environ(), env, []string{"MENAGERIE_TEST_OPTIONS=" + string(raw), "MENAGERIE_TEST_ROOT=" + h.root.Path()})
	return command.CombinedOutput()
}

// TestADiskThatIsFullLosesNothing has the disk be full from a step of the division on, for files of
// more than each size, so that a write to the copy, to the agent's part or its log, to the
// database and as each of them is closed fails. Once there is room again the next start completes.
func TestADiskThatIsFullLosesNothing(t *testing.T) {
	want := before(t, released(t, "0.6.2-states").controller())
	for _, step := range []string{"", stepCopied, stepImported, stepWritten} {
		var failed atomic.Int64
		t.Run("after "+step, func(t *testing.T) {
			for _, bytes := range []int{0, 1 << 12, 1 << 14, 1 << 15, 3 << 14, 1 << 16, 5 << 14, 3 << 15, 1 << 17, 3 << 16, 1 << 18} {
				t.Run(fmt.Sprint(bytes), func(t *testing.T) {
					t.Parallel()
					h := released(t, "0.6.2-states")
					output, err := h.apart(killAt+"=none", fmt.Sprintf("%s=%s:%d", fullAt, step, bytes))
					var exit *exec.ExitError
					if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 3) {
						t.Fatalf("the start ends with %v\n%s", err, output)
					}
					if err != nil {
						failed.Add(1)
						t.Logf("%s", output)
					}
					if err := h.started("").close(); err != nil {
						t.Fatal(err)
					}
					h.divided(want)
				})
			}
		})
		if n := failed.Load(); n < 3 {
			t.Errorf("only %d starts failed after %q", n, step)
		}
	}
}

// TestAStopAtAnyStepOfTheDivisionCompletesAtTheNextStart kills a start at each step of the
// package documentation, and once more at each later one before it lets a start through.
func TestAStopAtAnyStepOfTheDivisionCompletesAtTheNextStart(t *testing.T) {
	steps := []string{stepCopied, stepImported, stepWritten, stepDivided, stepInPlace}
	// What stands after a stop there: the version of the database, and the files.
	stands := map[string]struct {
		version int
		files   []string
	}{
		stepCopied:   {8, []string{"menagerie.db", "menagerie.db.before-split"}},
		stepImported: {9, []string{"menagerie.db", "menagerie.db.before-split"}},
		stepWritten:  {9, []string{"agent.db.new", "menagerie.db", "menagerie.db.before-split"}},
		stepDivided:  {10, []string{"agent.db.new", "menagerie.db", "menagerie.db.before-split"}},
		stepInPlace:  {10, []string{"agent.db", "menagerie.db", "menagerie.db.before-split"}},
	}
	for _, name := range releases {
		want := before(t, released(t, name).controller())
		for i, first := range steps {
			for _, second := range append([]string{""}, steps[i:]...) {
				if i := slices.Index(steps, second); i > 0 && first == stepDivided && second == stepDivided || first == stepInPlace && second != "" {
					// The next start does not come there again.
					continue
				}
				t.Run(name+"/"+first+"/"+second, func(t *testing.T) {
					t.Parallel()
					h := released(t, name)
					h.killedAt(first)
					if second != "" {
						h.killedAt(second)
					}
					last := first
					if second != "" {
						last = second
					}
					var files []string
					entries, err := os.ReadDir(h.state)
					if err != nil {
						t.Fatal(err)
					}
					for _, e := range entries {
						if !strings.HasSuffix(e.Name(), "-wal") && !strings.HasSuffix(e.Name(), "-shm") && !strings.HasSuffix(e.Name(), "-journal") {
							files = append(files, e.Name())
						}
					}
					if !slices.Equal(files, stands[last].files) {
						t.Errorf("a stop at %q leaves %v", last, files)
					}
					if err := h.started("").close(); err != nil {
						t.Fatal(err)
					}
					h.divided(want)
				})
			}
		}
	}
	for step, s := range stands {
		h := released(t, releases[0])
		h.killedAt(step)
		if v := version(t, h.controller()); v != s.version {
			t.Errorf("a stop at %q leaves schema version %d, not %d", step, v, s.version)
		}
	}
}

// TestAStopWithinAStepLeavesNothingHalf puts what a stop within a step can leave beside the
// database: a part of the copy, a part of the agent's database, and an agent's database
// of an earlier division whose log was renamed before it.
func TestAStopWithinAStepLeavesNothingHalf(t *testing.T) {
	want := before(t, released(t, releases[1]).controller())
	t.Run("the copy", func(t *testing.T) {
		h := released(t, releases[1])
		h.write(h.controller()+".before-split.new", "half a copy")
		h.started("")
		h.divided(want)
	})
	t.Run("the agent's part", func(t *testing.T) {
		h := released(t, releases[1])
		for _, of := range []string{"", "-wal", "-shm", "-journal"} {
			h.write(h.agent()+".new"+of, "half a database")
		}
		h.started("")
		h.divided(want)
	})
	t.Run("the earlier agent's names", func(t *testing.T) {
		h := released(t, releases[1])
		earlier := released(t, releases[0])
		if err := earlier.started("").close(); err != nil {
			t.Fatal(err)
		}
		h.killedAt(stepDivided)
		h.copy(earlier.agent(), h.agent())
		h.write(h.agent()+".replaced-wal", "")
		h.started("")
		compare(t, after(t, h), want)
		compare(t, agentsNames(t, h.agent()+".replaced"), agentsNames(t, earlier.agent()))
	})
}

func agentsNames(t testing.TB, path string) facts {
	t.Helper()
	db, f := open(t, path), facts{}
	defer db.Close()
	f.query(t, db, "container name", names)
	return f
}

// TestAReturnToTheEarlierReleaseAndBack goes back with the copy, has the earlier release
// change its database, and upgrades again: what that release wrote counts, the earlier
// agent's database is set aside, and a second copy is made beside the first.
func TestAReturnToTheEarlierReleaseAndBack(t *testing.T) {
	h := released(t, "0.6.2-states")
	original := before(t, released(t, "0.6.2-states").controller())
	if err := h.started("").close(); err != nil {
		t.Fatal(err)
	}
	h.returns()
	if v := version(t, h.controller()); v != 8 {
		t.Fatalf("the earlier release finds schema version %d", v)
	}
	compare(t, before(t, h.controller()), original)
	db := open(t, h.controller())
	for _, change := range []string{`INSERT INTO workspaces (name, backup_repository) VALUES ('later', 'backups')`,
		`INSERT INTO container_names (name, workspace, agent, current) VALUES ('later', 'later', 'host-a', 1)`, `DELETE FROM container_names WHERE name = 'retiring-old'`} {
		if _, err := db.Exec(change); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want := before(t, h.controller())
	if err := h.started("").close(); err != nil {
		t.Fatal(err)
	}
	compare(t, after(t, h), want)
	compare(t, before(t, h.controller()+".before-split"), original)
	compare(t, before(t, h.controller()+".before-split-2"), want)
	if _, ok := agentsNames(t, h.agent()+".replaced")["container name retiring-old"]; !ok {
		t.Error("the agent's database of the first upgrade is not kept")
	}
	h.logged("the agent's database of an earlier upgrade is kept as " + h.agent() + ".replaced")
}

// returns goes back to the earlier release, as the documentation says but with a copy of
// the copy.
func (h *host) returns() {
	h.t.Helper()
	for _, of := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(h.controller() + of); err != nil && !errors.Is(err, os.ErrNotExist) {
			h.t.Fatal(err)
		}
	}
	h.copy(h.controller()+".before-split", h.controller())
}

// TestAPartOfAnUnfinishedDivisionIsWrittenAnew stops a division once the agent's part is
// written, goes back to the earlier release, which then releases a name, and upgrades
// again: the part has what that release left, and no more.
func TestAPartOfAnUnfinishedDivisionIsWrittenAnew(t *testing.T) {
	h := released(t, "0.6.2-states")
	h.killedAt(stepWritten)
	h.returns()
	db := open(t, h.controller())
	if _, err := db.Exec(`DELETE FROM container_names WHERE name = 'retiring-old'`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want := before(t, h.controller())
	if err := h.started("").close(); err != nil {
		t.Fatal(err)
	}
	compare(t, after(t, h), want)
}

// TestACopyIsMadeOnce starts again and again, also after a stop: the copy is that of the
// release's own database and nothing replaces it.
func TestACopyIsMadeOnce(t *testing.T) {
	h := released(t, "0.6.2-running")
	h.killedAt(stepCopied)
	first := h.read(h.controller() + ".before-split")
	for range 2 {
		h.killedAt(stepImported)
	}
	if err := h.started("").close(); err != nil {
		t.Fatal(err)
	}
	h.started("")
	if h.read(h.controller()+".before-split") != first {
		t.Error("the copy was replaced")
	}
	if copies, _ := filepath.Glob(h.controller() + ".before-split*"); len(copies) != 1 {
		t.Errorf("the copies are %v", copies)
	}
}

func (h *host) read(path string) string {
	h.t.Helper()
	f, err := os.Open(path)
	if err != nil {
		h.t.Fatal(err)
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(raw)
}

// TestAStepThatFailsLeavesTheDatabaseUndivided fails each step's own error: nothing is lost
// and nothing half is taken.
func TestAStepThatFailsLeavesTheDatabaseUndivided(t *testing.T) {
	for _, step := range []string{stepCopied, stepImported, stepWritten} {
		h := released(t, "0.6.2-states")
		want := before(t, released(t, "0.6.2-states").controller())
		o, failed := h.options(""), errors.New("the disk is full")
		o.reached = func(at string) error {
			if at == step {
				return failed
			}
			return nil
		}
		if _, _, err := Run(t.Context(), o); !errors.Is(err, failed) {
			t.Fatalf("%s: %v", step, err)
		}
		if v := version(t, h.controller()); v > 9 {
			t.Errorf("%s: the database is divided", step)
		}
		if _, err := os.Stat(h.agent()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: there is an agent's database: %v", step, err)
		}
		h.started("")
		h.divided(want)
	}
}
