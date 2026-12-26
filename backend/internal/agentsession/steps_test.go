package agentsession

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// These tests make their cases from the table in the package documentation:
// each end of a session, just before and during each step of each side, over
// both transports. What holds is the same in every case, so a case is not
// written out, and a step without a row, or that no case reaches, fails.

const (
	otherHello   = `{"type":"hello","protocol":2}`
	reportText   = `{"type":"job-event","jobId":"` + jobA + `","event":{"id":1,"type":"log","data":{}}}`
	requestText  = `{"type":"request","id":"` + jobA + `","method":"record-backup-repository","params":{"jobId":"` + jobA + `","workspace":"sample","url":"u"}}`
	cancelText   = `{"type":"request","id":"` + jobA + `","method":"cancel-job","params":{"jobId":"` + jobA + `"}}`
	shuttingDown = `{"type":"goodbye","reason":"shutting-down"}`
	removed      = `{"type":"goodbye","reason":"host-removed"}`
	replaced     = `{"type":"goodbye","reason":"replaced"}`
	differs      = `{"type":"goodbye","reason":"protocol-differs"}`
)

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

// The moments an end comes at.
const (
	before = "before"
	during = "during"
	// waiting is during a step that waits for somebody else, once it does.
	waiting = "waiting during"
)

// scene is one case: an end that comes to the connection "ours", at a moment of
// a step.
type scene struct {
	t      *testing.T
	side   string
	rows   []step
	at     step
	end    string
	moment string
	// other has ours speak another version of the protocol.
	other bool

	// bring makes the end come. It returns when the side can know of it.
	bring func()
	// shown is the host's session, on the controller's side.
	shown func() (*Session, bool)
	// ask is a request that the side makes.
	ask agentprotocol.Params

	mu sync.Mutex
	// dialing names the next connection whose life shows up.
	dialing  string
	names    map[*life]string
	last     map[*life]step
	sessions map[*life]*Session
	peers    map[string]*peer
	read     map[string][]string
	causes   map[string]error
	trace    []moment
	problems chan string
	// brought says that the end was made to come, and came that it ended ours.
	brought, came bool
}

// moment is one line of a scene's trace.
type moment struct {
	name string
	at   step
	what string
}

func newScene(t *testing.T, side string, rows []step, at step, end, when string, other bool) *scene {
	return &scene{
		t: t, side: side, rows: rows, at: at, end: end, moment: when, other: other,
		names: map[*life]string{}, last: map[*life]step{}, sessions: map[*life]*Session{}, peers: map[string]*peer{},
		read: map[string][]string{}, causes: map[string]error{}, problems: make(chan string, 1000),
	}
}

func (c *scene) name(l *life) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.names[l] == "" {
		c.names[l] = c.dialing
	}
	return c.names[l]
}

func (c *scene) note(l *life, at step, what string) {
	name := c.name(l)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last[l] = at
	c.trace = append(c.trace, moment{name, at, what})
}

func (c *scene) has(name string, at step, what string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.trace, moment{name, at, what})
}

// peer is the other end of ours.
func (c *scene) peer() *peer {
	time.Sleep(time.Millisecond) // It has the connection by then.
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peers["ours"]
}

func (c *scene) ended() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.came
}

// watch is told of every decision.
func (c *scene) watch(l *life, at step, begins bool) {
	name := c.name(l)
	if !slices.Contains(c.rows, at) {
		c.fail("the step %s of the %s has no row in the table", at, c.side)
	}
	if name == "ours" {
		c.over(l)
	}
	if begins {
		if name == "ours" && at != stepEnded && c.ended() {
			c.fail("%s began after the end", at)
		}
		c.note(l, at, "begins")
	}
	if name == "ours" && at == c.at && (c.moment == before && !begins || c.moment == during && begins) {
		c.comes(l)
		if begins {
			// The step goes on.
			time.Sleep(time.Second)
		}
	}
}

// comes makes the end come, once.
func (c *scene) comes(l *life) {
	c.mu.Lock()
	again := c.brought
	c.brought = true
	c.mu.Unlock()
	if again {
		return
	}
	c.bring()
	c.mu.Lock()
	c.came = c.ends()
	c.mu.Unlock()
	if l != nil {
		c.over(l)
	}
}

// ends says whether the end has ended ours when bring returned. The table says
// so of each.
func (c *scene) ends() bool {
	at := slices.Index(c.rows, c.at)
	switch c.end {
	case "a stop", "a removal":
		return true
	case "a replacement":
		// Only a session that has its host's place is replaced.
		place := slices.Index(c.rows, stepReplacement)
		return at > place || at == place && c.moment == waiting
	default:
		// The side reads it while it waits for the hello or its answer, and from
		// the moment the session is open.
		return at > slices.Index(c.rows, stepOpen) || c.at == stepHello && c.moment == waiting
	}
}

