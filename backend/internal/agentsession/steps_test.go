package agentsession

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// These tests make their cases from the table in the package documentation:
// each end of a session, just before and during each step of each side, over
// both transports. The code tells them only when a step comes, so that the end
// can be brought there. Whether a case passes is judged by what a caller and the
// other side of the connection observe, and never by what the code decided.

const (
	otherHello   = `{"type":"hello","protocol":3}`
	brokenLine   = `{"type":"greeting"}`
	shuttingDown = `{"type":"goodbye","reason":"shutting-down"}`
	removed      = `{"type":"goodbye","reason":"host-removed"}`
	replaced     = `{"type":"goodbye","reason":"replaced"}`
	differs      = `{"type":"goodbye","reason":"protocol-differs"}`
	requestText  = `{"type":"request","id":"` + jobA + `","method":"record-backup-repository","params":{"jobId":"` + jobA + `","workspace":"sample","workspaceId":"` + jobA + `","repositoryId":"backups","url":"u"}}`
	cancelText   = `{"type":"request","id":"` + jobA + `","method":"cancel-job","params":{"jobId":"` + jobA + `"}}`
)

// again is the same request under another ID.
func again(request string) string { return strings.Replace(request, jobA, idB, 1) }

func reportText(id int) string {
	return fmt.Sprintf(`{"type":"job-event","jobId":"%s","workspace":"sample","operation":"rebuild","event":{"id":%d,"at":"2026-01-01T00:00:00Z","type":"log","data":{}}}`, jobA, id)
}

// table reads the steps of each side from the package documentation, in order.
func table(t *testing.T) map[string][]step {
	t.Helper()
	source, err := os.ReadFile("doc.go")
	if err != nil {
		t.Fatal(err)
	}
	_, rows, ok := strings.Cut(string(source), "//\tStep ")
	rows, _, _ = strings.Cut(rows, "\n//\n")
	if !ok {
		t.Fatal("the package documentation has no table of steps")
	}
	out := map[string][]step{}
	for _, row := range regexp.MustCompile(`(?m)^//\t(\w+) +(both|agent|controller) `).FindAllStringSubmatch(rows, -1) {
		for _, side := range []string{"agent", "controller"} {
			if row[2] == side || row[2] == "both" {
				out[side] = append(out[side], step(row[1]))
			}
		}
	}
	return out
}

// TestEachStepHasARow compares the steps the code names to the table.
func TestEachStepHasARow(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	named := map[step]bool{}
	for _, file := range files {
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		for _, found := range regexp.MustCompile(`(?m)^\tstep\w+ +step = "(\w+)"$`).FindAllStringSubmatch(string(source), -1) {
			named[step(found[1])] = true
		}
	}
	rows := map[step]bool{}
	for _, steps := range table(t) {
		for _, at := range steps {
			rows[at] = true
		}
	}
	if !maps.Equal(rows, named) || len(rows) == 0 {
		t.Errorf("the table has the steps %v, and the code %v", slices.Sorted(maps.Keys(rows)), slices.Sorted(maps.Keys(named)))
	}
}

// The ends a case brings.
const (
	aStop        = "a stop"
	aRemoval     = "a removal"
	aReplacement = "a replacement"
	aGoodbye     = "a goodbye"
	aLoss        = "a lost connection"
	aBrokenLine  = "a broken line"
	aFailure     = "a failure"
	aRefusal     = "a refusal"
)

// The moments it comes at.
const (
	before = "before"
	during = "during"
	// waiting is during a step that waits for the other side or for another
	// session, once it does.
	waiting = "waiting during"
)

// seen is one line of a scene's log: what was observed of a connection.
type seen struct{ name, what string }

// scene is one case: an end that comes to the connection "ours", at a moment of
// a step.
type scene struct {
	t      *testing.T
	side   string
	over   transport
	rows   []step
	at     step
	end    string
	moment string
	// other has ours speak another version of the protocol.
	other bool

	// bring makes the end come.
	bring func()
	// session and hosts are the Controller's.
	session func() (*Session, bool)
	hosts   func() []string
	// ask is a request that the side makes, and answer what it is answered.
	ask    agentprotocol.Params
	answer string

	mu      sync.Mutex
	dialing string
	lives   map[*life]string
	brought bool
	// asked counts the steps of ours that came to their decision before the end, by the call
	// that belongs to them, and decided those of them that were taken and whose call has not
	// begun. The end finds these under way. Several can be at once.
	asked    map[string]int
	decided  map[string]int
	log      []seen
	stopped  bool
	gone     map[string]bool
	sessions map[string]*Session
	parties  map[string]*party
	causes   map[string]error
	quiet    bool

	problemsMu sync.Mutex
	problems   []string
}

