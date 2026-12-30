package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	git "github.com/go-git/go-git/v5"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/api"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

func TestTheOperationsOfTheWorkflows(t *testing.T) {
	var names []string
	for name := range New(Options{}).Operations() {
		names = append(names, name)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{agentprotocol.OperationApplyBranch, agentprotocol.OperationChangeAnswers, agentprotocol.OperationCreate, agentprotocol.OperationDelete, agentprotocol.OperationMoveBackup, agentprotocol.OperationRemoveCopy, agentprotocol.OperationStart, agentprotocol.OperationUpgrade}) {
		t.Fatalf("operations %v", names)
	}
}

func TestCreateInterviewsGeneratesBacksUpAndStarts(t *testing.T) {
	w := newWorld(t)
	var initialized []string
	generate := w.tmpl.generate
	w.tmpl.generate = func(s templates.Selector) (*templates.Applied, error) {
		// Generation sees the folder holding only an unborn repository.
		entries, _ := os.ReadDir(s.Target)
		for _, e := range entries {
			initialized = append(initialized, e.Name())
		}
		if repo, err := git.PlainOpen(s.Target); err != nil {
			t.Errorf("no repository before generation: %v", err)
		} else if _, err := repo.Head(); err == nil {
			t.Error("branch born before generation")
		}
		return generate(s)
	}
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	if _, err := os.Lstat(filepath.Join(w.root, "alpha")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the folder exists while the interview waits")
	}
	status, body := w.answer(t, job, sessionAsking)
	want := `{"session":` + sessionDone + `,"state":"completed","document":null,"warnings":[]}`
	if status != http.StatusOK || body != want {
		t.Fatalf("answer %d %s", status, body)
	}
	snap := waitEnded(t, job)
	if snap.State != jobs.Succeeded {
		t.Fatalf("%+v %+v\n%s", snap, snap.Error, logText(job))
	}
	if got := w.tmpl.seen(); !reflect.DeepEqual(got, []string{"start-interview", "answer-interview", "generate"}) {
		t.Fatalf("template calls %v", got)
	}
	if w.tmpl.session("answer-interview") != sessionAsking || w.tmpl.session("generate") != sessionDone {
		t.Fatalf("sessions %v", w.tmpl.sessions)
	}
	if !reflect.DeepEqual(initialized, []string{".git"}) {
		t.Fatalf("folder before generation %v", initialized)
	}
	interviews := events(job, EventInterview)
	if len(interviews) != 2 || interviews[0] != `{"session":`+sessionAsking+`,"state":"questions","document":`+batch+`,"warnings":[]}` || interviews[1] != want {
		t.Fatalf("interview events %q", interviews)
	}
	if r := result(job); !strings.HasPrefix(r, `{"state":"succeeded","error":null,"apply":{"outcome":"written",`) {
		t.Fatalf("result %s", r)
	}
	history := w.remoteHistory(t, "alpha")
	if len(history) != 1 || history[0].NumParents() != 0 {
		t.Fatalf("remote branch %v", history)
	}
	names := treeNames(t, history[0])
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{".toha.json", "hook-marker.txt", "local.txt", "result.txt"}) {
		t.Fatalf("backed-up tree %v", names)
	}
	if got := w.rt.seen(); !reflect.DeepEqual(got, []string{"up alpha"}) {
		t.Fatalf("runtime %v", got)
	}
	log := logText(job)
	for _, line := range []string{"create result.txt", "staged hook output: hook-marker.txt", "pushed branch alpha"} {
		if !strings.Contains(log, line) {
			t.Errorf("log lacks %q:\n%s", line, log)
		}
	}
}

