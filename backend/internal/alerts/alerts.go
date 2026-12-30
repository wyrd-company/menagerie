// ---
// relationships:
//   implements: menagerie
//   references: [configuration, job-without-timeout-blocks-workspace]
// ---

// Package alerts tells a webhook about failed and long-running jobs, and about workspaces that
// have moved to another host. Each
// alert is one JSON POST with one attempt and a time limit. Alerts wait in
// one queue and are posted one at a time, in the order they were sent, by
// a background sender, so an alert never delays or fails a job and a
// job's warning reaches the webhook before its failure. The webhook URL
// can carry a credential: it is never written to a log or an error.
package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// Timeout bounds each delivery, and how long Close waits.
const Timeout = 10 * time.Second

// QueueSize is how many alerts can wait for delivery. An alert sent while
// the queue is full is dropped, with a log line.
const QueueSize = 64

// Alert events.
const (
	EventJobFailed      = "job-failed"
	EventJobLongRunning = "job-long-running"
	// EventWorkspaceMoved says that another host has a workspace now.
	EventWorkspaceMoved = "workspace-moved"
)

// Payload is the JSON body of an alert.
type Payload struct {
	Event     string      `json:"event"`
	JobID     string      `json:"jobId"`
	Workspace string      `json:"workspace"`
	Host      string      `json:"host"`
	Operation string      `json:"operation"`
	Phase     string      `json:"phase"`
	State     jobs.State  `json:"state"`
	Error     *jobs.Error `json:"error"`
	Console   string      `json:"console"`
	// From and To are the hosts of a workspace-moved, and "" of every other event.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// Options configure a Webhook.
type Options struct {
	// URL is the http or https webhook URL.
	URL string
	// Origin is the browser origin of Menagerie, such as
	// https://menagerie.example.test, that console links start with.
	Origin string
	// Logf receives one line per failed delivery; nil logs through the
	// standard logger.
	Logf func(format string, args ...any)
	// Timeout replaces the delivery time limit in tests, and Transport the network.
	Timeout   time.Duration
	Transport http.RoundTripper
}

// Webhook delivers alerts. It satisfies controller.Alerts: its methods only
// queue the alert, so they never block.
type Webhook struct {
	url     string
	origin  string
	logf    func(string, ...any)
	timeout time.Duration
	client  *http.Client

	queue chan queued
	// stop ends the delivery in progress and drops the rest when Close
	// has waited its time limit.
	stop    context.Context
	cancel  context.CancelFunc
	drained chan struct{}

	mu     sync.Mutex
	closed bool
}

// queued is one alert waiting for delivery.
type queued struct {
	event string
	jobID string
	body  []byte
	// attempted records the attempt, until its context ends.
	attempted func(context.Context)
}

// ValidURL accepts an http or https URL with a host. Its error never
// contains the URL.
func ValidURL(webhook string) error {
	u, err := url.Parse(webhook)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be an http or https URL with a host")
	}
	return nil
}

// New returns a Webhook for opts. Its error never contains the URL.
func New(opts Options) (*Webhook, error) {
	if err := ValidURL(opts.URL); err != nil {
		return nil, fmt.Errorf("alert webhook %w", err)
	}
	w := &Webhook{url: opts.URL, origin: opts.Origin, logf: opts.Logf, timeout: opts.Timeout}
	if w.logf == nil {
		w.logf = log.Printf
	}
	if w.timeout <= 0 {
		w.timeout = Timeout
	}
	next := opts.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	// A redirect ends the delivery before net/http reads its Location, so
	// the alert and any credential in the URL go only where they were
	// configured to.
	w.client = &http.Client{
		Transport:     refuseRedirects{next: next},
		CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect },
	}
	w.queue = make(chan queued, QueueSize)
	w.stop, w.cancel = context.WithCancel(context.Background())
	w.drained = make(chan struct{})
	go w.run()
	return w, nil
}

// JobFailed sends a job-failed alert. attempted is called once its delivery was
// tried, whatever came of it, and never for an alert that is dropped before. It runs
// beside the deliveries, and its context ends when Close has waited its time.
func (w *Webhook) JobFailed(host string, s jobs.Snapshot, attempted func(context.Context)) {
	w.send(EventJobFailed, host, s, attempted)
}