func (c *scene) fail(format string, args ...any) {
	c.problemsMu.Lock()
	defer c.problemsMu.Unlock()
	c.problems = append(c.problems, fmt.Sprintf(format, args...))
}

// report fails the case with everything that was wrong, after its log.
func (c *scene) report() {
	if len(c.problems) == 0 {
		return
	}
	c.t.Logf("the log: %v", c.log)
	for _, problem := range slices.Compact(c.problems) {
		c.t.Error(problem)
	}
}

// locked runs do with what the goroutines of a case share.
func (c *scene) locked(do func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	do()
}

func (c *scene) saw(name, what string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log = append(c.log, seen{name, what})
}

func (c *scene) count(name, what string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range c.log {
		if s == (seen{name, what}) {
			n++
		}
	}
	return n
}

func (c *scene) has(name, what string) bool { return c.count(name, what) > 0 }

func (c *scene) isGone(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopped || c.gone[name]
}

func (c *scene) index(at step) int { return slices.Index(c.rows, at) }

// row names the call that belongs to a step.
func (c *scene) callAt(at step) string {
	switch at {
	case stepDial:
		return "Dial"
	case stepKey, stepApproval:
		return "Approved"
	case stepVersion:
		return "ProtocolDiffers"
	case stepHello:
		return "Hello"
	}
	return string(at)
}

