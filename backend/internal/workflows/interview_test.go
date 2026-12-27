package workflows

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
)

func TestARejectedOrRefusedAnswerKeepsTheJobWaiting(t *testing.T) {
	w := newWorld(t)
	answers := 0
	w.tmpl.answerInterview = func(_ templates.Selector, session, _ json.RawMessage) (*templates.Reply, error) {
		answers++
		switch answers {
		case 1:
			return reply(templates.Questions, sessionAsking, `{"status":"questions","errors":{"label":"required"}}`), nil
		case 2:
			return nil, &templates.Error{Status: 409, Kind: "session-mismatch", Message: "the session was not started for this target"}
		case 3:
			return nil, &templates.UnavailableError{Err: errors.New("connection refused")}
		}
		return reply(templates.Completed, sessionDone, "null"), nil
	}
	job := w.startJob(t, "create", "alpha", "sample")
	last := waitWaiting(t, job, 0)
	if status, body := w.answer(t, job, sessionAsking); status != 200 || !strings.Contains(body, `"errors":{"label":"required"}`) {
		t.Fatalf("rejected %d %s", status, body)
	}
	last = waitWaiting(t, job, last.ID)
	status, body := w.answer(t, job, `{"tampered":true}`)
	if status != 409 || !strings.Contains(body, `"kind":"session-mismatch"`) {
		t.Fatalf("refused %d %s", status, body)
	}
	last = waitWaiting(t, job, last.ID)
	if status, body := w.answer(t, job, sessionAsking); status != 503 || !strings.Contains(body, `"kind":"template-service-unavailable"`) {
		t.Fatalf("unavailable %d %s", status, body)
	}
	waitWaiting(t, job, last.ID)
	if job.Snapshot().State != jobs.WaitingForAnswers {
		t.Fatalf("%+v", job.Snapshot())
	}
	if status, _ := w.answer(t, job, sessionAsking); status != 200 {
		t.Fatalf("final answer %d", status)
	}
	if snap := waitEnded(t, job); snap.State != jobs.Succeeded {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	if got := len(events(job, EventInterview)); got != 3 {
		t.Fatalf("%d interview events", got)
	}
}

func TestOnlyOneAnswerAtATimeAndTheSlotIsHeldThroughout(t *testing.T) {
	w := newWorld(t)
	entered, hold := make(chan struct{}), make(chan struct{})
	w.tmpl.answerInterview = func(templates.Selector, json.RawMessage, json.RawMessage) (*templates.Reply, error) {
		entered <- struct{}{}
		<-hold
		return reply(templates.Completed, sessionDone, "null"), nil
	}
	job := w.startJob(t, "create", "alpha", "sample")
	waiting := waitWaiting(t, job, 0)

	// The waiting job holds the workspace's slot, and its data refuses a second
	// create of the name before any job.
	if active, ok := w.manager.Active("alpha"); !ok || active.ID() != job.ID() {
		t.Fatalf("the slot is not held by %s", job.ID())
	}
	if status, body := w.do(t, http.MethodPost, "/api/jobs", `{"operation":"create","workspace":"alpha","templateId":"sample"}`); status != 409 || !strings.Contains(body, `"kind":"workspace-exists"`) {
		t.Fatalf("second create %d %s", status, body)
	}
	other := w.startJob(t, "create", "beta", "sample")
	waitWaiting(t, other, 0)

	first := make(chan string, 1)
	go func() {
		status, body := w.answer(t, job, sessionAsking)
		first <- http.StatusText(status) + " " + body
	}()
	<-entered
	// The interview's phase begins again with the answer.
	waitEvent(t, job, func(e jobs.Event) bool { return e.ID > waiting.ID && e.Type == jobs.EventState })
	if job.Snapshot().State != jobs.Running {
		t.Fatalf("state while answering %+v", job.Snapshot())
	}
	if status, body := w.answer(t, job, sessionAsking); status != 409 || !strings.Contains(body, `"kind":"job-not-waiting"`) {
		t.Fatalf("concurrent answer %d %s", status, body)
	}
	if status, body := w.do(t, http.MethodPost, "/api/jobs/"+job.ID()+"/cancel", ""); status != 409 || !strings.Contains(body, "job-not-waiting") {
		t.Errorf("cancel during answer %d %s", status, body)
	}
	if active, ok := w.manager.Active("alpha"); !ok || active.ID() != job.ID() {
		close(hold)
		t.Fatalf("the slot is not held during an answer")
	}
	close(hold)
	if got := <-first; !strings.HasPrefix(got, "OK ") {
		t.Fatalf("held answer %s", got)
	}
	if snap := waitEnded(t, job); snap.State != jobs.Succeeded {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	if status, body := w.answer(t, job, sessionAsking); status != 409 || !strings.Contains(body, "job-not-waiting") {
		t.Fatalf("answer after the end %d %s", status, body)
	}
	go func() { <-entered }()
	if status, _ := w.answer(t, other, sessionAsking); status != 200 {
		t.Fatalf("other workspace %d", status)
	}
	waitEnded(t, other)
}

func TestAnswersRouteChecksTheJobAndBody(t *testing.T) {
	w := newWorld(t)
	if status, body := w.do(t, http.MethodPost, "/api/jobs/absent/answers", `{"session":{},"submission":{}}`); status != 404 || !strings.Contains(body, "job-not-found") {
		t.Fatalf("unknown job %d %s", status, body)
	}
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	for _, body := range []string{
		``, `{}`, `{"session":{}}`, `{"session":null,"submission":{}}`, `{"session":{},"submission":[]}`,
		`{"session":{},"submission":{},"extra":1}`, `{"session":{},"submission":{}} {}`, `not json`,
		// Large bodies keep the same checks.
		`{"session":{"big":"` + strings.Repeat("x", 2<<20) + `"},"submission":{}} {}`,
		`{"session":{"big":"` + strings.Repeat("x", 2<<20) + `"},"submission":{},"extra":1}`,
		`{"session":{"big":"` + strings.Repeat("x", 2<<20) + `"}`,
	} {
		if status, got := w.do(t, http.MethodPost, "/api/jobs/"+job.ID()+"/answers", body); status != 400 || !strings.Contains(got, "invalid-request") {
			t.Errorf("body %.80q: %d %s", body, status, got)
		}
	}
	if job.Snapshot().State != jobs.WaitingForAnswers || len(w.tmpl.seen()) != 1 {
		t.Fatalf("a malformed answer reached the job: %+v %v", job.Snapshot(), w.tmpl.seen())
	}
}

func TestAFlowEndEndsTheJobWithoutWriting(t *testing.T) {
	w := newWorld(t)
	w.tmpl.answerInterview = func(templates.Selector, json.RawMessage, json.RawMessage) (*templates.Reply, error) {
		return reply(templates.Ended, sessionDone, `{"status":"stopped"}`), nil
	}
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	if status, body := w.answer(t, job, sessionAsking); status != 200 || !strings.Contains(body, `"state":"ended"`) {
		t.Fatalf("%d %s", status, body)
	}
	snap := waitEnded(t, job)
	if snap.State != jobs.Ended || snap.Error != nil || result(job) != `{"state":"ended","error":null}` {
		t.Fatalf("%+v %s", snap, result(job))
	}
	if _, err := os.Lstat(filepath.Join(w.root, "alpha")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an ended create wrote the folder")
	}
	w.tmpl.startInterview = func(templates.Selector) (*templates.Reply, error) {
		return reply(templates.Ended, sessionDone, `{"status":"aborted"}`), nil
	}
	again := w.startJob(t, "create", "alpha", "sample")
	if snap := waitEnded(t, again); snap.State != jobs.Ended {
		t.Fatalf("immediate end %+v", snap)
	}
}

func TestCancelWaitingCreateReleasesItsName(t *testing.T) {
	w := newWorld(t)
	w.tmpl.answerInterview = func(templates.Selector, json.RawMessage, json.RawMessage) (*templates.Reply, error) {
		return reply(templates.Questions, sessionAsking, `{"status":"questions"}`), nil
	}
	job := w.startJob(t, "create", "alpha", "sample")
	last := waitWaiting(t, job, 0)
	if status, body := w.answer(t, job, sessionAsking); status != 200 {
		t.Fatalf("first answer %d %s", status, body)
	}
	waitWaiting(t, job, last.ID)
	if status, body := w.do(t, http.MethodPost, "/api/jobs/"+job.ID()+"/cancel", ""); status != 204 || body != "" {
		t.Fatalf("cancel %d %s", status, body)
	}
	if snap := job.Snapshot(); snap.State != jobs.Ended || snap.Error != nil || result(job) != `{"state":"ended","error":null}` {
		t.Fatalf("cancelled job %+v, result %s", snap, result(job))
	}
	if _, err := os.Lstat(filepath.Join(w.root, "alpha")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat cancelled workspace: %v", err)
	}
	// A replacement create can start as soon as the cancel request returns.
	again := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, again, 0)
	if status, body := w.do(t, http.MethodPost, "/api/jobs/"+job.ID()+"/cancel", ""); status != 409 || !strings.Contains(body, "job-not-waiting") {
		t.Fatalf("cancel ended job %d %s", status, body)
	}
	if status, body := w.answer(t, job, sessionAsking); status != 409 || !strings.Contains(body, "job-not-waiting") {
		t.Fatalf("answer cancelled job %d %s", status, body)
	}
	if status, body := w.do(t, http.MethodPost, "/api/jobs/absent/cancel", ""); status != 404 || !strings.Contains(body, "job-not-found") {
		t.Fatalf("cancel unknown job %d %s", status, body)
	}
}

func TestAnAdmittedAnswerIsRefusedWhenTheInterviewCloses(t *testing.T) {
	w := New(Options{})
	iv := w.open("job")
	iv.mu.Lock()
	iv.waiting = true
	iv.mu.Unlock()
	refused := make(chan error, 1)
	go func() {
		_, err := w.Answer(t.Context(), "job", json.RawMessage(`{}`), json.RawMessage(`{}`))
		refused <- err
	}()
	// The answer is admitted once the mailbox holds its turn.
	for len(iv.turns) == 0 {
		select {
		case err := <-refused:
			t.Fatalf("answer returned before admission: %v", err)
		default:
		}
		runtime.Gosched()
	}
	w.close("job", iv)
	if err := <-refused; err != agent.ErrNotWaiting {
		t.Fatalf("admitted answer after close: %v", err)
	}
	if _, err := w.Answer(t.Context(), "job", json.RawMessage(`{}`), json.RawMessage(`{}`)); err != agent.ErrNotWaiting {
		t.Fatalf("answer after close: %v", err)
	}
}

// TestAnAnswerCarriesASessionOfAnySize sends a session and submission far
// above the bound of a job request: the template service receives both
// unchanged, and its reply of the same size comes back unchanged.
func TestAnAnswerCarriesASessionOfAnySize(t *testing.T) {
	w := newWorld(t)
	big := strings.Repeat("x", 3<<20)
	session := `{"big":"` + big + `","n":12345678901234567890,"exp":1e2}`
	reply := `{"session":{"grown":"` + big + big + `","n":1.50},"state":"completed","document":null,"warnings":[]}`
	var gotSession, gotSubmission string
	w.tmpl.answerInterview = func(_ templates.Selector, session, submission json.RawMessage) (*templates.Reply, error) {
		gotSession, gotSubmission = string(session), string(submission)
		return &templates.Reply{Raw: json.RawMessage(reply), Session: json.RawMessage(`{"grown":"` + big + big + `","n":1.50}`), State: templates.Completed, Document: json.RawMessage("null")}, nil
	}
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	submission := `{"template":"sample@1","answers":{"label":"` + big + `"}}`
	body := `{"session":` + session + `,"submission":` + submission + `}`
	if len(body) <= 6<<20 {
		t.Fatalf("body is only %d bytes", len(body))
	}
	status, got := w.do(t, http.MethodPost, "/api/jobs/"+job.ID()+"/answers", body)
	if status != http.StatusOK || got != reply {
		t.Fatalf("answer %d (%d bytes)", status, len(got))
	}
	if gotSession != session || gotSubmission != submission {
		t.Fatal("the session or submission changed on the way")
	}
	if snap := waitEnded(t, job); snap.State != jobs.Succeeded {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	if w.tmpl.session("generate") != `{"grown":"`+big+big+`","n":1.50}` {
		t.Fatal("generation did not receive the large completed session")
	}
}

// TestACreateGoesOnAcrossCuts cuts the connection while the interview waits, while
// the template service works on the answer and during the generation, and reads
// the events as a browser does, in one stream.
func TestACreateGoesOnAcrossCuts(t *testing.T) {
	w := newWorld(t)
	generating, generate := make(chan struct{}), w.tmpl.generate
	w.tmpl.generate = func(s templates.Selector) (*templates.Applied, error) {
		generating <- struct{}{}
		<-generating
		return generate(s)
	}
	answering, answer := make(chan struct{}), w.tmpl.answerInterview
	w.tmpl.answerInterview = func(s templates.Selector, session, submission json.RawMessage) (*templates.Reply, error) {
		answering <- struct{}{}
		<-answering
		return answer(s, session, submission)
	}
	job := w.startJob(t, "create", "alpha", "sample")
	stream := make(chan string, 1)
	go func() {
		_, body := w.do(t, http.MethodGet, "/api/jobs/"+job.ID()+"/events", "")
		stream <- body
	}()
	waitWaiting(t, job, 0)
	w.network.Cut()
	w.network.Reconnect(t, w.hosts)

	answered := make(chan string, 1)
	go func() {
		status, body := w.answer(t, job, sessionAsking)
		answered <- http.StatusText(status) + " " + body
	}()
	<-answering
	w.network.Cut()
	answering <- struct{}{}
	<-generating
	w.network.Reconnect(t, w.hosts)
	if got := <-answered; !strings.HasPrefix(got, "OK ") || !strings.Contains(got, `"state":"completed"`) {
		t.Errorf("answered %s", got)
	}
	w.network.Cut()
	generating <- struct{}{}
	w.manager.Wait()
	w.network.Reconnect(t, w.hosts)
	if snap := waitEnded(t, job); snap.State != jobs.Succeeded {
		t.Fatalf("%+v %+v", snap, snap.Error)
	}
	theirs, _ := w.manager.Get(job.ID())
	events, _, _ := theirs.EventsAfter(0)
	var want strings.Builder
	for _, e := range events {
		fmt.Fprintf(&want, "id: %d\nevent: %s\ndata: %s\n\n", e.ID, e.Type, e.Data)
	}
	if got := <-stream; got != want.String() {
		t.Errorf("the browser read\n%s\nof\n%s", got, want.String())
	}
	if len(w.manager.All()) != 1 || w.remoteHistory(t, "alpha") == nil {
		t.Errorf("%d jobs ran, and the workspace is backed up: %v", len(w.manager.All()), w.remoteHistory(t, "alpha") != nil)
	}
}

// TestAnInterviewStepNoMessageCanHoldFailsItsJob has the template service reply
// with more than a message to the controller holds, at the start and to an answer.
// The job fails, nothing of the reply is sent, and the session goes on.
func TestAnInterviewStepNoMessageCanHoldFailsItsJob(t *testing.T) {
	w := newWorld(t)
	const mark = "xxxxxxxxxxxxxxxx"
	large := func() (*templates.Reply, error) {
		return reply(templates.Questions, sessionAsking, `{"text":"`+strings.Repeat("x", agentprotocol.MaxValue)+`"}`), nil
	}
	start, answer := w.tmpl.startInterview, w.tmpl.answerInterview
	failed := func(job *controller.Job) {
		t.Helper()
		if snap := waitEnded(t, job); snap.State != jobs.Failed || !strings.Contains(snap.Error.Message, "64 MiB") {
			t.Errorf("%+v %+v", snap, snap.Error)
		}
		if sent := w.network.Sent(agentprotocol.Agent, mark); len(sent) != 0 {
			t.Errorf("%d lines of the reply were sent", len(sent))
		}
	}
	w.tmpl.startInterview = func(templates.Selector) (*templates.Reply, error) { return large() }
	failed(w.startJob(t, "create", "alpha", "sample"))

	w.tmpl.startInterview = start
	w.tmpl.answerInterview = func(templates.Selector, json.RawMessage, json.RawMessage) (*templates.Reply, error) { return large() }
	job := w.startJob(t, "create", "alpha", "sample")
	waitWaiting(t, job, 0)
	if status, body := w.answer(t, job, sessionAsking); status != http.StatusInternalServerError || !strings.Contains(body, "64 MiB") {
		t.Errorf("answered %d %.200s", status, body)
	}
	failed(job)

	w.tmpl.answerInterview = answer
	w.createWorkspace(t, "alpha")
	if hellos := w.network.Sent(agentprotocol.Agent, `"type":"hello"`); len(hellos) != 1 {
		t.Errorf("the agent connected %d times", len(hellos))
	}
}