// over checks that nothing of ours is left to its callers once the end came.
func (c *scene) over(l *life) {
	if !c.ended() {
		return
	}
	if c.shown != nil {
		if s, ok := c.shown(); ok && s.life == l {
			c.fail("the session is shown after the end, at %s", c.last[l])
		}
	}
	c.mu.Lock()
	s := c.sessions[l]
	c.mu.Unlock()
	if s == nil {
		return
	}
	if _, err := s.call(context.Background(), c.ask); !errors.Is(err, ErrEnded) {
		c.fail("a request after the end gives %v", err)
	}
}

// lifeOf is the life whose context a call was given, and its last step.
func (c *scene) lifeOf(ctx context.Context) (*life, step) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for l := range c.names {
		if l.ctx == ctx {
			return l, c.last[l]
		}
	}
	c.fail("a call has the context of no connection")
	return nil, ""
}

// call is what every function of the caller does: it lasts a second.
func (c *scene) call(ctx context.Context, l *life, at step) {
	name := c.name(l)
	if name == "ours" && at != stepEnded && c.ended() && !(at == c.at && c.moment == during) {
		c.fail("%s was called after the end", at)
	}
	time.Sleep(time.Second)
	if name == "ours" && c.ended() && ctx != nil && ctx.Err() == nil {
		c.fail("the context of %s goes on after the end", at)
	}
	c.note(l, at, "returned")
}

func (c *scene) handler() Handler {
	return Handler{
		Starting: func(s *Session) {
			c.mu.Lock()
			c.sessions[s.life] = s
			c.mu.Unlock()
			c.call(nil, s.life, stepStarting)
		},
		Started: func(ctx context.Context, s *Session) { c.call(ctx, s.life, stepStarted) },
		Received: func(ctx context.Context, s *Session, _ agentprotocol.Report) {
			c.call(ctx, s.life, stepReceived)
		},
		Answer: func(ctx context.Context, s *Session, params agentprotocol.Params) (agentprotocol.Result, error) {
			c.call(ctx, s.life, stepAnswer)
			if params.Method() == "cancel-job" {
				return agentprotocol.CancelJobResult{}, nil
			}
			return agentprotocol.RecordBackupRepositoryResult{}, nil
		},
		Ended: func(s *Session, cause error) {
			name := c.name(s.life)
			c.mu.Lock()
			c.causes[name] = cause
			c.mu.Unlock()
			if name == "before" && c.at == stepReplacement && c.moment == waiting {
				c.comes(nil)
			}
			c.call(nil, s.life, stepEnded)
		},
	}
}

// check looks at the whole trace: what holds of every connection, whatever
// ended it.
func (c *scene) check() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.brought {
		c.fail("no case reaches %s of the %s", c.at, c.side)
	}
	count := map[moment]int{}
	running := ""
	for _, m := range c.trace {
		if count[moment{m.name, stepEnded, "returned"}] > 0 {
			c.fail("%s of %s %s after Ended returned", m.at, m.name, m.what)
		}
		count[m]++
		if m.what == "returned" && count[m] > count[moment{m.name, m.at, "begins"}] {
			c.fail("%s of %s was called without a decision", m.at, m.name)
		}
		switch m {
		case moment{m.name, stepStarting, "begins"}:
			if running != "" {
				c.fail("Starting of %s begins before the last call of %s returned", m.name, running)
			}
			running = m.name
		case moment{m.name, stepEnded, "begins"}:
			for _, at := range []step{stepStarting, stepStarted, stepReceived, stepAnswer} {
				if a, b := count[moment{m.name, at, "begins"}], count[moment{m.name, at, "returned"}]; a != b {
					c.fail("Ended of %s begins while %s is under way", m.name, at)
				}
			}
		case moment{m.name, stepEnded, "returned"}:
			running = ""
		}
	}
	for _, name := range c.names {
		starting, ended := count[moment{name, stepStarting, "begins"}], count[moment{name, stepEnded, "begins"}]
		if starting > 1 || ended > starting || ended < starting && name != running {
			c.fail("Starting of %s was called %d times and Ended %d", name, starting, ended)
		}
	}
}

// fail keeps what is wrong for report.
func (c *scene) fail(format string, args ...any) {
	c.problems <- fmt.Sprintf(format, args...)
}