// watch is told when a step comes. It judges nothing of it.
func (c *scene) watch(l *life, at step, begins bool) {
	c.mu.Lock()
	if c.lives[l] == "" {
		c.lives[l] = c.dialing
		if c.side == "agent" {
			c.dialing = "another" // It dials by itself.
		}
	}
	name, call := c.lives[l], c.callAt(at)
	if name == "ours" && begins && c.asked[call] > 0 {
		c.asked[call]--
		c.decided[call]++
	}
	c.mu.Unlock()
	if !slices.Contains(c.rows, at) {
		c.fail("the step %s of the %s has no row in the table", at, c.side)
	}
	if name == "ours" && at == c.at && (c.moment == before && !begins || c.moment == during && begins) {
		c.comes()
		if begins {
			time.Sleep(time.Second)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if name == "ours" && !begins && !c.stopped && !c.gone[name] {
		c.asked[call]++
	}
}

// comes makes the end come, once.
func (c *scene) comes() {
	c.mu.Lock()
	again := c.brought
	c.brought = true
	c.mu.Unlock()
	if again {
		return
	}
	c.bring()
	c.mu.Lock()
	switch {
	case c.end == aStop:
		c.stopped = true
	case c.end == aRemoval:
		c.gone["before"], c.gone["ours"] = true, true
	case c.atOnce():
		c.gone["ours"] = true
	}
	c.mu.Unlock()
	c.probe()
}

// atOnce says, of the ends that not every step notices, whether this one does.
func (c *scene) atOnce() bool {
	at := c.index(c.at)
	switch c.end {
	case aReplacement:
		// Only a session that has its host's place is replaced.
		return at > c.index(stepReplacement) || c.at == stepReplacement && c.moment == waiting
	case aGoodbye, aLoss, aBrokenLine:
		// A dial that loses its server fails, and only that ends it.
		return at > c.index(stepOpen) || c.moment == waiting && c.at != stepReplacement && c.at != stepDial
	}
	return false
}

// limit is the last step ours can take. What belongs to a later one must not be
// observed.
func (c *scene) limit() int {
	if c.other {
		return min(c.lastStep(), c.index(stepVersion))
	}
	return c.lastStep()
}

func (c *scene) lastStep() int {
	at, last := c.index(c.at), len(c.rows)-1
	switch {
	case c.end == aStop, c.end == aRemoval, c.atOnce():
		if c.moment == before {
			return at - 1
		}
		return at
	case c.end == aFailure, c.end == aRefusal:
		return at
	case c.end == aReplacement:
		return last
	case c.at == stepHello && c.side == "agent", c.at == stepKey, c.at == stepDial:
		return at // The other side is not there to answer.
	case c.end == aLoss && c.at == stepHello && c.over.name == "pipe":
		return at // A pipe loses the hello that was not read.
	case c.end == aLoss && c.side == "controller" && at <= c.index(stepWelcome):
		return c.index(stepWelcome) // It cannot be written.
	}
	return last // What the connection brings is read once the session is open.
}

// call is what every function of the caller does: it lasts a second.
func (c *scene) call(ctx context.Context, name, what string, do func()) {
	c.mu.Lock()
	over := c.stopped || c.gone[name]
	if over && what != "Ended" && (name != "ours" || c.decided[what] <= 0) {
		c.fail("%s of %s was called after the end", what, name)
	}
	if name == "ours" {
		c.decided[what]--
	}
	c.log = append(c.log, seen{name, what + " called"})
	c.mu.Unlock()
	if over && ctx != nil && ctx.Err() == nil {
		c.fail("the context of %s goes on after the end", what)
	}
	if do != nil {
		do()
	}
	time.Sleep(time.Second)
	if c.isGone(name) && ctx != nil && ctx.Err() == nil {
		c.fail("the context of %s goes on after the end", what)
	}
	c.saw(name, what+" returned")
}

func nameOf(s *Session) string { return s.Hello().Host.MenagerieVersion }

// carries makes a request and sends a report, and checks what each answers.
func (c *scene) carries(s *Session, where string, want error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, asked := s.call(ctx, c.ask)
	sent := s.Send(ctx, event(9))
	if want == nil && c.side == "controller" {
		sent = nil // It has no report to send.
	}
	if name := nameOf(s); want == nil && (c.ends(name) || name == "later" && !c.isGone("ours")) {
		return // The end came meanwhile, or ours took the place of later.
	}
	if !errors.Is(asked, want) {
		c.fail("Call %s gives %v, not %v", where, asked, want)
	}
	if !errors.Is(sent, want) {
		c.fail("Send %s gives %v, not %v", where, sent, want)
	}
}

// probe asks everything a caller can ask about a session. What only grows is
// read on the right side of the question: that a session is over before it, and
// that it was set up after it.
func (c *scene) probe() {
	c.mu.Lock()
	sessions, over := maps.Clone(c.sessions), map[string]bool{}
	for name := range c.sessions {
		over[name] = c.stopped || c.gone[name] || slices.Contains(c.log, seen{name, "Ended called"})
	}
	c.mu.Unlock()
	for name, s := range sessions {
		if over[name] {
			c.carries(s, "after the end", ErrEnded)
		}
	}
	if c.session == nil {
		return
	}
	usable := func(name string) bool { return !over[name] && c.has(name, "Starting returned") }
	if s, ok := c.session(); ok {
		if name := nameOf(s); !usable(name) {
			c.fail("Session shows %s before it was set up or after its end", name)
		} else if name == "ours" && c.wasBrought() && c.limit() < c.index(stepOpen) {
			c.fail("Session shows ours, which was not to open")
		}
	}
	if slices.Contains(c.hosts(), testHost) && !slices.ContainsFunc(slices.Collect(maps.Keys(sessions)), usable) {
		c.fail("Hosts lists the host without a session that is set up and has not ended")
	}
}

// ends says that the end has come to a session, or is on its way: whoever waits there can hear of
// it before the case has noted it.
func (c *scene) ends(name string) bool {
	return c.isGone(name) || c.wasBrought() && (c.end == aStop || c.end == aRemoval && name != "later" || name == "ours" && c.atOnce())
}

func (c *scene) wasBrought() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.brought
}

// probes asks again and again, until quiet.
func (c *scene) probes() {
	for {
		c.mu.Lock()
		quiet := c.quiet
		c.mu.Unlock()
		if quiet {
			return
		}
		c.probe()
		time.Sleep(250 * time.Millisecond)
	}
}

func (c *scene) handler() Handler {
	return Handler{
		Starting: func(s *Session) {
			name := nameOf(s)
			c.mu.Lock()
			c.sessions[name] = s
			c.mu.Unlock()
			c.call(nil, name, "Starting", func() {
				want := ErrNotStarted
				if c.isGone(name) {
					want = ErrEnded
				}
				c.carries(s, "in Starting", want)
			})
		},
		Started: func(ctx context.Context, s *Session) {
			name := nameOf(s)
			c.call(ctx, name, "Started", func() {
				if c.isGone(name) {
					c.carries(s, "in Started after the end", ErrEnded)
				} else if name != "ours" || !c.wasBrought() || c.end == aReplacement {
					c.carries(s, "in Started", nil)
				}
			})
		},
		Received: func(ctx context.Context, s *Session, report agentprotocol.Report) {
			c.call(ctx, nameOf(s), "Received", func() {
				c.saw(nameOf(s), fmt.Sprint("report ", report.(agentprotocol.JobEvent).Event.ID))
			})
		},
		Answer: func(ctx context.Context, s *Session, params agentprotocol.Params) (agentprotocol.Result, error) {
			c.call(ctx, nameOf(s), "Answer", nil)
			if params.Method() == "cancel-job" {
				return agentprotocol.CancelJobResult{}, nil
			}
			return agentprotocol.RecordBackupRepositoryResult{}, nil
		},
		Ended: func(s *Session, cause error) {
			name := nameOf(s)
			c.mu.Lock()
			c.causes[name] = cause
			c.mu.Unlock()
			c.call(nil, name, "Ended", func() {
				if name == "before" && c.at == stepReplacement && c.moment == waiting {
					c.comes()
				}
			})
		},
	}
}

// party is the other side of a connection. Its lines are written by one
// goroutine, because a write to a pipe holds a lock that the fake clock does not
// see as waiting.
type party struct {
	*peer
	out chan []string
}

func (c *scene) meet(name string, p *peer) *party {
	other := &party{p, make(chan []string, 100)}
	go func() {
		for lines := range other.out {
			other.sendAtOnce(lines...)
		}
	}()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.parties[name] = other
	return other
}

// ours is the other side of the connection under test.
func (c *scene) ours() *party {
	time.Sleep(time.Millisecond) // It has the connection by then.
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.parties["ours"]
}

// reads takes what arrives until the connection closes. greeting is the line
// that has the party say first, and the welcome or the hello itself the answer.
func (c *scene) reads(name string, other *party, greeting string, first ...string) {
	for line := other.read(); line != ""; line = other.read() {
		switch {
		case strings.HasPrefix(line, greeting):
			c.saw(name, "greeting read")
			if name == "ours" && c.side == "agent" && c.at == stepHello && c.moment == waiting {
				time.Sleep(time.Second)
				c.comes()
			}
			other.out <- first
			if name != "ours" {
				other.out <- []string{again(first[len(first)-1])}
			}
			if name == "ours" && c.at == stepEnded {
				go func() { time.Sleep(6 * time.Second); other.close() }()
			}
		case strings.HasPrefix(line, `{"type":"goodbye"`):
			c.saw(name, line)
		case strings.HasPrefix(line, `{"type":"request"`):
			c.saw(name, "request read")
			other.out <- []string{replyTo(c.t, line, c.ask.Method(), c.answer)}
		case strings.HasPrefix(line, `{"type":"reply"`):
			c.saw(name, "reply read")
		case strings.HasPrefix(line, `{"type":"job-event"`):
			c.saw(name, "report read")
		default:
			c.fail("%s read %q", name, line)
		}
	}
	c.saw(name, "closed")
}

// active is the connection whose session was set up and has not ended.
func (c *scene) active() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	active := ""
	for _, s := range c.log {
		switch s.what {
		case "Starting called":
			active = s.name
		case "Ended called":
			active = ""
		}
	}
	return active
}

