package agentsession

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// These tests are the table of the package documentation: each end of a session
// at each of its steps, on both sides and over both transports. What is expected
// is written out, not taken from the code.

const (
	ownHello    = helloText
	otherHello  = `{"type":"hello","protocol":2}`
	reportText  = `{"type":"job-event","jobId":"` + jobA + `","event":{"id":1,"type":"log","data":{}}}`
	requestText = `{"type":"request","id":"` + jobA + `","method":"record-backup-repository","params":{"jobId":"` + jobA + `","workspace":"sample","url":"u"}}`
	cancelText  = `{"type":"request","id":"` + jobA + `","method":"cancel-job","params":{"jobId":"` + jobA + `"}}`
)

// diary keeps the beginning and the return of each call, by connection.
type diary struct {
	// lasts is how long a call goes on once the end has come. One that returns at
	// once shows that the next step knows of the end already, and one that lasts
	// that nothing overlaps it.
	lasts time.Duration
	mu    sync.Mutex
	lines []string
}

func (d *diary) write(line string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lines = append(d.lines, line)
}

func (d *diary) read() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.lines)
}

// call writes one call, and has the end come when it comes during this one.
func (d *diary) call(name string, during func()) {
	d.write(name)
	if during != nil {
		during()
		if d.lasts > 0 {
			time.Sleep(d.lasts)
		}
	}
	d.write(name + " returned")
}

// onWrite is a connection that calls during before it writes the welcome.
type onWrite struct {
	io.ReadWriteCloser
	during func()
}

func (c onWrite) Write(p []byte) (int, error) {
	if c.during != nil && bytes.Contains(p, []byte(`"welcome"`)) {
		c.during()
	}
	return c.ReadWriteCloser.Write(p)
}

// stage is a controller whose connections are told apart by name: "ours", which
// the end comes to, "before", the host's session before it, and "later", which
// replaces it.
type stage struct {
	*Controller
	diary
	over transport
	stop func()
	// step is the one the end comes during, and end what makes it come.
	step string
	end  func()
	// causes are what Ended was told, by connection.
	causes map[string]error
}

func newStage(t *testing.T, over transport, step string, lasts time.Duration) *stage {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	g := &stage{diary: diary{lasts: lasts}, over: over, stop: stop, step: step, causes: map[string]error{}}
	name := func(s *Session) string { return s.hello.Host.MenagerieVersion }
	g.Controller = NewController(ctx, ControllerOptions{
		Version: "1.0.0",
		ProtocolDiffers: func(_ context.Context, peer Peer, version int) {
			g.call(fmt.Sprintf("%s version %d", peer.Fingerprint, version), g.at(peer.Fingerprint, "version"))
		},
		Handler: Handler{
			Starting: func(s *Session) { g.call(name(s)+" Starting", g.at(name(s), "Starting")) },
			Started: func(ctx context.Context, s *Session) {
				g.call(name(s)+" Started", g.at(name(s), "Started"))
				g.ended(t, ctx, name(s), "Started")
			},
			Received: func(ctx context.Context, s *Session, _ agentprotocol.Report) {
				g.call(name(s)+" Received", g.at(name(s), "Received"))
				g.ended(t, ctx, name(s), "Received")
			},
			Answer: func(ctx context.Context, s *Session, _ agentprotocol.Params) (agentprotocol.Result, error) {
				g.call(name(s)+" Answer", g.at(name(s), "Answer"))
				g.ended(t, ctx, name(s), "Answer")
				return agentprotocol.RecordBackupRepositoryResult{}, nil
			},
			Ended: func(s *Session, cause error) {
				g.causes[name(s)] = cause
				during := g.at(name(s), "Ended")
				if name(s) == "before" {
					during = g.at("ours", "replacement")
				}
				g.call(name(s)+" Ended", during)
			},
		},
	})
	t.Cleanup(func() { stop(); g.Wait() })
	return g
}

// at is what makes the end come when the step of this connection is the one.
func (g *stage) at(name, step string) func() {
	if name == "ours" && step == g.step {
		return g.end
	}
	return nil
}

