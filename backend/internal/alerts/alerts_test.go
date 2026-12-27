package alerts

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// secret marks the credential part of every webhook URL in these tests.
const secret = "tok-0123456789"

type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logLines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func failedSnapshot() jobs.Snapshot {
	return jobs.Snapshot{
		JobID: "j1", Workspace: "alpha", Operation: "rebuild", Phase: "build", State: jobs.Failed,
		Error: &jobs.Error{Kind: jobs.KindTimedOut, Message: "the build phase passed its 45m limit"},
	}
}

// telling is the delivery of an alert that is due and tells of its attempt.
func telling(attempted func(context.Context)) Delivery {
	return Delivery{Due: func(context.Context) (bool, error) { return true, nil }, Attempted: attempted}
}

var untold = telling(func(context.Context) {})

func newWebhook(t *testing.T, target string, logs *logLines, timeout time.Duration) *Webhook {
	t.Helper()
	w, err := New(Options{URL: target, Origin: "https://menagerie.example.test", Logf: logs.logf, Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestJobFailedPostsThePayload(t *testing.T) {
	got := make(chan *http.Request, 1)
	bodies := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- r
		bodies <- body
	}))
	defer srv.Close()
	logs := &logLines{}
	w := newWebhook(t, srv.URL+"/hook/"+secret, logs, 0)
	w.JobFailed(failedSnapshot(), untold)
	w.Close()
	r := <-got
	if r.Method != http.MethodPost || r.URL.Path != "/hook/"+secret || r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%s %s %s", r.Method, r.URL, r.Header.Get("Content-Type"))
	}
	want := `{"event":"job-failed","jobId":"j1","workspace":"alpha","operation":"rebuild","phase":"build","state":"failed",` +
		`"error":{"kind":"timed-out","message":"the build phase passed its 45m limit"},"console":"https://menagerie.example.test/?job=j1"}`
	if body := string(<-bodies); body != want {
		t.Fatalf("body %s\nwant %s", body, want)
	}
	if lines := logs.all(); len(lines) != 0 {
		t.Fatalf("log %q", lines)
	}
}

func TestJobLongRunningCarriesANullError(t *testing.T) {
	bodies := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- body
	}))
	defer srv.Close()
	w := newWebhook(t, srv.URL, &logLines{}, 0)
	w.JobLongRunning(jobs.Snapshot{JobID: "j2", Workspace: "beta", Operation: "create", Phase: "generate", State: jobs.Running}, untold)
	w.Close()
	var p Payload
	if err := json.Unmarshal(<-bodies, &p); err != nil {
		t.Fatal(err)
	}
	if p.Event != EventJobLongRunning || p.Error != nil || p.State != jobs.Running || p.Console != "https://menagerie.example.test/create?job=j2" {
		t.Fatalf("%+v", p)
	}
}

// TestDeliveryFailuresAreLoggedWithoutTheURL covers every way a delivery
// fails: an error answer, a redirect (never followed), a redirect whose
// malformed Location carries the URL, an unreachable host and a webhook
// slower than the time limit.
func TestDeliveryFailuresAreLoggedWithoutTheURL(t *testing.T) {
	followed := make(chan struct{}, 1)
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed <- struct{}{} }))
	defer elsewhere.Close()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/error"):
			w.WriteHeader(http.StatusInternalServerError)
		case strings.HasPrefix(r.URL.Path, "/redirect"):
			http.Redirect(w, r, elsewhere.URL+"/"+secret, http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/malformed"):
			w.Header().Set("Location", "http://"+r.Host+r.URL.Path+"/%zz")
			w.WriteHeader(http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/slow"):
			<-release
		}
	}))
	defer srv.Close()
	defer close(release)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := "http://" + closed.Addr().String()
	closed.Close()

	cases := map[string]struct{ target, want string }{
		"error":       {srv.URL + "/error/" + secret + "?auth=" + secret, "not delivered: status 500"},
		"redirect":    {srv.URL + "/redirect/" + secret, "not delivered: redirect refused"},
		"malformed":   {srv.URL + "/malformed/" + secret, "not delivered: redirect refused"},
		"unreachable": {unreachable + "/" + secret + "?auth=" + secret, "not delivered: transport error"},
		"slow":        {srv.URL + "/slow/" + secret, "not delivered: timeout"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			logs := &logLines{}
			w := newWebhook(t, tc.target, logs, 200*time.Millisecond)
			w.JobFailed(failedSnapshot(), untold)
			closed := make(chan struct{})
			go func() { w.Close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("a delivery outlived its time limit")
			}
			lines := logs.all()
			if len(lines) != 1 || !strings.HasSuffix(lines[0], tc.want) || !strings.Contains(lines[0], "job-failed alert for job j1") {
				t.Fatalf("log %q", lines)
			}
			if strings.Contains(lines[0], secret) || strings.Contains(lines[0], srv.URL) {
				t.Fatalf("log names the webhook: %q", lines[0])
			}
		})
	}
	select {
	case <-followed:
		t.Fatal("redirect followed")
	default:
	}
}