// judge holds the log to what the package documentation promises of every
// connection.
func (c *scene) judge() {
	c.mu.Lock()
	log := slices.Clone(c.log)
	causes := maps.Clone(c.causes)
	brought := c.brought
	c.mu.Unlock()
	if !brought {
		c.fail("no case reaches %s of the %s", c.at, c.side)
	}
	first := func(name, what string) int { return slices.Index(log, seen{name, what}) }
	count := func(name, what string) (n int) {
		for _, s := range log {
			if s == (seen{name, what}) {
				n++
			}
		}
		return n
	}
	names := map[string]bool{}
	for i, s := range log {
		names[s.name] = true
		if s.what == "Starting called" {
			for other := range names {
				if other != s.name && slices.Contains(log[:i], seen{other, "Starting called"}) && !slices.Contains(log[:i], seen{other, "Ended returned"}) {
					c.fail("Starting of %s was called before Ended of %s returned", s.name, other)
				}
			}
		}
	}
	delete(names, "")
	for name := range names {
		starting, ended := first(name, "Starting returned"), first(name, "Ended called")
		for i, s := range log {
			call, called := strings.CutSuffix(s.what, " called")
			if s.name != name || !called {
				continue
			}
			handlers := slices.Contains([]string{"Started", "Received", "Answer", "Ended"}, call)
			if handlers && (starting < 0 || i < starting) {
				c.fail("%s of %s was called before Starting returned", call, name)
			}
			if ended >= 0 && i > ended {
				c.fail("%s of %s was called after Ended", call, name)
			}
		}
		for _, call := range []string{"Starting", "Started", "Received", "Answer"} {
			if ended >= 0 {
				if a, b := count(name, call+" called"), len(slices.DeleteFunc(slices.Clone(log[:ended]), func(s seen) bool { return s != seen{name, call + " returned"} })); a != b {
					c.fail("Ended of %s was called while %s was under way", name, call)
				}
			}
		}
		for what, most := range map[string]int{"Starting called": 1, "Started called": 1, "Ended called": 1, "Answer called": 2, "report 1": 1, "report 2": 1, "greeting read": 1, "request read": count(name, "Started called")} {
			if got := count(name, what); got > most {
				c.fail("%s: %q %d times", name, what, got)
			}
		}
		if two := first(name, "report 2"); two >= 0 && (first(name, "report 1") < 0 || two < first(name, "report 1") || count(name, "Received returned") < 1 || first(name, "Received returned") > two) {
			c.fail("Received of %s did not get one report at a time, in order", name)
		}
		if c.side == "controller" && first(name, "greeting read") >= 0 && first(name, "greeting read") < starting {
			c.fail("%s had the welcome before Starting returned", name)
		}
		// An end that is told arrives, and the connection closes.
		var told *GoodbyeError
		if c.side == "controller" && first(name, "Ended returned") >= 0 && errors.As(causes[name], &told) {
			if goodbye := first(name, `{"type":"goodbye","reason":"`+string(told.Reason)+`"}`); goodbye < 0 || goodbye > first(name, "closed") {
				c.fail("%s was not told %s", name, told.Reason)
			}
		}
		if first(name, "Ended returned") >= 0 && first(name, "closed") < 0 {
			c.fail("the connection of %s did not close", name)
		}
	}
	// Nothing of ours belongs to a step after the last it can take. Answer runs
	// beside the steps after open.
	if limit := c.limit(); brought {
		for what, at := range map[string]step{"Hello called": stepHello, "ProtocolDiffers called": stepVersion, "Starting called": stepStarting, "Started called": stepStarted, "Received called": stepReceived, "Answer called": stepOpen} {
			if slices.Contains(c.rows, at) && c.index(at) > limit && first("ours", what) >= 0 {
				c.fail("ours: %q after the last step it can take, %s", what, c.rows[max(limit, 0)])
			}
		}
		if c.side == "controller" && c.index(stepWelcome) > limit && first("ours", "greeting read") >= 0 {
			c.fail("ours had a welcome after the last step it can take")
		}
		if c.side == "controller" && c.over.name == "ssh" && c.index(stepApproval) > limit && count("ours", "Approved called") > 1 {
			c.fail("ours was looked up again after the last step it can take")
		}
	}
}

