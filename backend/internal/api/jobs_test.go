package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// TestEveryOperationIsACommandWithItsAssignment asks for each operation the API
// has, and compares what the workspace's host is told.
func TestEveryOperationIsACommandWithItsAssignment(t *testing.T) {
	f := newFixture(t, nil)
	f.register(t)
	ctx := t.Context()
	if _, err := f.data.RegisterBackupRepository(ctx, store.BackupRepository{Name: "Other", URL: "git@git.example.test:other.git"}); err != nil {
		t.Fatal(err)
	}
	versions := []store.Version{{Version: "1.0.0", Tag: "1.0.0", Commit: strings.Repeat("a", 40)}, {Version: "1.1.0", Tag: "v1.1.0", Commit: strings.Repeat("b", 40)}}
	if err := errors.Join(
		f.data.Update(ctx, func(tx *store.Tx) error {
			return errors.Join(
				tx.ReadRecord("alpha", applied.Record{Source: "github.com/example-org/sample"}),
				tx.SetAppliedVersion("alpha", store.AppliedVersion{Version: "0.9.0", Commit: strings.Repeat("9", 40)}),
				tx.SetWorkspaceBackupRepository("alpha", "backups"))
		}),
		f.own.Update(ctx, func(tx *agentstore.Tx) error {
			// Its first look can be still to come, which would give it its row.
			return errors.Join(tx.Add(agentstore.Workspace{Name: "alpha"}), tx.SetNamed("alpha", agentstore.Named{Values: map[string]string{"team": "alpha"}, Key: "workspaces/alpha"}))
		}),
		second(f.data.SaveSelection(ctx, "alpha", []string{"ssh"}, 0, []string{"ssh"})),
		second(f.data.RecordCheck(ctx, "sample", 0, versions, time.Now())),
	); err != nil {
		t.Fatal(err)
	}
	f.look(t)
	commands := make(chan agentprotocol.StartJob, 1)
	for name := range operations {
		f.operations[name] = func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
			commands <- command
			return func(ctx context.Context, run *jobs.Run) error {
				if command.Operation == agentprotocol.OperationCreate {
					return run.Make(ctx, command.Assignment.WorkspaceID)
				}
				return nil
			}, nil
		}
	}
	const (
		template = `"template":{"id":"sample","source":"github.com/example-org/sample","address":"gh:example-org/sample","runnerImage":"runner:sample","credential":{"githubApp":"example-org"}}`
		backups  = `"backupRepository":{"id":"backups","name":"Backups","url":"https://github.com/example-org/backups.git","credential":{"sshKey":"ssh-ed25519 AAAA"}}`
		alpha    = `{"workspace":"alpha","workspaceId":"","role":"active",` + template + `,` + backups + `,"policies":["ssh"],"selectionImported":true,"selectionRevision":1,"values":{"team":"alpha"},"xolotlKey":"workspaces/alpha","applied":{"version":"0.9.0","commit":"9999999999999999999999999999999999999999"}}`
		created  = `{"workspace":"new","workspaceId":"","role":"creating",` + template + `,"backupRepository":{"id":"other","name":"Other","url":"git@git.example.test:other.git","credential":null},"policies":[],"selectionImported":true,"selectionRevision":1,"values":{},"xolotlKey":null,"applied":null}`
		bare     = `{"workspace":"beta","workspaceId":"","role":"active","template":null,"backupRepository":null,"policies":[],"selectionImported":true,"selectionRevision":0,"values":{},"xolotlKey":null,"applied":null}`
		// Whose the name is, and nothing else of that workspace.
		whose   = `{"workspace":"gamma","workspaceId":"","role":"old-copy","template":null,"backupRepository":null,"policies":[],"selectionImported":true,"selectionRevision":0,"values":{},"xolotlKey":null,"applied":null}`
		current = `{"version":"1.0.0","tag":"1.0.0","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
		found   = `[` + current + `,{"version":"1.1.0","tag":"v1.1.0","commit":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]`
	)
	// A change of answers names the version the workspace has, once the template has it.
	const older, newer = `"applied":{"version":"0.9.0",`, `"applied":{"version":"1.1.0",`
	changes := strings.Replace(alpha, older, newer, 1)
	asked := map[string]bool{}
	for _, c := range []struct{ request, assignment, parameters string }{
		{`{"operation":"start","workspace":"alpha"}`, alpha, `{}`},
		{`{"operation":"stop","workspace":"alpha"}`, alpha, `{}`},
		{`{"operation":"rebuild","workspace":"beta"}`, bare, `{}`},
		{`{"operation":"apply-policies","workspace":"alpha"}`, alpha, `{}`},
		{`{"operation":"delete","workspace":"alpha"}`, alpha, `{}`},
		{`{"operation":"commit","workspace":"alpha"}`, alpha, `{"message":"chore(menagerie): commit workspace changes"}`},
		{`{"operation":"apply-branch","workspace":"alpha","branch":"review/fix"}`, alpha, `{"branch":"review/fix","template":{"versions":` + found + `,"currentVersion":"1.0.0","currentMoved":false}}`},
		{`{"operation":"apply-branch","workspace":"beta","branch":"main"}`, bare, `{"branch":"main","template":null}`},
		{`{"operation":"upgrade","workspace":"alpha","reanswer":true}`, alpha, `{"template":` + current + `,"reanswer":true}`},
		{`{"operation":"move-backup","workspace":"alpha","backupRepositoryId":"other"}`, alpha, `{"destination":{"id":"other","name":"Other","url":"git@git.example.test:other.git","credential":null}}`},
		{`{"operation":"create","workspace":"new","templateId":"sample","backupRepositoryId":"other"}`, created, `{"template":` + current + `}`},
		{`{"operation":"remove-copy","workspace":"gamma","host":"local"}`, whose, `{"volumes":[]}`},
		{`{"operation":"change-answers","workspace":"alpha"}`, changes, `{"template":{"version":"1.1.0","tag":"v1.1.0","commit":"9999999999999999999999999999999999999999"}}`},
	} {
		if c.assignment == changes {
			if err := f.data.Update(ctx, func(tx *store.Tx) error {
				return tx.SetAppliedVersion("alpha", store.AppliedVersion{Version: "1.1.0", Commit: strings.Repeat("9", 40)})
			}); err != nil {
				t.Fatal(err)
			}
		}
		if c.assignment == whose {
			// A workspace of another host has the name of a folder of this one.
			f.moves(t, "gamma", "other-host")
		}
		resp, data := f.do(t, "POST", "/api/jobs", c.request)
		if resp.StatusCode != http.StatusAccepted {
			t.Errorf("%s: %d %s", c.request, resp.StatusCode, data)
			continue
		}
		command := <-commands
		asked[command.Operation] = true
		if snap := decode[jobs.Snapshot](t, data); command.JobID != snap.JobID || command.Operation != snap.Operation || command.MoveID != "" {
			t.Errorf("%s: the host is told %s of %s, and the browser %s of %s", c.request, command.Operation, command.JobID, snap.Operation, snap.JobID)
		}
		if err := f.data.Update(t.Context(), func(tx *store.Tx) error {
			id, err := tx.WorkspaceID(command.Assignment.Workspace)
			if id == "" || id != command.Assignment.WorkspaceID {
				t.Errorf("%s: the host is told of the workspace %q, not %q", c.request, command.Assignment.WorkspaceID, id)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		command.Assignment.WorkspaceID = ""
		assignment, _ := json.Marshal(command.Assignment)
		parameters, _ := json.Marshal(command.Parameters)
		if string(assignment) != c.assignment || string(parameters) != c.parameters {
			t.Errorf("%s:\n%s\n%s\nnot\n%s\n%s", c.request, assignment, parameters, c.assignment, c.parameters)
		}
		f.settle(t)
	}
	for name := range operations {
		if !asked[name] {
			t.Errorf("%s was not asked for", name)
		}
	}
}

// A change of answers is refused when the template does not have the version of the workspace.
func TestAChangeOfAnswersNeedsAKnownVersion(t *testing.T) {
	f := newFixture(t, nil)
	f.register(t)
	refused := func(status int, kind, request string) {
		t.Helper()
		if resp, data := f.do(t, "POST", "/api/jobs", request); resp.StatusCode != status || !strings.Contains(string(data), `"kind":"`+kind+`"`) {
			t.Errorf("%s: %d %s, not %s", request, resp.StatusCode, data, kind)
		}
	}
	const request = `{"operation":"change-answers","workspace":"alpha"}`
	refused(http.StatusBadRequest, KindInvalidRequest, `{"operation":"change-answers","workspace":"alpha","templateId":"sample"}`)
	refused(http.StatusConflict, KindTemplateNotRegistered, request)
	for _, version := range []string{"", "0.9.0"} {
		if err := f.data.Update(t.Context(), func(tx *store.Tx) error {
			return errors.Join(tx.ReadRecord("alpha", applied.Record{Source: "github.com/example-org/sample"}),
				tx.SetAppliedVersion("alpha", store.AppliedVersion{Version: version, Commit: strings.Repeat("9", 40)}))
		}); err != nil {
			t.Fatal(err)
		}
		refused(http.StatusConflict, KindAppliedVersionUnknown, request)
	}
}

func second[T any](_ T, err error) error { return err }

// TestACreateTakesItsNameBeforeItsHostIsAsked checks that a create's data stands
// when the agent gets the command, that a second create of the name is refused
// by the data alone, and that the agent's refusal gives the name back.
func TestACreateTakesItsNameBeforeItsHostIsAsked(t *testing.T) {
	f := newFixture(t, nil)
	f.register(t)
	const request = `{"operation":"create","workspace":"new","templateId":"sample"}`
	asked, second := 0, false
	f.operations["create"] = func(ctx context.Context, _ agentprotocol.StartJob) (jobs.Runner, error) {
		if second {
			t.Error("the agent is asked for the second create")
			return nil, errors.New("asked twice")
		}
		asked++
		if creates, err := f.data.Creates(ctx); err != nil || len(creates) != 1 || creates[0].Workspace != "new" {
			t.Errorf("the agent is asked before the name is taken: %v", err)
		}
		second = true
		if resp, data := f.do(t, "POST", "/api/jobs", request); resp.StatusCode != http.StatusConflict || !strings.Contains(string(data), `"workspace-exists"`) {
			t.Errorf("a second create: %d %s", resp.StatusCode, data)
		}
		second = false
		return nil, &agentprotocol.Error{Kind: "workspace-exists", Message: "workspace new already exists"}
	}
	for range 2 {
		if resp, data := f.do(t, "POST", "/api/jobs", request); resp.StatusCode != http.StatusConflict || !strings.Contains(string(data), "workspace new already exists\"") {
			t.Errorf("%d %s", resp.StatusCode, data)
		}
		if exists, err := f.data.Exists(t.Context(), "new"); err != nil || exists {
			t.Errorf("the name is still taken: %v", err)
		}
	}
	if asked != 2 {
		t.Errorf("the agent was asked %d times", asked)
	}
	// A folder that someone else made has the name too.
	if err := os.Mkdir(filepath.Join(f.root, "new"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.look(t)
	if resp, data := f.do(t, "POST", "/api/jobs", request); resp.StatusCode != http.StatusConflict || asked != 2 {
		t.Errorf("a name a folder has: %d %s", resp.StatusCode, data)
	}
	// So has one that is not discovered yet, because Docker Engine is away.
	f.rt.fails(errors.New("no daemon"))
	if err := os.Mkdir(filepath.Join(f.root, "later"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.look(t)
	if resp, data := f.do(t, "POST", "/api/jobs", strings.Replace(request, `"new"`, `"later"`, 1)); resp.StatusCode != http.StatusConflict || asked != 2 {
		t.Errorf("a name a folder has while Docker Engine is away: %d %s", resp.StatusCode, data)
	}
}

// TestAJobOnAWorkspaceThatIsBeingCreatedIsForItsHostToRefuse asks for a job while a create
// runs: before it has made the folder there is no such workspace, and from then on it is
// busy, also before the agent has reported the folder.
func TestAJobOnAWorkspaceThatIsBeingCreatedIsForItsHostToRefuse(t *testing.T) {
	f := newFixture(t, nil)
	f.register(t)
	makes, made, ends := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.operations["create"] = func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
		return func(ctx context.Context, run *jobs.Run) error {
			<-makes
			err := run.Make(ctx, command.Assignment.WorkspaceID)
			close(made)
			select {
			case <-ends:
			case <-ctx.Done():
			}
			return err
		}, nil
	}
	resp, data := f.do(t, "POST", "/api/jobs", `{"operation":"create","workspace":"new","templateId":"sample"}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create: %d %s", resp.StatusCode, data)
	}
	create := decode[jobs.Snapshot](t, data).JobID
	starts := func(status int, want string) {
		t.Helper()
		if resp, data := f.do(t, "POST", "/api/jobs", `{"operation":"start","workspace":"new"}`); resp.StatusCode != status || !strings.Contains(string(data), want) {
			t.Errorf("start: %d %s, not %d with %s", resp.StatusCode, data, status, want)
		}
	}
	starts(http.StatusNotFound, `"workspace-not-found"`)
	close(makes)
	<-made
	starts(http.StatusConflict, `"activeJobId":"`+create+`"`)
	close(ends)
	f.settle(t)
}

// TestAHostThatIsAwayRefuses cuts the connection: a job, an answer and a
// cancellation are refused, and the jobs so far are still shown.
func TestAHostThatIsAwayRefuses(t *testing.T) {
	f := newFixture(t, nil)
	job := f.waiting(t, "alpha")
	f.network.Cut()
	// Until the controller knows of the cut, a workspace that is not there is so.
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if resp, _ := f.do(t, "POST", "/api/jobs", `{"operation":"stop","workspace":"absent"}`); resp.StatusCode == http.StatusServiceUnavailable {
			break
		}
	}
	for path, body := range map[string]string{
		"/api/jobs":                     `{"operation":"start","workspace":"beta"}`,
		"/api/jobs/" + job + "/answers": `{"session":{},"submission":{}}`,
		"/api/jobs/" + job + "/cancel":  ``,
	} {
		resp, data := f.do(t, "POST", path, body)
		if refused := decode[errorBody](t, data); resp.StatusCode != http.StatusServiceUnavailable || refused.Error.Kind != "host-offline" {
			t.Errorf("%s: %d %s", path, resp.StatusCode, data)
		}
	}
	if resp, data := f.do(t, "GET", "/api/jobs/"+job, ""); resp.StatusCode != http.StatusOK || decode[jobs.Snapshot](t, data).State != jobs.WaitingForAnswers {
		t.Errorf("the job: %d %s", resp.StatusCode, data)
	}
	if resp, data := f.do(t, "GET", "/api/workspaces", ""); resp.StatusCode != http.StatusOK || !strings.Contains(string(data), job) {
		t.Errorf("the workspaces: %d %s", resp.StatusCode, data)
	}
}

// waiting starts a create on the host that waits for an answer until it is
// cancelled or the test ends, and returns its ID once the controller shows it so.
func (f *fixture) waiting(t *testing.T, workspace string) string {
	t.Helper()
	cancelled, over := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(over) })
	job, err := f.manager.Start(workspace, "create", func(_ context.Context, run *jobs.Run) error {
		if err := run.SetState(jobs.WaitingForAnswers); err != nil {
			return err
		}
		select {
		case <-cancelled:
		case <-over:
		}
		return jobs.ErrEnded
	})
	if err != nil {
		t.Fatal(err)
	}
	f.interviews.mu.Lock()
	f.interviews.waiting, f.interviews.cancelled = true, cancelled
	f.interviews.mu.Unlock()
	for {
		if shown, ok := f.server.opts.Hosts.Get(job.ID()); ok && shown.Snapshot().State == jobs.WaitingForAnswers {
			return job.ID()
		}
	}
}