// report fails the case with everything that was wrong, after its trace.
func (c *scene) report() {
	close(c.problems)
	c.mu.Lock()
	defer c.mu.Unlock()
	for problem := range c.problems {
		if !c.t.Failed() {
			c.t.Logf("the trace: %v", c.trace)
		}
		c.t.Error(problem)
	}
}

// open is the connection whose session has started and not ended.
func (c *scene) open() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	open := ""
	for _, m := range c.trace {
		switch m {
		case moment{m.name, stepStarting, "begins"}:
			open = m.name
		case moment{m.name, stepEnded, "begins"}:
			open = ""
		}
	}
	return open
}

// cases runs test for each end at each moment of each step of a side.
func cases(t *testing.T, side string, ends []string, leftOut func(over transport, at step, end, when string) string, test func(t *testing.T, over transport, c *scene)) {
	rows := table(t)[side]
	for _, at := range rows {
		for _, end := range ends {
			for _, when := range []string{before, during, waiting} {
				if when == waiting && at != stepHello && at != stepReplacement {
					continue // The other steps wait for nobody.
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
							if why := leftOut(over, at, end, when); why != "" {
								t.Skip(why)
							}
							synctest.Test(t, func(t *testing.T) { test(t, over, newScene(t, side, rows, at, end, when, other)) })
						})
					}
				}
			}
		}
	}
}

// agent plays an agent against the controller until its connection closes.
func (c *scene) agent(name string, dial Dial) {
	c.mu.Lock()
	c.dialing = name
	c.mu.Unlock()
	conn, err := dial(context.Background())
	if err != nil {
		return
	}
	p := newPeer(c.t, conn)
	defer p.close()
	c.mu.Lock()
	c.peers[name] = p
	c.mu.Unlock()
	hello := helloText
	if name == "ours" {
		if c.other {
			hello = otherHello
		}
		if c.at == stepHello && c.moment == waiting {
			time.Sleep(time.Second)
			c.comes(nil)
		}
	}
	p.send(hello)
	for line := p.read(); line != ""; line = p.read() {
		c.mu.Lock()
		c.read[name] = append(c.read[name], line)
		c.mu.Unlock()
		if line != welcomeText {
			continue
		}
		p.send(reportText, requestText)
		if name == "ours" && c.at == stepEnded {
			time.Sleep(5 * time.Second)
			return
		}
	}
}

// TestTheEndAtEachStepOfTheController brings each end to a connection that
// replaces the session of another one, "before".
func TestTheEndAtEachStepOfTheController(t *testing.T) {
	t.Parallel()
	goodbyes := map[string]string{"a stop": shuttingDown, "a removal": removed, "a replacement": replaced}
	leftOut := func(over transport, at step, end, when string) string {
		switch {
		case over.name == "pipe" && at == stepKey:
			return "a pipe has no key"
		case at == stepKey && end == "a lost connection":
			return "SSH has no session to lose yet; TestASilentConnectionIsClosed closes such a connection"
		}
		return ""
	}
	cases(t, "controller", []string{"a stop", "a removal", "a replacement", "a lost connection"}, leftOut, func(t *testing.T, over transport, c *scene) {
		ctx, stop := context.WithCancel(context.Background())
		controller := NewController(ctx, ControllerOptions{
			Version: "1.0.0", HostKey: newKey(t), Handler: c.handler(), watch: c.watch,
			// It says yes also after the end: a lookup can have been answered just
			// before.
			Approved: func(ctx context.Context, _ Peer) (bool, error) {
				l, at := c.lifeOf(ctx)
				c.call(ctx, l, at)
				return true, nil
			},
			ProtocolDiffers: func(ctx context.Context, _ Peer, _ int) {
				l, _ := c.lifeOf(ctx)
				c.call(ctx, l, stepVersion)
			},
		})
		dial := over.dial(t, controller, testHost)
		c.shown = func() (*Session, bool) { return controller.Session(testHost) }
		c.ask = agentprotocol.Policies{}
		c.bring = map[string]func(){
			"a stop":    stop,
			"a removal": func() { controller.End(testHost, agentprotocol.HostRemoved) },
			"a replacement": func() {
				go c.agent("later", dial)
				// Until it has the host's place, and waits for the one before.
				time.Sleep(2500 * time.Millisecond)
			},
			"a lost connection": func() {
				c.peer().close()
				time.Sleep(time.Second)
			},
		}[c.end]

		go c.agent("before", dial)
		time.Sleep(8 * time.Second)
		go c.agent("ours", dial)
		time.Sleep(26 * time.Second)

		c.check()
		s, ok := controller.Session(testHost)
		if open := c.open(); ok != (open != "") || ok && c.name(s.life) != open {
			c.fail("the host's session is %v, and %q is open", ok, open)
		}
		took := !c.other && !c.ended()
		want := map[string]string{"a replacement": "later", "a lost connection": "before"}[c.end]
		if c.end == "a replacement" && took {
			want = "ours" // It took the place last.
		}
		if c.end == "a lost connection" && c.has("ours", stepReplacement, "begins") {
			want = ""
		}
		if open := c.open(); open != want {
			c.fail("the host's session is of %q, not %q", open, want)
		}

		// What the agent and Ended were told.
		read := c.read["ours"]
		if got, want := slices.Contains(read, welcomeText), c.has("ours", stepWelcome, "begins"); got != want && c.end != "a lost connection" {
			c.fail("the agent read %q, and the welcome was written: %v", read, want)
		}
		goodbye := goodbyes[c.end]
		if c.ended() && goodbye != "" && c.at != stepKey && c.at != stepHello && c.at != stepEnded {
			if len(read) == 0 || read[len(read)-1] != goodbye {
				c.fail("the agent read %q, and not the goodbye", read)
			}
			var told *GoodbyeError
			if cause, called := c.causes["ours"]; called && (!errors.As(cause, &told) || !strings.Contains(goodbye, `"`+string(told.Reason)+`"`)) {
				c.fail("Ended was told %v", cause)
			}
		} else if c.other && !c.ended() && c.end == "a replacement" && !slices.Contains(read, differs) {
			c.fail("an agent of another version read %q", read)
		}

		stop()
		controller.Wait()
		c.check()
		if open := c.open(); open != "" {
			c.fail("%s has not ended after Wait", open)
		}
		c.report()
	})
}