// ended checks that the context of a call the end came during has ended.
func (g *stage) ended(t *testing.T, ctx context.Context, name, step string) {
	if name == "ours" && step == g.step && ctx.Err() == nil {
		t.Errorf("the context of %s goes on", step)
	}
}

// connect dials as the agent of the host, over the transport, to the
// controller's own handling of a connection.
func (g *stage) connect(t *testing.T, name string) *peer {
	t.Helper()
	return dialPeer(t, g.over.script(t, func(p *peer) {
		if !g.begin() {
			p.close()
			return
		}
		defer g.serving.Done()
		g.serve(Peer{Name: testHost, Fingerprint: name}, onWrite{p.conn, g.at(name, "welcome")}, func(context.Context, Peer) (bool, error) {
			g.call(name+" approval", g.at(name, "approval"))
			return true, nil
		})
	}))
}

func helloOf(name, text string) string {
	return strings.Replace(text, `"menagerieVersion":"1.0.0"`, `"menagerieVersion":"`+name+`"`, 1)
}

// calls are the lines of one connection, without its name.
func calls(lines []string, name string) []string {
	var out []string
	for _, line := range lines {
		if call, ok := strings.CutPrefix(line, name+" "); ok {
			out = append(out, call)
		}
	}
	return out
}

// whole are calls that each returned before the next began.
func whole(names ...string) []string {
	var out []string
	for _, name := range names {
		out = append(out, name, name+" returned")
	}
	return out
}

// eachLasting runs a row over both transports, with calls that return as soon as
// the end came and with calls that last.
func eachLasting(t *testing.T, test func(t *testing.T, over transport, lasts time.Duration)) {
	for _, lasts := range []time.Duration{0, time.Second} {
		t.Run(fmt.Sprint("a call that lasts ", lasts), func(t *testing.T) {
			each(t, func(t *testing.T, over transport) { test(t, over, lasts) })
		})
	}
}

const (
	welcomed     = welcomeText
	shuttingDown = `{"type":"goodbye","reason":"shutting-down"}`
	removed      = `{"type":"goodbye","reason":"host-removed"}`
	replaced     = `{"type":"goodbye","reason":"replaced"}`
	differs      = `{"type":"goodbye","reason":"protocol-differs"}`
)