// complete checks that a session that was left alone did everything.
func (c *scene) complete(name string) {
	reports := map[string]int{"controller": 2}[c.side]
	requests := 2
	if name == "ours" {
		requests = 1
	}
	want := map[string]int{"Starting returned": 1, "Started returned": 1, "Received returned": reports, "Answer returned": requests, "reply read": requests, "request read": 1, "greeting read": 1}
	if c.side == "agent" {
		want["report read"] = 1
	}
	for what, times := range want {
		if got := c.count(name, what); got != times {
			c.fail("%s, which goes on: %q %d times, not %d", name, what, got, times)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if slices.Index(c.log, seen{name, "Answer called"}) > slices.Index(c.log, seen{name, "Started returned"}) {
		c.fail("Answer of %s waited for Started", name)
	}
	calls := slices.DeleteFunc(slices.Clone(c.log), func(s seen) bool { return s.name != name || !strings.HasPrefix(s.what, "Answer ") })
	if requests == 2 && len(calls) > 1 && calls[1].what != "Answer called" {
		c.fail("Answer of %s waited for itself", name)
	}
}

// settled ends a case: the session that goes on falls silent, or the side stops
// while it runs.
func (c *scene) settled(stop func(), stopped string, wait func()) {
	c.judge()
	c.locked(func() { c.quiet = true })
	if name := c.active(); name != "" {
		c.complete(name)
		if c.moment != before {
			time.Sleep(50 * time.Second)
			c.locked(func() {
				if cause := c.causes[name]; !errors.Is(cause, ErrSilent) {
					c.fail("%s fell silent, and Ended was told %v", name, cause)
				}
			})
		}
	}
	c.locked(func() { c.stopped = true })
	stop()
	wait()
	c.saw("", stopped)
	time.Sleep(5 * time.Second)
	c.judge()
	c.mu.Lock()
	log := slices.Clone(c.log)
	for _, other := range c.parties {
		close(other.out)
		other.close()
	}
	c.mu.Unlock()
	for _, s := range log[slices.Index(log, seen{"", stopped}):] {
		if strings.HasSuffix(s.what, " called") || strings.HasSuffix(s.what, " returned") && s.name != "" {
			c.fail("%s of %s after %s", s.what, s.name, stopped)
		}
	}
	for _, s := range log {
		if s.what == "Starting called" && c.count(s.name, "Ended returned") != 1 {
			c.fail("Starting of %s was called, and Ended returned %d times", s.name, c.count(s.name, "Ended returned"))
		}
	}
	c.report()
}

// told checks what Ended was told of ours, when the end that came is the cause.
func (c *scene) told() {
	c.mu.Lock()
	cause, called := c.causes["ours"]
	c.mu.Unlock()
	if !called || c.at == stepEnded || !c.isGone("ours") {
		return
	}
	var goodbye *GoodbyeError
	var invalid *agentprotocol.InvalidError
	ok := false
	switch reason := errors.As(cause, &goodbye); c.end {
	case aStop:
		ok = reason && goodbye.Reason == agentprotocol.ShuttingDown || c.side == "agent" && errors.Is(cause, context.Canceled)
	case aRemoval, aGoodbye:
		ok = reason && goodbye.Reason == agentprotocol.HostRemoved
	case aReplacement:
		ok = reason && goodbye.Reason == agentprotocol.Replaced
	case aBrokenLine:
		ok = errors.As(cause, &invalid)
	case aLoss:
		ok = !reason && !errors.Is(cause, context.Canceled) && !errors.Is(cause, ErrSilent)
	}
	if !ok {
		c.fail("Ended was told %v of %s", cause, c.end)
	}
}

// cases runs test for each end at each moment of each step of a side. leftOut
// says why a case cannot be brought about.
func cases(t *testing.T, side string, ends []string, leftOut func(c *scene) string, test func(t *testing.T, c *scene)) {
	rows := table(t)[side]
	for _, at := range rows {
		for _, end := range ends {
			for _, when := range []string{before, during, waiting} {
				if when == waiting && !slices.Contains([]step{stepDial, stepKey, stepHello, stepReplacement}, at) || when != during && (end == aFailure || end == aRefusal) {
					continue // The other steps wait for nobody, and a step fails during it.
				}
				// Another version of the protocol goes as far as its own step.
				for _, other := range []bool{false, true} {
					own := slices.Index(rows, stepVersion)
					if other && (side == "agent" || slices.Index(rows, at) > own) || !other && at == stepVersion {
						continue
					}
					name := fmt.Sprintf("%s %s %s", end, when, at)
					if other {
						name += " of another version"
					}
					for _, over := range transports {
						t.Run(name+"/"+over.name, func(t *testing.T) {
							t.Parallel()
							c := &scene{
								side: side, over: over, rows: rows, at: at, end: end, moment: when, other: other,
								lives: map[*life]string{}, asked: map[string]int{}, decided: map[string]int{}, gone: map[string]bool{}, sessions: map[string]*Session{}, parties: map[string]*party{}, causes: map[string]error{},
							}
							if why := leftOut(c); why != "" {
								t.Skip(why)
							}
							synctest.Test(t, func(t *testing.T) { c.t = t; test(t, c) })
						})
					}
				}
			}
		}
	}
}

// failing says why a step that calls nothing cannot fail.
func failing(c *scene, fails ...step) string {
	if c.end != aFailure && c.end != aRefusal || slices.Contains(fails, c.at) {
		return ""
	}
	switch c.at {
	case stepHello:
		return "a hello or an answer that is wrong is a broken line"
	case stepWelcome:
		return "a welcome that cannot be written is a lost connection"
	}
	return "it calls nothing that returns an error"
}

var errFailure = errors.New("the test has the step fail")

// TestTheEndAtEachStepOfTheController brings each end to a connection that
// replaces the session of another one, "before". An agent that takes the place
// of ours is "later".
func TestTheEndAtEachStepOfTheController(t *testing.T) {
	t.Parallel()
	ends := []string{aStop, aRemoval, aReplacement, aLoss, aBrokenLine, aFailure, aRefusal}
	leftOut := func(c *scene) string {
		switch {
		case c.over.name == "pipe" && c.at == stepKey:
			return "a pipe has no key"
		case c.over.name == "pipe" && c.at == stepApproval && (c.end == aFailure || c.end == aRefusal):
			return "a pipe needs no approval"
		case c.at == stepKey && c.end == aBrokenLine:
			return "there is no channel yet to write a line to"
		}
		return failing(c, stepKey, stepApproval)
	}
	cases(t, "controller", ends, leftOut, func(t *testing.T, c *scene) {
		ctx, stop := context.WithCancel(context.Background())
		names, sockets := map[string]string{}, map[string]net.Conn{}
		controller := NewController(ctx, ControllerOptions{
			Version: "1.0.0", HostKey: newKey(t), Handler: c.handler(), watch: c.watch,
			// It says yes also after the end: a lookup can have been answered just
			// before.
			Approved: func(ctx context.Context, peer Peer) (bool, error) {
				var name string
				c.locked(func() { name = names[peer.Fingerprint] })
				c.call(ctx, name, "Approved", nil)
				if name == "ours" && (c.at == stepKey || c.count(name, "Approved called") == 2) {
					switch c.end {
					case aFailure:
						return true, errFailure
					case aRefusal:
						return false, nil
					}
				}
				return true, nil
			},
			ProtocolDiffers: func(ctx context.Context, peer Peer, version int) {
				c.locked(func() {
					if version != 3 || c.over.name == "ssh" && names[peer.Fingerprint] != "ours" {
						c.fail("version %d was reported of %+v", version, peer)
					}
				})
				c.call(ctx, "ours", "ProtocolDiffers", nil)
			},
		})
		c.session, c.hosts = func() (*Session, bool) { return controller.Session(testHost) }, controller.Hosts
		c.ask, c.answer = agentprotocol.Policies{}, `{"grant":null,"policies":[]}`

		dial := func(string) Dial { return controller.Pipe(testHost) }
		if c.over.name == "ssh" {
			network := newMemory()
			go func() {
				if err := controller.Serve(network); err != nil {
					c.fail("Serve returned %v", err)
				}
			}()
			dial = func(name string) Dial {
				key := newKey(t)
				c.locked(func() { names[ssh.FingerprintSHA256(key.PublicKey())] = name })
				d := SSH{HostKey: ssh.FingerprintSHA256(controller.opts.HostKey.PublicKey()), Name: testHost, Key: key}
				d.dial = func(ctx context.Context, net, address string) (net.Conn, error) {
					conn, err := network.dial(ctx, net, address)
					c.locked(func() { sockets[name] = conn })
					return conn, err
				}
				if name == "ours" && c.at == stepKey && c.moment == waiting {
					// The lookup is over by then, and the controller waits for the channel.
					d.connected = func() { time.Sleep(2 * time.Second); c.comes() }
				}
				return d.Dial
			}
		}
		connect := func(name string) {
			c.locked(func() { c.dialing = name })
			conn, err := dial(name)(context.Background())
			if err != nil {
				c.saw(name, "closed")
				return
			}
			agent := c.meet(name, newPeer(t, conn))
			hello := strings.Replace(helloText, `"menagerieVersion":"1.0.0"`, `"menagerieVersion":"`+name+`"`, 1)
			if name == "ours" {
				if c.other {
					hello = otherHello
				}
				if c.at == stepHello && c.moment == waiting {
					time.Sleep(time.Second)
					c.comes()
				}
			}
			agent.out <- []string{hello}
			c.reads(name, agent, `{"type":"welcome"`, reportText(1), reportText(2), requestText)
		}
		c.bring = map[string]func(){
			aStop:    stop,
			aRemoval: func() { controller.End(testHost, agentprotocol.HostRemoved) },
			aReplacement: func() {
				go connect("later")
				// Until it has the host's place, and waits for the one before.
				time.Sleep(2500 * time.Millisecond)
			},
			aLoss: func() {
				if c.at == stepKey {
					var socket net.Conn
					c.locked(func() { socket = sockets["ours"] })
					_ = socket.Close()
				} else {
					c.ours().close()
				}
				time.Sleep(time.Second)
			},
			aBrokenLine: func() { c.ours().out <- []string{brokenLine}; time.Sleep(time.Second) },
			aFailure:    func() {},
			aRefusal:    func() {},
		}[c.end]

		go c.probes()
		go connect("before")
		time.Sleep(8 * time.Second)
		c.complete("before")
		go connect("ours")
		time.Sleep(22 * time.Second)

		// Who is left, and what everybody is told of it.
		want := ""
		switch took := !c.other && c.limit() >= c.index(stepReplacement); {
		case c.end == aStop, c.end == aRemoval:
		case c.end == aReplacement && took && !c.isGone("ours"):
			want = "ours" // It took the place last.
		case c.end == aReplacement:
			want = "later"
		case !took:
			want = "before"
		}
		if got := c.active(); got != want {
			c.fail("the session that goes on is of %q, not %q", got, want)
		}
		s, ok := controller.Session(testHost)
		if ok != (want != "") || ok && nameOf(s) != want {
			c.fail("Session shows %v, and %q goes on", ok, want)
		}
		if got := controller.Hosts(); slices.Contains(got, testHost) != (want != "") {
			c.fail("Hosts lists %q, and %q goes on", got, want)
		}
		c.told()
		// A connection that had said hello is told why it ended.
		if goodbye := map[string]string{aStop: shuttingDown, aRemoval: removed, aReplacement: replaced}[c.end]; c.isGone("ours") && goodbye != "" && c.index(c.at) > c.index(stepHello) && c.at != stepEnded && !c.has("ours", goodbye) {
			c.fail("ours was not told of %s", c.end)
		}
		if c.other && c.limit() >= c.index(stepVersion) && c.end == aReplacement && !c.has("ours", differs) {
			c.fail("ours was not told that the versions differ")
		}
		c.settled(stop, "Wait returned", controller.Wait)
	})
}

// TestTheEndAtEachStepOfTheAgent brings each end to an agent's first
// connection. The agent dials again after each but a stop.
func TestTheEndAtEachStepOfTheAgent(t *testing.T) {
	t.Parallel()
	ends := []string{aStop, aGoodbye, aLoss, aBrokenLine, aFailure}
	leftOut := func(c *scene) string {
		switch {
		case c.at == stepDial && c.moment == waiting && c.over.name == "pipe":
			return "a pipe is there at once"
		case c.at == stepDial && (c.end == aGoodbye || c.end == aBrokenLine):
			return "there is no channel yet to write a line to"
		case c.at == stepDial && c.end == aLoss && c.moment != waiting:
			return "there is no connection yet"
		}
		return failing(c, stepDial)
	}
	cases(t, "agent", ends, leftOut, func(t *testing.T, c *scene) {
		ctx, stop := context.WithCancel(context.Background())
		c.ask, c.answer = agentprotocol.RecordBackupRepository{JobID: jobA, Workspace: "sample", WorkspaceID: jobA}, `{}`
		dials := 0
		current := func() string {
			c.mu.Lock()
			defer c.mu.Unlock()
			if dials == 1 {
				return "ours"
			}
			return fmt.Sprint("dial ", dials)
		}
		script := c.over.script(t, func(p *peer) {
			name := current()
			controller := c.meet(name, p)
			c.reads(name, controller, `{"type":"hello"`, welcomeText, cancelText)
			p.close()
		})
		// The server that ours reaches while it dials reads and says nothing.
		var server socket
		deaf := SSH{Name: testHost, Key: newKey(t), dial: func(context.Context, string, string) (net.Conn, error) {
			a, b := newBuffer(), newBuffer()
			server = socket{a, b}
			go func() {
				_, _ = server.Read(make([]byte, 1))
				c.comes()
				_, _ = io.Copy(io.Discard, server)
			}()
			return socket{b, a}, nil
		}}
		c.bring = map[string]func(){
			aStop:    stop,
			aGoodbye: func() { c.ours().out <- []string{removed}; time.Sleep(time.Second) },
			aLoss: func() {
				if c.at == stepDial {
					_ = server.Close()
				} else {
					c.ours().close()
				}
				time.Sleep(time.Second)
			},
			aBrokenLine: func() { c.ours().out <- []string{brokenLine}; time.Sleep(time.Second) },
			aFailure:    func() {},
		}[c.end]
		c.dialing = "ours"
		done := make(chan struct{})
		go func() {
			defer close(done)
			Run(ctx, AgentOptions{
				Handler: c.handler(), watch: c.watch,
				Hello: func() agentprotocol.Hello {
					hello := testHello()
					hello.Host.MenagerieVersion = current()
					c.call(nil, current(), "Hello", nil)
					return hello
				},
				Dial: func(ctx context.Context) (conn io.ReadWriteCloser, err error) {
					c.locked(func() { dials++ })
					name := current()
					c.call(ctx, name, "Dial", func() {
						switch {
						case name == "ours" && c.end == aFailure:
							err = errFailure
						case name == "ours" && c.at == stepDial && c.moment == waiting:
							conn, err = deaf.Dial(ctx)
						default:
							conn, err = script(ctx)
						}
					})
					return conn, err
				},
			})
		}()
		go c.probes()
		time.Sleep(26 * time.Second)

		if got := c.active(); (got == "") != (c.end == aStop) || got == "ours" {
			c.fail("the session that goes on is of %q", got)
		}
		c.told()
		c.settled(stop, "Run returned", func() { <-done })
	})
}