// JobLongRunning sends a job-long-running alert, as JobFailed does.
func (w *Webhook) JobLongRunning(host string, s jobs.Snapshot, attempted func(context.Context)) {
	w.send(EventJobLongRunning, host, s, attempted)
}

// WorkspaceMoved sends a workspace-moved alert of a move, as JobFailed does. host is the one that
// has the workspace now.
func (w *Webhook) WorkspaceMoved(host string, s jobs.Snapshot, attempted func(context.Context)) {
	w.send(EventWorkspaceMoved, host, s, attempted)
}

// Close stops new alerts and waits, up to the delivery time limit, for the
// queued ones to be delivered and for each attempt to be recorded. Those still
// queued then are dropped.
func (w *Webhook) Close() {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.queue)
	}
	w.mu.Unlock()
	limit := time.NewTimer(w.timeout)
	defer limit.Stop()
	select {
	case <-w.drained:
	case <-limit.C:
		w.cancel()
		<-w.drained
	}
}

// run delivers the queued alerts one at a time, in order.
func (w *Webhook) run() {
	defer close(w.drained)
	defer w.cancel()
	var recording sync.WaitGroup
	defer recording.Wait()
	for a := range w.queue {
		err := errors.New("shutting down")
		if w.stop.Err() == nil {
			err = w.deliver(a.body)
			recording.Go(func() { a.attempted(w.stop) })
		}
		if err != nil {
			w.logf("menagerie: %s alert for job %s not delivered: %v", a.event, a.jobID, err)
		}
	}
}

func (w *Webhook) send(event, host string, s jobs.Snapshot, attempted func(context.Context)) {
	payload := Payload{
		Event:     event,
		JobID:     s.JobID,
		Workspace: s.Workspace,
		Host:      host,
		Operation: s.Operation,
		Phase:     s.Phase,
		State:     s.State,
		Error:     s.Error,
		Console:   ConsoleURL(w.origin, s),
	}
	if event == EventWorkspaceMoved && s.Move != nil {
		payload.From, payload.To = s.Move.From, s.Move.To
	}
	body, err := json.Marshal(payload)
	if err != nil {
		w.logf("menagerie: %s alert for job %s: %v", event, s.JobID, err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	select {
	case w.queue <- queued{event: event, jobID: s.JobID, body: body, attempted: attempted}:
	default:
		w.logf("menagerie: %s alert for job %s dropped: %d alerts already wait", event, s.JobID, QueueSize)
	}
}

// errRedirect ends a delivery that the webhook answered with a redirect.
var errRedirect = errors.New("redirect refused")

// refuseRedirects turns every 3xx answer into errRedirect, so the client
// never parses a Location header, whose text could hold the webhook URL.
type refuseRedirects struct{ next http.RoundTripper }

func (t refuseRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err == nil && resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		resp.Body.Close()
		return nil, errRedirect
	}
	return resp, err
}

// deliver posts body once. Its error is one of a fixed set of messages:
// net/http error text can carry the webhook URL, or a Location built from
// it, so it is never passed on.
func (w *Webhook) deliver(body []byte) error {
	ctx, cancel := context.WithTimeout(w.stop, w.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, bytes.NewReader(body))
	if err != nil {
		return errors.New("request error")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.client.Do(req)
	switch {
	case errors.Is(err, errRedirect):
		return errRedirect
	case err != nil && ctx.Err() != nil:
		return errors.New("timeout")
	case err != nil:
		return errors.New("transport error")
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// ConsoleURL is the browser address of the job's console: the screen that
// runs the job's operation, with the job selected.
func ConsoleURL(origin string, s jobs.Snapshot) string {
	job := "?job=" + url.QueryEscape(s.JobID)
	switch s.Operation {
	case "create":
		return origin + "/create" + job
	case "upgrade":
		return origin + "/workspaces/" + url.PathEscape(s.Workspace) + "/upgrade" + job
	case "change-answers":
		return origin + "/workspaces/" + url.PathEscape(s.Workspace) + "/answers" + job
	default:
		return origin + "/" + job
	}
}