// TestTheEndAtEachStepOfTheController lets a stop, a removal and a replacement
// come during each step of the controller's side.
func TestTheEndAtEachStepOfTheController(t *testing.T) {
	t.Parallel()
	goodbyes := map[string]string{"a stop": shuttingDown, "a removal": removed, "a replacement": replaced}
	reasons := map[string]agentprotocol.Reason{"a stop": "shutting-down", "a removal": "host-removed", "a replacement": "replaced"}
	for _, row := range []struct {
		step string
		// calls are those of the connection, in order, each after the one before
		// returned.
		calls []string
		// reads is what its agent reads before the goodbye.
		reads []string
	}{
		{"hello", nil, nil},
		{"approval", []string{"approval"}, nil},
		{"version", []string{"approval", "version 2"}, nil},
		{"replacement", []string{"approval"}, nil},
		{"Starting", []string{"approval", "Starting", "Ended"}, nil},
		{"welcome", []string{"approval", "Starting", "Ended"}, []string{welcomed}},
		{"Started", []string{"approval", "Starting", "Started", "Ended"}, []string{welcomed}},
		{"Received", []string{"approval", "Starting", "Started", "Received", "Ended"}, []string{welcomed}},
		{"Answer", []string{"approval", "Starting", "Started", "Answer", "Ended"}, []string{welcomed}},
		{"Ended", []string{"approval", "Starting", "Started", "Ended"}, []string{welcomed}},
	} {
		for _, end := range []string{"a stop", "a removal", "a replacement"} {
			t.Run(end+" during "+row.step, func(t *testing.T) {
				eachLasting(t, func(t *testing.T, over transport, lasts time.Duration) {
					g := newStage(t, over, row.step, lasts)
					g.end = map[string]func(){
						"a stop":    g.stop,
						"a removal": func() { g.End(testHost, agentprotocol.HostRemoved) },
						"a replacement": func() {
							later := g.connect(t, "later")
							go func() {
								later.send(helloOf("later", ownHello))
								for later.read() != "" {
								}
								later.close()
							}()
							// Until everything waits.
							time.Sleep(time.Second)
						},
					}[end]
					before := []string{}
					if row.step == "replacement" {
						p := g.connect(t, "before")
						p.send(helloOf("before", ownHello))
						p.expect(welcomed)
						synctest.Wait() // Started returned.
						go func() { p.read(); p.close() }()
						before = whole("approval", "Starting", "Started", "Ended")
					}

					ours := g.connect(t, "ours")
					if row.step == "hello" {
						synctest.Wait()
						g.end()
					}
					hello := ownHello
					if row.step == "version" {
						hello = otherHello
					}
					ours.send(helloOf("ours", hello))
					want, reads, goodbye := row.calls, row.reads, goodbyes[end]
					// A connection that is not its host's session yet is not replaced:
					// it goes on, and replaces the other one.
					unreplaced := end == "a replacement" && slices.Contains([]string{"hello", "approval", "version"}, row.step)
					if unreplaced && row.step == "version" {
						goodbye = differs
					} else if unreplaced {
						want, reads, goodbye = []string{"approval", "Starting", "Started"}, []string{welcomed}, ""
					}
					for _, line := range reads {
						ours.expect(line)
					}
					switch row.step {
					case "Received", "Answer", "Ended":
						synctest.Wait() // Started returned, beside which Answer could run.
					}
					switch row.step {
					case "Received":
						ours.send(reportText)
					case "Answer":
						ours.send(requestText)
					case "Ended":
						ours.close()
					}
					if !unreplaced || row.step == "version" {
						switch row.step {
						case "hello":
							// The hello arrives with the end, so the goodbye can be told.
							if got := ours.read(); got != "" && got != goodbyes[end] {
								t.Errorf("the agent read %q", got)
							}
						case "Ended":
						default:
							ours.expect(goodbye)
							ours.expect("")
						}
						ours.close()
					}
					time.Sleep(5 * time.Second)
					synctest.Wait()

					lines := g.read()
					if got := calls(lines, "ours"); !slices.Equal(got, whole(want...)) {
						t.Errorf("the calls were %q, not %q", got, whole(want...))
					}
					if got := calls(lines, "before"); !slices.Equal(got, before) {
						t.Errorf("the calls of the session before were %q, not %q", got, before)
					}
					// The next session begins after the last call of this one.
					if end == "a replacement" && !unreplaced {
						if got := calls(lines, "later"); !slices.Equal(got, whole("approval", "Starting", "Started")) {
							t.Errorf("the calls of the replacement were %q", got)
						}
						if last := slices.Index(lines, "ours Ended returned"); slices.Index(lines, "later Starting") < last {
							t.Errorf("the replacement started too early: %q", lines)
						}
					}
					if len(want) > 0 && want[len(want)-1] == "Ended" && row.step != "Ended" {
						var cause *GoodbyeError
						if !errors.As(g.causes["ours"], &cause) || cause.Reason != reasons[end] {
							t.Errorf("Ended was told %v", g.causes["ours"])
						}
					}
					s, ok := g.Session(testHost)
					if ok != (end == "a replacement") {
						t.Errorf("the host is connected: %v", ok)
					}
					if ok {
						want := map[bool]string{true: "ours", false: "later"}[unreplaced && row.step != "version"]
						if got := s.Hello().Host.MenagerieVersion; got != want {
							t.Errorf("the host's session is %s, not %s", got, want)
						}
					}
				})
			})
		}
	}
}