// TestAlertsArriveInTheOrderSent sends a warning and a failure for each of
// many jobs and checks that the webhook receives every one in that order.
func TestAlertsArriveInTheOrderSent(t *testing.T) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var p Payload
		_ = json.NewDecoder(r.Body).Decode(&p)
		mu.Lock()
		got = append(got, p.Event+" "+p.JobID)
		mu.Unlock()
	}))
	defer srv.Close()
	logs := &logLines{}
	w := newWebhook(t, srv.URL, logs, 0)
	var want []string
	for i := range QueueSize / 2 {
		s := jobs.Snapshot{JobID: fmt.Sprintf("j%d", i), Workspace: "alpha", Operation: "start", State: jobs.Running}
		w.JobLongRunning(s, untold)
		s.State = jobs.Failed
		w.JobFailed(s, untold)
		want = append(want, EventJobLongRunning+" "+s.JobID, EventJobFailed+" "+s.JobID)
	}
	w.Close()
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("received\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if lines := logs.all(); len(lines) != 0 {
		t.Fatalf("log %q", lines)
	}
}

// TestAFullQueueDropsTheAlert holds the first delivery, fills the queue
// behind it and sends one more, which is dropped with a log line. Every
// wait has its own deadline, and teardown releases the held delivery
// before it closes the webhook and the server.
func TestAFullQueueDropsTheAlert(t *testing.T) {
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	var received int
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		mu.Lock()
		received++
		mu.Unlock()
		select {
		case arrived <- struct{}{}:
			<-release
		default:
		}
	}))
	t.Cleanup(srv.Close)
	logs := &logLines{}
	w := newWebhook(t, srv.URL+"/"+secret, logs, 0)
	t.Cleanup(w.Close)
	releaseHeld := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseHeld)
	w.JobFailed(failedSnapshot(), untold)
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the first alert did not arrive")
	}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for range QueueSize + 1 {
			w.JobFailed(failedSnapshot(), untold)
		}
	}()
	select {
	case <-sent:
	case <-time.After(2 * time.Second):
		t.Fatal("sending to a full queue blocked")
	}
	lines := logs.all()
	want := fmt.Sprintf("menagerie: job-failed alert for job j1 dropped: %d alerts already wait", QueueSize)
	if len(lines) != 1 || lines[0] != want {
		t.Fatalf("log %q", lines)
	}
	releaseHeld()
	w.Close()
	mu.Lock()
	defer mu.Unlock()
	if received != QueueSize+1 {
		t.Fatalf("received %d, want %d", received, QueueSize+1)
	}
}

// TestCloseWaitsOneTimeLimit queues alerts behind a webhook that never
// answers. Close returns after one delivery time limit, not one per alert,
// and logs every alert it did not deliver.
func TestCloseWaitsOneTimeLimit(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	logs := &logLines{}
	const limit = 500 * time.Millisecond
	w := newWebhook(t, srv.URL, logs, limit)
	for range 5 {
		w.JobFailed(failedSnapshot(), untold)
	}
	start := time.Now()
	w.Close()
	if took := time.Since(start); took > limit+time.Second {
		t.Fatalf("Close took %v", took)
	}
	if lines := logs.all(); len(lines) != 5 {
		t.Fatalf("log %q", lines)
	}
}

func TestCloseEndsDelivery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("alert sent after Close")
	}))
	defer srv.Close()
	w := newWebhook(t, srv.URL, &logLines{}, 0)
	w.Close()
	w.JobFailed(failedSnapshot(), untold)
	w.Close()
}

func TestNewRefusesAnInvalidURLWithoutEchoingIt(t *testing.T) {
	for _, target := range []string{"", "ftp://hooks.example.test/" + secret, "https:///" + secret, "http://hooks.example.test/%zz" + secret} {
		_, err := New(Options{URL: target})
		if err == nil {
			t.Fatalf("%q accepted", target)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error echoes the URL: %v", err)
		}
	}
}