// TestTheAnswersOfAnInterview checks what a browser gets for an answer the agent
// took or refused, and for one that no message to the host can hold.
func TestTheAnswersOfAnInterview(t *testing.T) {
	f := newFixture(t, nil)
	job := f.waiting(t, "alpha")
	const answer = `{"session":{"step":1},"submission":{"n":12345678901234567890}}`
	path := "/api/jobs/" + job + "/answers"
	answers := func(status int, kind string) {
		t.Helper()
		resp, data := f.do(t, "POST", path, answer)
		if refused := decode[errorBody](t, data); resp.StatusCode != status || refused.Error.Kind != kind {
			t.Errorf("%d %s, not %d %s", resp.StatusCode, data, status, kind)
		}
	}
	f.interviews.reply = json.RawMessage(`{"session":{"step":2},"n":1.50}`)
	if resp, data := f.do(t, "POST", path, answer); resp.StatusCode != http.StatusOK || string(data) != `{"session":{"step":2},"n":1.50}` {
		t.Errorf("%d %s", resp.StatusCode, data)
	}
	f.interviews.reply, f.interviews.refusal = nil, &agentprotocol.Error{Kind: "session-mismatch", Message: "the session is of another template"}
	answers(http.StatusConflict, "session-mismatch")
	f.interviews.refusal = &agentprotocol.Error{Kind: "template-service-unavailable", Message: "no reply"}
	answers(http.StatusServiceUnavailable, "template-service-unavailable")
	f.interviews.refusal = errors.New("no space")
	answers(http.StatusInternalServerError, "internal-error")
	f.interviews.refusal = &agentprotocol.Error{Kind: "another-kind", Message: "of a newer host"}
	answers(http.StatusInternalServerError, "another-kind")

	repeated := `{"session":{"a":1,"a":2},"submission":{}}`
	if resp, data := f.do(t, "POST", path, repeated); resp.StatusCode != http.StatusBadRequest || decode[errorBody](t, data).Error.Kind != "invalid-request" {
		t.Errorf("a repeated member: %d %s", resp.StatusCode, data)
	}
	before := len(f.network.Sent(agentprotocol.Controller, `"method":"answer-job"`))
	large := `{"session":{"text":"` + strings.Repeat("x", agentprotocol.MaxLine) + `"},"submission":{}}`
	if resp, data := f.do(t, "POST", path, large); resp.StatusCode != http.StatusRequestEntityTooLarge || decode[errorBody](t, data).Error.Kind != "answer-too-large" {
		t.Errorf("a large answer: %d %.200s", resp.StatusCode, data)
	}
	if after := len(f.network.Sent(agentprotocol.Controller, `"method":"answer-job"`)); after != before {
		t.Error("the large answer was sent")
	}
	if shown, _ := f.server.opts.Hosts.Get(job); shown.Snapshot().State != jobs.WaitingForAnswers {
		t.Errorf("the job is %+v", shown.Snapshot())
	}
}