// TestTheEndAtEachStepOfTheAgent lets a stop, a goodbye and a lost connection
// come during each step of the agent's side.
func TestTheEndAtEachStepOfTheAgent(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		step  string
		calls []string
	}{
		{"Hello", []string{"Hello"}},
		{"the answer to the hello", []string{"Hello"}},
		{"Starting", []string{"Hello", "Starting", "Ended"}},
		{"Started", []string{"Hello", "Starting", "Started", "Ended"}},
		{"Answer", []string{"Hello", "Starting", "Started", "Answer", "Ended"}},
		{"Ended", []string{"Hello", "Starting", "Started", "Ended"}},
	} {
		for _, end := range []string{"a stop", "a goodbye", "a lost connection"} {
			if row.step == "Hello" && end != "a stop" {
				continue // The agent has not sent anything yet that could be answered.
			}
			t.Run(end+" during "+row.step, func(t *testing.T) {
				eachLasting(t, func(t *testing.T, over transport, lasts time.Duration) {
					d := &diary{lasts: lasts}
					ctx, stop := context.WithCancel(context.Background())
					tell := make(chan func(*peer))
					endNow := map[string]func(){
						"a stop":            stop,
						"a goodbye":         func() { tell <- func(p *peer) { p.send(removed) } },
						"a lost connection": func() { tell <- (*peer).close },
					}[end]
					at := func(step string) func() {
						if step == row.step {
							return endNow
						}
						return nil
					}
					var cause error
					check := func(ctx context.Context, step string) {
						// What the connection brings takes a moment to arrive.
						if step == row.step && ctx.Err() == nil && (end == "a stop" || lasts > 0) {
							t.Errorf("the context of %s goes on", step)
						}
					}
					dial := over.script(t, func(p *peer) {
						defer p.close()
						if p.read() == "" {
							return
						}
						if row.step == "the answer to the hello" {
							switch end {
							case "a stop":
								stop() // And then the welcome arrives.
							case "a goodbye":
								p.send(removed)
								p.expect("")
								return
							default:
								return
							}
						}
						p.send(welcomeText)
						switch row.step {
						case "Answer":
							time.Sleep(time.Second) // Started returned.
							p.send(cancelText)
						case "Ended":
							time.Sleep(time.Second)
							p.close()
						}
						go p.read()
						select {
						case say := <-tell:
							say(p)
							<-ctx.Done()
						case <-ctx.Done():
						}
					})
					dials := 0
					done := make(chan struct{})
					go func() {
						defer close(done)
						Run(ctx, AgentOptions{
							Dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
								if dials++; dials > 1 {
									return nil, errors.New("only one session is watched")
								}
								return dial(ctx)
							},
							Hello: func() agentprotocol.Hello { d.call("Hello", at("Hello")); return testHello() },
							Handler: Handler{
								Starting: func(*Session) { d.call("Starting", at("Starting")) },
								Started: func(ctx context.Context, _ *Session) {
									d.call("Started", at("Started"))
									check(ctx, "Started")
								},
								Answer: func(ctx context.Context, _ *Session, _ agentprotocol.Params) (agentprotocol.Result, error) {
									d.call("Answer", at("Answer"))
									check(ctx, "Answer")
									return agentprotocol.CancelJobResult{}, nil
								},
								Ended: func(_ *Session, told error) {
									cause = told
									d.call("Ended", at("Ended"))
								},
							},
						})
						d.write("Run returned")
					}()
					time.Sleep(8 * time.Second)
					stop()
					<-done
					got := d.read()
					want := append(whole(row.calls...), "Run returned")
					if row.step == "Starting" && end != "a stop" {
						// The agent reads what ends the session once it is open, so
						// Started can have begun.
						got = slices.DeleteFunc(got, func(line string) bool { return strings.HasPrefix(line, "Started") })
					}
					if !slices.Equal(got, want) {
						t.Errorf("the calls were %q, not %q", got, want)
					}
					if row.step == "Ended" || !slices.Contains(row.calls, "Ended") {
						return
					}
					var goodbye *GoodbyeError
					if told := errors.As(cause, &goodbye); told != (end == "a goodbye") || errors.Is(cause, context.Canceled) != (end == "a stop") {
						t.Errorf("Ended was told %v", cause)
					}
				})
			})
		}
	}
}