func TestConsoleURL(t *testing.T) {
	origin := "https://menagerie.example.test"
	for op, want := range map[string]string{
		"start":        origin + "/?job=id%2B1",
		"stop":         origin + "/?job=id%2B1",
		"rebuild":      origin + "/?job=id%2B1",
		"apply-branch": origin + "/?job=id%2B1",
		"create":       origin + "/create?job=id%2B1",
		"upgrade":      origin + "/workspaces/a%20b/upgrade?job=id%2B1",
	} {
		if got := ConsoleURL(origin, jobs.Snapshot{JobID: "id+1", Workspace: "a b", Operation: op}); got != want {
			t.Errorf("%s: %s, want %s", op, got, want)
		}
	}
}

// TestAnAlertSaysOnceItsDeliveryWasTried has alerts delivered, refused by the
// webhook, dropped from a full queue, dropped by a shutdown and raised after it.
func TestAnAlertSaysOnceItsDeliveryWasTried(t *testing.T) {
	arrived, release := make(chan struct{}, 2*QueueSize), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusTeapot)
	}))
	defer srv.Close()
	var mu sync.Mutex
	tried := map[string]int{}
	raise := func(w *Webhook, name string) {
		w.JobFailed(failedSnapshot(), telling(func(context.Context) {
			mu.Lock()
			defer mu.Unlock()
			tried[name]++
		}))
	}
	w := newWebhook(t, srv.URL, &logLines{}, 100*time.Millisecond)
	raise(w, "interrupted")
	<-arrived
	for range QueueSize {
		raise(w, "queued")
	}
	raise(w, "dropped from the full queue")
	w.Close()
	raise(w, "raised after the end")
	mu.Lock()
	if tried["interrupted"] != 1 || tried["queued"] >= QueueSize || tried["dropped from the full queue"]+tried["raised after the end"] != 0 {
		t.Errorf("tried %v", tried)
	}
	mu.Unlock()
	close(release)
	refused := newWebhook(t, srv.URL, &logLines{}, 0)
	raise(refused, "refused")
	refused.Close()
	if tried["refused"] != 1 {
		t.Errorf("tried %v", tried)
	}
}

// TestCloseBoundsTheRecordOfAnAttempt has the record of an attempt take as long as it
// may while the service stops.
func TestCloseBoundsTheRecordOfAnAttempt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	const limit = 200 * time.Millisecond
	w := newWebhook(t, srv.URL, &logLines{}, limit)
	recording, ended := make(chan struct{}), make(chan struct{})
	w.JobFailed(failedSnapshot(), telling(func(ctx context.Context) {
		close(recording)
		<-ctx.Done()
		close(ended)
	}))
	<-recording
	began := time.Now()
	closed := make(chan struct{})
	go func() { w.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the service waits for the record without a limit")
	}
	if took := time.Since(began); took < limit {
		t.Errorf("the record got %s of %s", took, limit)
	}
	select {
	case <-ended:
	default:
		t.Error("the service does not wait for the record")
	}
}

// TestAnAlertThatIsNotDueIsNotSent has alerts that were sent before, and one of which
// that is not known until the service has waited its time to stop.
func TestAnAlertThatIsNotDueIsNotSent(t *testing.T) {
	var posted atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { posted.Add(1) }))
	defer srv.Close()
	var logs logLines
	const limit = 200 * time.Millisecond
	w := newWebhook(t, srv.URL, &logs, limit)
	told := func(context.Context) { t.Error("an attempt is told of that was not made") }
	w.JobFailed(failedSnapshot(), Delivery{Due: func(context.Context) (bool, error) { return false, nil }, Attempted: told})
	w.JobFailed(failedSnapshot(), Delivery{Due: func(ctx context.Context) (bool, error) { <-ctx.Done(); return false, ctx.Err() }, Attempted: told})
	w.JobFailed(failedSnapshot(), Delivery{Due: func(context.Context) (bool, error) { return true, nil }, Attempted: told})
	began := time.Now()
	w.Close()
	if took := time.Since(began); took < limit || took > 20*limit {
		t.Errorf("the service waited %s", took)
	}
	if posted.Load() != 0 {
		t.Errorf("%d alerts were sent", posted.Load())
	}
	want := "menagerie: job-failed alert for job j1 not delivered: shutting down"
	if lines := logs.all(); len(lines) != 2 || lines[0] != want || lines[1] != want {
		t.Errorf("logged %q", lines)
	}
}