func TestAFailedHookKeepsThePartialFolderWithManualRecovery(t *testing.T) {
	w := newWorld(t)
	w.tmpl.generate = func(s templates.Selector) (*templates.Applied, error) {
		writeFile(t, s.Target, "out.txt", "written before the hook\n")
		return nil, &templates.Error{Status: 422, Kind: "hook-failed", Message: "hook exited with status 3"}
	}
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	w.answer(t, job, sessionAsking)
	snap := waitEnded(t, job)
	if snap.State != jobs.Failed || snap.Error.Kind != KindGenerationFailed {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	msg := snap.Error.Message
	for _, part := range []string{"generation failed (hook-failed)", "holds the files written before the failure and no applied record", "recovery is manual: inspect the folder, then remove it before creating workspace alpha again"} {
		if !strings.Contains(msg, part) {
			t.Errorf("message lacks %q: %s", part, msg)
		}
	}
	if strings.Contains(strings.ToLower(msg), "retry") {
		t.Errorf("message claims a retry: %s", msg)
	}
	entries, _ := os.ReadDir(filepath.Join(w.root, "alpha"))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !reflect.DeepEqual(names, []string{".git", "out.txt"}) {
		t.Fatalf("folder %v", names)
	}
	if w.remoteHistory(t, "alpha") != nil || len(w.rt.seen()) != 0 {
		t.Fatal("a failed generation was backed up or started")
	}
	if status, body := w.do(t, http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"alpha","templateId":"sample"}`); status != 409 || !strings.Contains(body, KindWorkspaceExists) {
		t.Fatalf("create over the kept folder %d %s", status, body)
	}
	if _, ok := w.manager.Active("alpha"); ok {
		t.Fatal("the failed job kept the slot")
	}
}

func TestAGenerationThatWroteNothingFails(t *testing.T) {
	for _, outcome := range []templates.Outcome{templates.Planned, templates.NeedsTrust} {
		t.Run(string(outcome), func(t *testing.T) {
			w := newWorld(t)
			w.tmpl.generate = func(templates.Selector) (*templates.Applied, error) { return appliedReply(outcome, nil, nil), nil }
			job := w.startJob(t, "create", "alpha", "sample")
			waitWaiting(t, job, 0)
			w.answer(t, job, sessionAsking)
			snap := waitEnded(t, job)
			if snap.State != jobs.Failed || snap.Error.Kind != KindNotApplied || !strings.Contains(snap.Error.Message, "reported "+string(outcome)+" and wrote nothing") {
				t.Fatalf("%+v %+v", snap, snap.Error)
			}
			if !strings.Contains(result(job), `"apply":{"outcome":"`+string(outcome)+`"`) {
				t.Fatalf("result %s", result(job))
			}
			if w.remoteHistory(t, "alpha") != nil || len(w.rt.seen()) != 0 {
				t.Fatal("nothing written, yet backed up or started")
			}
		})
	}
}

func TestABackupFailureFailsTheCreateBeforeStarting(t *testing.T) {
	w := newWorld(t)
	w.backups.URL = filepath.Join(t.TempDir(), "absent.git")
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	w.answer(t, job, sessionAsking)
	snap := waitEnded(t, job)
	if snap.State != jobs.Failed || snap.Error.Kind != KindBackupFailed || !strings.Contains(snap.Error.Message, "its backup failed") || !strings.Contains(snap.Error.Message, "was not started") {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	if len(w.rt.seen()) != 0 {
		t.Fatal("started after a failed backup")
	}
	repo, _ := git.PlainOpen(filepath.Join(w.root, "alpha"))
	if head, err := repo.Head(); err != nil || head.Name() != "refs/heads/alpha" {
		t.Fatalf("local commit missing: %v %v", head, err)
	}
	if _, ok := w.manager.Active("alpha"); ok {
		t.Fatal("the failed job kept the slot")
	}
}

func TestAStartFailureKeepsItsKind(t *testing.T) {
	w := newWorld(t)
	w.rt.fail = &devcontainer.InitializeError{Err: errors.New("exit status 3")}
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	w.answer(t, job, sessionAsking)
	snap := waitEnded(t, job)
	if snap.State != jobs.Failed || snap.Error.Kind != "initialize-command-failed" || !strings.Contains(snap.Error.Message, "generated and backed up as") {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	if len(w.remoteHistory(t, "alpha")) != 1 {
		t.Fatal("not backed up before the start")
	}
}

func TestATemplateRefusalAtTheStartFailsTheJob(t *testing.T) {
	w := newWorld(t)
	w.tmpl.startInterview = func(templates.Selector) (*templates.Reply, error) {
		return nil, &templates.Error{Status: 422, Kind: "template-not-found", Message: "no such template"}
	}
	snap := waitEnded(t, w.startJob(t, "create", "alpha", "sample"))
	if snap.State != jobs.Failed || snap.Error.Kind != KindTemplateRefused || !strings.Contains(snap.Error.Message, "(template-not-found): no such template") {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	// A create that ended before it made the folder leaves no data, so the
	// name is free again.
	if exists, err := w.data.Exists(context.Background(), "alpha"); err != nil || exists {
		t.Fatalf("the data of a create that ended stays: %t %v", exists, err)
	}
	w.tmpl.startInterview = func(templates.Selector) (*templates.Reply, error) {
		return nil, &templates.UnavailableError{Err: errors.New("connection refused")}
	}
	snap = waitEnded(t, w.startJob(t, "create", "alpha", "sample"))
	if snap.State != jobs.Failed || snap.Error.Kind != KindTemplateUnavailable {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
}

func TestAFolderCreatedDuringTheInterviewIsNotTouched(t *testing.T) {
	w := newWorld(t)
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	writeFile(t, w.root, "alpha/mine.txt", "someone else's\n")
	w.answer(t, job, sessionAsking)
	snap := waitEnded(t, job)
	if snap.State != jobs.Failed || snap.Error.Kind != KindWorkspaceExists {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	entries, _ := os.ReadDir(filepath.Join(w.root, "alpha"))
	if len(entries) != 1 || entries[0].Name() != "mine.txt" {
		t.Fatalf("folder touched: %v", entries)
	}
	if got := w.tmpl.seen(); got[len(got)-1] == "generate" {
		t.Fatal("generated into a folder Menagerie did not create")
	}
}

// A create's workspace is in Menagerie's data from the job's start: while its
// interview waits, the list keeps it and a second create of the name is
// refused; once the job made the folder, the list shows it.
func TestACreateWhoseInterviewWaitsStaysInMenageriesData(t *testing.T) {
	w := newWorld(t)
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	for range 2 {
		status, body := w.do(t, http.MethodGet, "/api/workspaces", "")
		if status != http.StatusOK || strings.Contains(body, `"alpha"`) {
			t.Fatalf("list: %d %s", status, body)
		}
	}
	if exists, err := w.data.Exists(context.Background(), "alpha"); err != nil || !exists {
		t.Fatalf("the list removed a waiting create's data: %t %v", exists, err)
	}
	status, body := w.do(t, http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"alpha","templateId":"sample"}`)
	if status != http.StatusConflict || !strings.Contains(body, `"kind":"`+KindWorkspaceExists+`"`) || !strings.Contains(body, "Menagerie's data") {
		t.Fatalf("a second create: %d %s", status, body)
	}
	w.answer(t, job, sessionAsking)
	if snap := waitEnded(t, job); snap.State != jobs.Succeeded {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	status, body = w.do(t, http.MethodGet, "/api/workspaces", "")
	if status != http.StatusOK || !strings.Contains(body, `"needsChoice":[],"template":{"id":"sample","name":"Sample"},"backupRepository":{"id":"backups","name":"Backups","url":"`+w.remote+`"},"appliedVersion":"1.0.0","appliedCommit":"`+sampleTemplate.CurrentCommit+`","needsUpgrade":false,"name":"alpha","state":"running"`) {
		t.Fatalf("list: %d %s", status, body)
	}
}

// A workspace whose folder is gone and that still holds a name or a key is
// listed as no-folder: a create of its name is refused and a delete runs.
func TestAWorkspaceWithNoFolderIsRefusedACreateAndTakesADelete(t *testing.T) {
	w := newWorld(t)
	if err := w.own.HoldName(context.Background(), "gone", "container-gone", "sample-host", true); err != nil {
		t.Fatal(err)
	}
	w.look(t)
	status, body := w.do(t, http.MethodGet, "/api/workspaces", "")
	if status != http.StatusOK || !strings.Contains(body, `"needsChoice":[],"template":null,"backupRepository":null,"appliedVersion":null,"appliedCommit":null,"needsUpgrade":false,"name":"gone","state":"no-folder","containerId":null,"activeJob":null,"copies":[]}`) {
		t.Fatalf("list: %d %s", status, body)
	}
	status, body = w.do(t, http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"gone","templateId":"sample"}`)
	if status != http.StatusConflict || !strings.Contains(body, `"kind":"`+KindWorkspaceExists+`"`) {
		t.Fatalf("create: %d %s", status, body)
	}
	for _, op := range []string{"start", "upgrade"} {
		status, body = w.do(t, http.MethodPost, "/api/jobs", fmt.Sprintf(`{"operation":%q,"workspace":"gone"}`, op))
		if status != http.StatusNotFound {
			t.Fatalf("%s: %d %s", op, status, body)
		}
	}
	job := w.startJob(t, "delete", "gone", "")
	if snap := waitEnded(t, job); snap.State != jobs.Succeeded {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	// A workspace that holds nothing and has no folder is not there to delete.
	status, body = w.do(t, http.MethodPost, "/api/jobs", `{"operation":"delete","workspace":"absent"}`)
	if status != http.StatusNotFound || !strings.Contains(body, "workspace-not-found") {
		t.Fatalf("delete absent: %d %s", status, body)
	}
}

func TestCreateAndUpgradeRequestsAreCheckedBeforeAnyJob(t *testing.T) {
	w := newWorld(t)
	writeFile(t, w.root, "existing/file", "x")
	w.look(t)
	cases := []struct {
		body, kind string
		status     int
	}{
		{`{"operation":"create","workspace":"a..b","templateId":"sample"}`, "invalid-workspace-name", 400},
		{`{"operation":"create","workspace":".hidden","templateId":"sample"}`, "invalid-workspace-name", 400},
		{`{"operation":"create","workspace":"a/b","templateId":"sample"}`, "invalid-workspace-name", 400},
		{`{"operation":"create","workspace":"fresh"}`, "invalid-request", 400},
		{`{"operation":"create","workspace":"fresh","templateId":"other"}`, "unknown-template", 404},
		{`{"operation":"create","workspace":"existing","templateId":"sample"}`, KindWorkspaceExists, 409},
		{`{"operation":"upgrade","workspace":"absent"}`, "workspace-not-found", 404},
		{`{"operation":"upgrade","workspace":"existing","templateId":"sample"}`, "invalid-request", 400},
		{`{"operation":"upgrade","workspace":"existing"}`, api.KindTemplateNotRegistered, 409},
		{`{"operation":"upgrade","workspace":"x.lock"}`, "invalid-workspace-name", 400},
	}
	for _, tc := range cases {
		status, body := w.do(t, http.MethodPost, "/api/jobs", tc.body)
		if status != tc.status || !strings.Contains(body, `"kind":"`+tc.kind+`"`) {
			t.Errorf("%s: %d %s", tc.body, status, body)
		}
	}
	if len(w.manager.List()) != 0 || len(w.tmpl.seen()) != 0 {
		t.Fatal("a refused request started a job")
	}
}

// TestMissingHostPrerequisitesStopACreateBeforeItsCommit checks that the
// generated definition is what the check reads, and that a failed check
// leaves no commit, backup or start.
func TestMissingHostPrerequisitesStopACreateBeforeItsCommit(t *testing.T) {
	w := newWorld(t)
	missing := &devcontainer.HostPrerequisitesError{BindSources: []string{"/absent/one", "/absent/two"}, Networks: []string{"absent-net"}}
	w.rt.failOn = map[string]error{"host-prerequisites": missing}
	var generated bool
	var head error
	w.rt.onCheck = func(folder string) {
		_, err := os.Stat(filepath.Join(folder, ".toha.json"))
		generated = err == nil
		repo, err := git.PlainOpen(folder)
		if err != nil {
			t.Error(err)
			return
		}
		_, head = repo.Head()
	}
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	w.answer(t, job, sessionAsking)
	snap := waitEnded(t, job)
	if !generated {
		t.Error("the check ran before the definition was rendered")
	}
	if head == nil {
		t.Error("the check ran after the commit")
	}
	if snap.State != jobs.Failed || snap.Error.Kind != agent.KindHostPrerequisitesMissing {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	for _, want := range []string{"/absent/one, /absent/two", "absent-net", "nothing was committed or started", "start the workspace when this is fixed"} {
		if !strings.Contains(snap.Error.Message, want) {
			t.Errorf("message %q lacks %q", snap.Error.Message, want)
		}
	}
	if got := w.rt.seen(); len(got) != 0 {
		t.Errorf("runtime %v", got)
	}
	remote, err := git.PlainOpen(w.remote)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Reference("refs/heads/alpha", false); err == nil {
		t.Error("backed up after a failed check")
	}
	repo, err := git.PlainOpen(filepath.Join(w.root, "alpha"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Head(); err == nil {
		t.Error("committed after a failed check")
	}
}

// lookedFor has the host look for the folder of a workspace whose create waits, and returns the
// workspace's ID. That the folder is not there yet does not end the workspace.
func (w *world) lookedFor(t *testing.T, name string) (id string) {
	t.Helper()
	if err := w.data.Update(t.Context(), func(tx *store.Tx) (err error) { id, err = tx.WorkspaceID(name); return err }); err != nil {
		t.Fatal(err)
	}
	w.look(t)
	known, err := w.own.Known(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.own.Gone(t.Context(), name, agentstore.Folder{}, known.Identity); err != nil {
		t.Fatal(err)
	}
	if holding, err := w.own.Holding(t.Context(), name); err != nil || holding.Ended != "" || holding.Folder.There {
		t.Fatalf("the host holds %+v, %v", holding, err)
	}
	return id
}

// A create records the backup repository it names from its start; one
// that names none takes the only registered repository, and with two
// registered it must name one. An unregistered one is refused before any
// job.
func TestACreateRecordsItsBackupRepository(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	if got, ok, err := w.data.WorkspaceBackupRepository(ctx, "alpha"); err != nil || !ok || got.ID != "backups" {
		t.Fatalf("while the interview waits: %+v %v %v", got, ok, err)
	}
	if !strings.Contains(logText(job), "backing up to Backups (backups)") {
		t.Fatalf("log:\n%s", logText(job))
	}
	id := w.lookedFor(t, "alpha")
	w.answer(t, job, sessionAsking)
	if snap := waitEnded(t, job); snap.State != jobs.Succeeded {
		t.Fatalf("%+v\n%s", snap.Error, logText(job))
	}
	if holding, err := w.own.Holding(ctx, "alpha"); err != nil || holding.Folder.ID != id || holding.Ended != "" {
		t.Errorf("the host holds %+v, %v", holding, err)
	}

	other, err := w.data.RegisterBackupRepository(ctx, store.BackupRepository{Name: "Other", URL: filepath.Join(t.TempDir(), "other.git")})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		body   string
		status int
		kind   string
	}{
		{`{"operation":"create","workspace":"beta","templateId":"sample"}`, http.StatusBadRequest, "invalid-request"},
		{`{"operation":"create","workspace":"beta","templateId":"sample","backupRepositoryId":"absent"}`, http.StatusNotFound, api.KindUnknownBackupRepository},
		{`{"operation":"start","workspace":"alpha","backupRepositoryId":"backups"}`, http.StatusBadRequest, "invalid-request"},
	} {
		status, body := w.do(t, http.MethodPost, "/api/jobs", c.body)
		if status != c.status || !strings.Contains(body, `"kind":"`+c.kind+`"`) {
			t.Errorf("%s: %d %s", c.body, status, body)
		}
	}
	status, body := w.do(t, http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"beta","templateId":"sample","backupRepositoryId":"`+other.ID+`"}`)
	if status != http.StatusAccepted {
		t.Fatalf("%d %s", status, body)
	}
	var snap jobs.Snapshot
	_ = json.Unmarshal([]byte(body), &snap)
	started, _ := w.hosts.Get(snap.JobID)
	waitWaiting(t, started, 0)
	if got, _, _ := w.data.WorkspaceBackupRepository(ctx, "beta"); got.ID != other.ID {
		t.Fatalf("%+v", got)
	}
}

// TestACreateCancelledAsItMakesItsFolderKeepsItsData ends every job's context
// right before the folder is made. The workspace has a folder from then on, so it
// keeps its template and its backup repository.
func TestACreateCancelledAsItMakesItsFolderKeepsItsData(t *testing.T) {
	w := newWorld(t)
	answer := w.tmpl.answerInterview
	w.tmpl.answerInterview = func(s templates.Selector, session, submission json.RawMessage) (*templates.Reply, error) {
		w.cancel()
		return answer(s, session, submission)
	}
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	w.lookedFor(t, "alpha")
	_, _ = w.answer(t, job, sessionAsking)
	if snap := waitEnded(t, job); snap.State != jobs.Failed {
		t.Fatalf("%+v", snap)
	}
	if _, err := os.Lstat(filepath.Join(w.root, "alpha")); err != nil {
		t.Fatalf("the create made no folder, so it shows nothing: %v", err)
	}
	if repository, ok, err := w.data.WorkspaceBackupRepository(t.Context(), "alpha"); err != nil || !ok || repository.ID != "backups" {
		t.Errorf("the workspace backs up to %+v, %v", repository, err)
	}
	if id, err := w.data.WorkspaceTemplate(t.Context(), "alpha"); err != nil || id != "sample" {
		t.Errorf("the workspace's template is %q, %v", id, err)
	}
}

// That a folder cannot be looked for does not say that it is there.
func TestACreateWhoseFolderCannotBeLookedForDoesNotSayThatItExists(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root looks everywhere")
	}
	w := newWorld(t)
	create := w.flows.Operations()[agentprotocol.OperationCreate]
	command := agentprotocol.StartJob{Operation: agentprotocol.OperationCreate, Parameters: agentprotocol.CreateParameters{},
		Assignment: agentprotocol.Assignment{Workspace: "alpha", Template: &agentprotocol.Template{ID: "sample"}}}
	if _, err := create(t.Context(), command); err != nil {
		t.Fatalf("a create of a name that is free: %v", err)
	}
	if err := os.Chmod(w.root, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(w.root, 0o755) })
	var refused *agentprotocol.Error
	if _, err := create(t.Context(), command); !errors.Is(err, os.ErrPermission) || errors.As(err, &refused) {
		t.Errorf("the create is refused with %v", err)
	}
}