func TestACancelledCreateIsGoneWhenTheBrowserHearsIt(t *testing.T) {
	f := newFixture(t, nil)
	other := f.waiting(t, "beta")
	f.interviews.waiting = false
	if resp, data := f.do(t, "POST", "/api/jobs/"+other+"/cancel", ""); resp.StatusCode != http.StatusConflict || decode[errorBody](t, data).Error.Kind != "job-not-waiting" {
		t.Errorf("a job that does not wait: %d %s", resp.StatusCode, data)
	}
	job := f.waiting(t, "new")
	if err := f.data.Update(t.Context(), func(tx *store.Tx) error {
		return tx.BeginCreate(store.Create{Workspace: "new", Host: "local", Job: job, Process: "process"}, "", "")
	}); err != nil {
		t.Fatal(err)
	}
	if resp, data := f.do(t, "POST", "/api/jobs/"+job+"/cancel", ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	if shown, _ := f.server.opts.Hosts.Get(job); shown.Snapshot().State != jobs.Ended {
		t.Errorf("the job is %+v", shown.Snapshot())
	}
	if exists, err := f.data.Exists(t.Context(), "new"); err != nil || exists {
		t.Errorf("the name is taken: %v", err)
	}
	if resp, _ := f.do(t, "POST", "/api/jobs/"+job+"/cancel", ""); resp.StatusCode != http.StatusConflict {
		t.Errorf("cancelled again: %d", resp.StatusCode)
	}
	if resp, _ := f.do(t, "POST", "/api/jobs/absent/cancel", ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("an unknown job: %d", resp.StatusCode)
	}
}

// TestTheTemplateServicesRefusalsKeepTheirStatus compares the table with the
// template service's specification.
func TestTheTemplateServicesRefusalsKeepTheirStatus(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/specifications/template-service-api.yml")
	if err != nil {
		t.Fatal(err)
	}
	_, text, _ := strings.Cut(string(raw), "Request and session:")
	text, _, _ = strings.Cut(text, "Nesting.")
	kinds := regexp.MustCompile("`([a-z-]+)`\\s+\\((\\d{3})\\)").FindAllStringSubmatch(text, -1)
	if len(kinds) < 60 {
		t.Fatalf("the specification names %d kinds", len(kinds))
	}
	for _, k := range kinds {
		want, _ := strconv.Atoi(k[2])
		if statusOf[k[1]] != want {
			t.Errorf("%s has the status %d, not %d", k[1], statusOf[k[1]], want)
		}
	}
}