// TestTheEndAtEachStepOfTheAgent brings each end to an agent's first session. It
// dials again after each but a stop.
func TestTheEndAtEachStepOfTheAgent(t *testing.T) {
	t.Parallel()
	leftOut := func(_ transport, at step, end, _ string) string {
		if at == stepDial && end != "a stop" {
			return "there is no connection yet"
		}
		return ""
	}
	cases(t, "agent", []string{"a stop", "a goodbye", "a lost connection"}, leftOut, func(t *testing.T, over transport, c *scene) {
		ctx, stop := context.WithCancel(context.Background())
		c.ask = agentprotocol.RecordBackupRepository{JobID: jobA, Workspace: "sample"}
		// One at a time: a write to a pipe holds a lock, which the fake clock does not
		// see as waiting.
		saying := make(chan struct{}, 1)
		say := func(p *peer, lines ...string) {
			saying <- struct{}{}
			p.send(lines...)
			<-saying
		}
		var dials atomic.Int32
		dial := over.script(t, func(p *peer) {
			defer p.close()
			name := "next"
			if dials.Load() == 1 {
				name = "ours"
			}
			c.mu.Lock()
			c.peers[name] = p
			c.mu.Unlock()
			for line := p.read(); line != ""; line = p.read() {
				if !strings.HasPrefix(line, `{"type":"hello"`) {
					continue
				}
				if name == "ours" && c.at == stepHello && c.moment == waiting {
					time.Sleep(time.Second)
					c.comes(nil)
				}
				say(p, welcomeText, cancelText)
				if name == "ours" && c.at == stepEnded {
					time.Sleep(5 * time.Second)
					return
				}
			}
		})
		c.bring = map[string]func(){
			"a stop":            stop,
			"a goodbye":         func() { p := c.peer(); go say(p, removed); time.Sleep(time.Second) },
			"a lost connection": func() { c.peer().close(); time.Sleep(time.Second) },
		}[c.end]
		c.dialing = "ours"
		done := make(chan struct{})
		go func() {
			defer close(done)
			Run(ctx, AgentOptions{
				Hello: func() agentprotocol.Hello { return testHello() }, Handler: c.handler(), watch: c.watch,
				Dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
					dials.Add(1)
					return dial(ctx)
				},
			})
		}()
		time.Sleep(100 * time.Millisecond)
		c.mu.Lock()
		c.dialing = "next"
		c.mu.Unlock()
		time.Sleep(30 * time.Second)

		c.check()
		if want := map[bool]string{false: "next"}[c.end == "a stop"]; c.open() != want {
			c.fail("the agent's session is %q, not %q", c.open(), want)
		}
		if c.at == stepHello && c.has("ours", stepStarting, "begins") {
			c.fail("a session started of a connection that ended before its welcome")
		}
		stop()
		<-done
		c.check()
		if open := c.open(); open != "" {
			c.fail("%s has not ended after Run returned", open)
		}
		c.report()
	})
}
