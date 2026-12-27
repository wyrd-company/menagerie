package agentsession

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	specifications "github.com/wyrd-company/menagerie/docs/specifications"
)

func TestASessionStarts(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		if _, ok := c.Session(testHost); ok || len(c.Hosts()) != 0 {
			t.Error("a host is connected before any dialed")
		}
		a := newAgent(t, over.dial(t, c.Controller, testHost), nil)
		c.expect(t, "started")
		a.expect(t, "started")
		s, ok := c.Session(testHost)
		if !ok || s != c.session(t) || s.Host() != testHost || !slices.Equal(c.Hosts(), []string{testHost}) {
			t.Errorf("connected hosts %q", c.Hosts())
		}
		want := testHello()
		if got := s.Hello(); got.ProcessID != want.ProcessID || got.Host.WorkspaceRoot != want.Host.WorkspaceRoot {
			t.Errorf("hello %+v", got)
		}
		if a.session(t).Hello().ProcessID != want.ProcessID {
			t.Error("the agent does not know its own hello")
		}
	})
}

// TestBothSidesCanAskInStarted has each side wait in Started for the other's
// answer.
func TestBothSidesCanAskInStarted(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		c.started = func(ctx context.Context, s *Session) {
			if _, err := Call(ctx, s, agentprotocol.CancelJob{JobID: jobA}); err != nil {
				t.Errorf("the controller's request: %v", err)
			}
			c.note("answered")
		}
		c.answer = func(context.Context, *Session, agentprotocol.Params) (agentprotocol.Result, error) {
			return agentprotocol.RecordBackupRepositoryResult{}, nil
		}
		a := newAgent(t, over.dial(t, c.Controller, testHost), func(a *agentRig) {
			a.started = func(ctx context.Context, s *Session) {
				if _, err := Call(ctx, s, agentprotocol.RecordBackupRepository{JobID: jobA, Workspace: "sample", WorkspaceID: jobA}); err != nil {
					t.Errorf("the agent's request: %v", err)
				}
				a.note("answered")
			}
			a.answer = func(context.Context, *Session, agentprotocol.Params) (agentprotocol.Result, error) {
				return agentprotocol.CancelJobResult{}, nil
			}
		})
		c.expect(t, "started", "answered")
		a.expect(t, "started", "answered")
	})
}

// examples are the schema's examples of one type of message.
func examples(t *testing.T, messageType string) []agentprotocol.Message {
	t.Helper()
	var schema struct {
		Examples []json.RawMessage `json:"examples"`
	}
	if err := json.Unmarshal(specifications.AgentProtocol, &schema); err != nil {
		t.Fatal(err)
	}
	var out []agentprotocol.Message
	for _, example := range schema.Examples {
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(example, &head); err != nil {
			t.Fatal(err)
		}
		if head.Type != messageType {
			continue
		}
		// As a line holds it, without the space the file has.
		var compact bytes.Buffer
		if err := json.Compact(&compact, example); err != nil {
			t.Fatal(err)
		}
		example = compact.Bytes()
		m, err := agentprotocol.Decode(agentprotocol.Agent, example)
		if err != nil {
			if m, err = agentprotocol.Decode(agentprotocol.Controller, example); err != nil {
				t.Fatal(err)
			}
		}
		out = append(out, m)
	}
	return out
}

// TestEveryRequestIsAnswered makes each request of the schema's examples from
// the side that makes it, and answers it with the example of its reply.
func TestEveryRequestIsAnswered(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		replies := map[string]agentprotocol.Result{}
		for _, m := range examples(t, "reply") {
			if r := m.(agentprotocol.Reply); r.Error == nil {
				replies[r.Method] = r.Result
			}
		}
		var asked agentprotocol.Params
		answer := func(_ context.Context, _ *Session, params agentprotocol.Params) (agentprotocol.Result, error) {
			asked = params
			return replies[params.Method()], nil
		}
		c := newRig(t)
		c.answer = answer
		a := newAgent(t, over.dial(t, c.Controller, testHost), func(a *agentRig) { a.answer = answer })
		fromAgent := map[string]bool{"record-backup-repository": true, "take-over": true}
		count := 0
		for _, m := range examples(t, "request") {
			params := m.(agentprotocol.Request).Params
			s := c.session(t)
			if fromAgent[params.Method()] {
				s = a.session(t)
			}
			reply, err := s.call(t.Context(), params)
			if err != nil {
				t.Errorf("%s: %v", params.Method(), err)
				continue
			}
			if !reflect.DeepEqual(asked, params) {
				t.Errorf("%s arrived as %+v, not %+v", params.Method(), asked, params)
			}
			if !reflect.DeepEqual(reply.Result, replies[params.Method()]) {
				t.Errorf("%s was answered %+v, not %+v", params.Method(), reply.Result, replies[params.Method()])
			}
			count++
		}
		if count < 12 {
			t.Errorf("made %d requests", count)
		}
	})
}

func TestCallsAreTyped(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		newAgent(t, over.dial(t, c.Controller, testHost), func(a *agentRig) {
			a.answer = func(_ context.Context, _ *Session, params agentprotocol.Params) (agentprotocol.Result, error) {
				switch p := params.(type) {
				case agentprotocol.JobEvents:
					return agentprotocol.JobEventsResult{LastEventID: p.After + 1}, nil
				case agentprotocol.CancelJob:
					return nil, fmt.Errorf("not now: %w", &agentprotocol.Error{Kind: "workspace-busy", Message: "it has a job", ActiveJobID: jobA})
				case agentprotocol.Policies:
					return nil, errors.New("the socket is gone")
				case agentprotocol.PairingToken:
					panic("a mistake")
				case agentprotocol.Assign:
					return agentprotocol.JobEventsResult{}, nil
				}
				return nil, nil
			}
		})
		s := c.session(t)
		result, err := Call(t.Context(), s, agentprotocol.JobEvents{JobID: jobA, After: 6})
		if err != nil || result.LastEventID != 7 {
			t.Errorf("%+v, %v", result, err)
		}
		_, err = Call(t.Context(), s, agentprotocol.CancelJob{JobID: jobA})
		var refused *agentprotocol.Error
		if !errors.As(err, &refused) || refused.Kind != "workspace-busy" || refused.ActiveJobID != jobA {
			t.Errorf("a refusal: %#v", err)
		}
		_, err = Call(t.Context(), s, agentprotocol.Policies{})
		if !errors.As(err, &refused) || refused.Kind != "internal-error" || refused.Message != "the socket is gone" {
			t.Errorf("a failure: %#v", err)
		}
		_, err = Call(t.Context(), s, agentprotocol.PairingToken{Workspace: "sample"})
		if !errors.As(err, &refused) || refused.Kind != "internal-error" {
			t.Errorf("a panic: %#v", err)
		}
		_, err = Call(t.Context(), s, agentprotocol.Assign{Revision: 1})
		if !errors.As(err, &refused) || refused.Kind != "internal-error" {
			t.Errorf("an answer that is no answer to it: %#v", err)
		}
		// None of them ended the session.
		c.expect(t, "started")
	})
}

// TestRepliesComeInAnyOrder holds the first of two requests until the second
// is answered.
func TestRepliesComeInAnyOrder(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		second := make(chan struct{})
		newAgent(t, over.dial(t, c.Controller, testHost), func(a *agentRig) {
			a.answer = func(ctx context.Context, _ *Session, params agentprotocol.Params) (agentprotocol.Result, error) {
				after := params.(agentprotocol.JobEvents).After
				if after == 1 {
					<-second
				}
				return agentprotocol.JobEventsResult{LastEventID: after}, nil
			}
		})
		s := c.session(t)
		first := make(chan int64)
		go func() {
			result, err := Call(t.Context(), s, agentprotocol.JobEvents{JobID: jobA, After: 1})
			if err != nil {
				t.Error(err)
			}
			first <- result.LastEventID
		}()
		synctest.Wait()
		result, err := Call(t.Context(), s, agentprotocol.JobEvents{JobID: jobA, After: 2})
		if err != nil || result.LastEventID != 2 {
			t.Errorf("%+v, %v", result, err)
		}
		close(second)
		if got := <-first; got != 1 {
			t.Errorf("the first request was answered %d", got)
		}
	})
}

// TestAnswerRunsBesideEachOtherCall holds each call open that Answer can run
// beside, Answer itself included, sends another request, and needs its reply
// before the call returns.
func TestAnswerRunsBesideEachOtherCall(t *testing.T) {
	t.Parallel()
	for _, held := range []string{"Started", "Received", "Answer"} {
		t.Run(held, func(t *testing.T) {
			each(t, func(t *testing.T, over transport) {
				c := newRig(t)
				release := make(chan struct{})
				defer close(release)
				var holds, returned atomic.Bool
				hold := func(call string) {
					if call == held && holds.CompareAndSwap(false, true) {
						<-release
						returned.Store(true)
					}
				}
				c.started = func(context.Context, *Session) { hold("Started") }
				c.received = func(context.Context, *Session, agentprotocol.Report) { hold("Received") }
				c.answer = func(context.Context, *Session, agentprotocol.Params) (agentprotocol.Result, error) {
					hold("Answer")
					return agentprotocol.RecordBackupRepositoryResult{}, nil
				}
				p := dialPeer(t, over.dial(t, c.Controller, testHost))
				p.send(helloText)
				p.expect(welcomeText)
				switch held {
				case "Received":
					// Let the session reach its report wait before testing the wakeup.
					synctest.Wait()
					p.send(reportText(1))
				case "Answer":
					p.send(requestText)
				}
				synctest.Wait()
				if !holds.Load() {
					t.Fatalf("%s is not held before the next request", held)
				}
				p.send(again(requestText))
				p.expect(`{"type":"reply","id":"` + idB + `","method":"record-backup-repository","result":{}}`)
				if returned.Load() {
					t.Errorf("%s returned before the reply", held)
				}
			})
		})
	}
}

// TestAReplyIsHandedOverAfterTheReportsBeforeIt has the other side report, answer and report
// again, and holds Received open at each. Whoever waits for the reply, Started too, has it once
// the reports before it were taken, the one that is being taken as it arrives included, and
// without waiting for the one after it.
func TestAReplyIsHandedOverAfterTheReportsBeforeIt(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ inStarted, waits bool }{
		"to a call":                             {},
		"to a call, as a report is being taken": {waits: true},
		"to Started":                            {inStarted: true},
	} {
		inStarted, waits := c.inStarted, c.waits
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, over transport) {
				c := newRig(t)
				release, called := make(chan struct{}), make(chan error, 1)
				call := func(ctx context.Context, s *Session) {
					_, err := Call(ctx, s, agentprotocol.CancelJob{JobID: jobA})
					c.note("reply")
					called <- err
				}
				open := make(chan *Session, 1)
				c.started = func(ctx context.Context, s *Session) {
					if open <- s; inStarted {
						call(ctx, s)
					}
				}
				c.received = func(context.Context, *Session, agentprotocol.Report) { <-release }
				p := dialPeer(t, over.dial(t, c.Controller, testHost))
				p.send(helloText)
				p.expect(welcomeText)
				if s := <-open; !inStarted {
					go call(t.Context(), s)
				}
				var request struct{ ID string }
				if err := json.Unmarshal([]byte(p.read()), &request); err != nil || request.ID == "" {
					t.Fatalf("the request is %+v, %v", request, err)
				}
				reply := `{"type":"reply","id":"` + request.ID + `","method":"cancel-job","result":{}}`
				after := [][]string{{"started"}, {"started", "event 1"}, {"started", "event 1", "event 2", "reply"}, {"started", "event 1", "event 2", "reply", "event 3"}}
				if waits {
					p.send(reportText(1))
					synctest.Wait()
					p.sendAtOnce(reply, reportText(2))
					after = [][]string{{"started"}, {"started", "event 1", "reply"}, {"started", "event 1", "reply", "event 2"}}
				} else {
					p.sendAtOnce(reportText(1), reportText(2), reply, reportText(3))
				}
				for i, want := range after {
					if i > 0 {
						select {
						case release <- struct{}{}:
						case <-time.After(time.Second):
							t.Fatalf("no report is being taken after %v", after[i-1])
						}
					}
					c.expect(t, want...)
				}
				if err := <-called; err != nil {
					t.Error(err)
				}
			})
		})
	}
}

// TestReceivedRunsBesideAnswer holds Answer open and sends a report, which
// Received has to take before the answer is given.
func TestReceivedRunsBesideAnswer(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		release := make(chan struct{})
		c.answer = func(context.Context, *Session, agentprotocol.Params) (agentprotocol.Result, error) {
			c.note("answer")
			<-release
			return agentprotocol.RecordBackupRepositoryResult{}, nil
		}
		p := dialPeer(t, over.dial(t, c.Controller, testHost))
		p.send(helloText)
		p.expect(welcomeText)
		c.expect(t, "started")
		p.send(requestText)
		c.expect(t, "started", "answer")
		p.send(reportText(1))
		c.expect(t, "started", "answer", "event 1")
		close(release)
		p.expect(`{"type":"reply","id":"` + jobA + `","method":"record-backup-repository","result":{}}`)
	})
}

// TestNothingIsSentUntilStartingReturned reads the bytes that each side sends,
// pings included, while its Starting takes longer than two pings are apart.
func TestNothingIsSentUntilStartingReturned(t *testing.T) {
	t.Parallel()
	const setup = 40 * time.Second // Less than a side may be silent.
	starting := Handler{Starting: func(*Session) { time.Sleep(setup) }}
	// first reads what arrives first, whatever it is.
	first := func(t *testing.T, p *peer, after time.Duration, want string) {
		t.Helper()
		began, got := time.Now(), make([]byte, 1024)
		n, err := p.lines.Read(got)
		if string(got[:n]) != want+"\n" || time.Since(began) != after {
			t.Errorf("read %q (%v) after %v, not %q after %v", got[:n], err, time.Since(began), want, after)
		}
		// Read on until everything else of the case is over.
		go p.read()
		time.Sleep(setup)
	}
	t.Run("the controller", func(t *testing.T) {
		each(t, func(t *testing.T, over transport) {
			c := newRig(t)
			c.opts.Handler = starting
			p := dialPeer(t, over.dial(t, c.Controller, testHost))
			// It is as silent while it waits for the hello.
			go func() { time.Sleep(setup); p.send(helloText) }()
			first(t, p, 2*setup, welcomeText)
		})
	})
	t.Run("the agent", func(t *testing.T) {
		each(t, func(t *testing.T, over transport) {
			ctx, stop := context.WithCancel(context.Background())
			dial := over.script(t, func(p *peer) {
				defer stop()
				p.read()
				p.send(welcomeText)
				// It says something only when it is asked, once Starting is over.
				timer := time.NewTimer(setup + time.Second)
				cancelPing := make(chan struct{})
				pingDone := make(chan struct{})
				go func() {
					defer close(pingDone)
					select {
					case <-timer.C:
						p.send(`{"type":"ping"}`)
					case <-cancelPing:
					}
				}()
				defer func() {
					close(cancelPing)
					timer.Stop()
					p.close()
					<-pingDone
				}()
				first(t, p, setup+time.Second, `{"type":"pong"}`)
			})
			Run(ctx, AgentOptions{Dial: dial, Hello: testHello, Handler: starting})
		})
	})
}

// TestAWrongLineEndsTheSession sends each side what the protocol does not
// have, after a session started.
func TestAWrongLineEndsTheSession(t *testing.T) {
	t.Parallel()
	reply := func(id, method string) string {
		return `{"type":"reply","id":"` + id + `","method":"` + method + `","result":{}}`
	}
	long := strings.Repeat("x", agentprotocol.MaxLine+1)
	for name, c := range map[string]struct {
		toController, toAgent string
		is                    error
	}{
		"an unknown member":              {`{"type":"ping","loud":true}`, `{"type":"ping","loud":true}`, nil},
		"an unknown type":                {`{"type":"greeting"}`, `{"type":"greeting"}`, nil},
		"an invalid value":               {`{"type":"job-event","jobId":"7","workspace":"sample","operation":"rebuild","event":{"id":1,"at":"2026-01-01T00:00:00Z","type":"log","data":{}}}`, `{"type":"request","id":"7","method":"policies","params":{}}`, nil},
		"a line over the limit":          {long, long, agentprotocol.ErrTooLarge},
		"no JSON":                        {`hello`, `welcome`, nil},
		"a message only this side sends": {welcomeText, `{"type":"job-event","jobId":"` + jobA + `","workspace":"sample","operation":"rebuild","event":{"id":1,"at":"2026-01-01T00:00:00Z","type":"log","data":{}}}`, nil},
		"a request only this side makes": {`{"type":"request","id":"` + jobA + `","method":"policies","params":{}}`, `{"type":"request","id":"` + jobA + `","method":"record-backup-repository","params":{"jobId":"` + jobA + `","workspace":"sample","repositoryId":"backups","url":"u"}}`, nil},
		"a reply to no request":          {reply(jobA, "cancel-job"), reply(jobA, "record-backup-repository"), nil},
		"the first message, once more":   {helloText, welcomeText, nil},
		"a request of an unknown method": {`{"type":"request","id":"` + jobA + `","method":"format-disk","params":{}}`, `{"type":"request","id":"` + jobA + `","method":"format-disk","params":{}}`, nil},
		"JSON that is cut short":         {`{"type":"ping"`, `{"type":"ping"`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ended := func(t *testing.T, s *side) {
				t.Helper()
				cause := s.cause(t)
				var invalid *agentprotocol.InvalidError
				if !errors.As(cause, &invalid) && (c.is == nil || !errors.Is(cause, c.is)) {
					t.Errorf("the session of %s ended with %v", s.name, cause)
				}
				s.expect(t, "started", "ended")
			}
			each(t, func(t *testing.T, over transport) {
				rig := newRig(t)
				p := dialPeer(t, over.dial(t, rig.Controller, testHost))
				p.send(helloText)
				p.expect(welcomeText)
				rig.expect(t, "started")
				p.send(c.toController)
				p.expect("")
				ended(t, &rig.side)
				if _, ok := rig.Session(testHost); ok {
					t.Error("the host is still connected")
				}

				played := make(chan struct{}, 1)
				a := newAgent(t, over.script(t, func(p *peer) {
					defer p.close()
					if p.read() == "" {
						return
					}
					p.send(welcomeText)
					time.Sleep(time.Second) // Started was called.
					p.send(c.toAgent)
					p.expect("")
					played <- struct{}{}
				}), nil)
				<-played
				a.stop()
				ended(t, &a.side)
			})
		})
	}
}

// TestNothingComesBeforeTheWelcome sends each side something else first.
func TestNothingComesBeforeTheWelcome(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		for _, first := range []string{`{"type":"ping"}`, `{"type":"hello"}`, `{"type":"hello","protocol":1}`, `{"type":"goodbye","reason":"replaced"}`} {
			p := dialPeer(t, over.dial(t, c.Controller, testHost))
			p.send(first)
			p.expect("")
		}
		c.expect(t)
		if len(c.differs) != 0 {
			t.Errorf("versions %v were refused", c.differs)
		}

		a := newAgent(t, over.script(t, func(p *peer) {
			defer p.close()
			p.read()
			p.send(`{"type":"ping"}`, welcomeText)
			p.expect("")
		}), nil)
		time.Sleep(time.Minute)
		a.expect(t)

		// A side that has not had the welcome sends nothing but its hello.
		said := make(chan string, 1)
		newAgent(t, over.script(t, func(p *peer) {
			defer p.close()
			line, _ := agentprotocol.ReadLine(p.lines)
			time.Sleep(40 * time.Second)
			go func() {
				if next, err := agentprotocol.ReadLine(p.lines); err == nil {
					line = append(line, next...)
				}
			}()
			synctest.Wait()
			select {
			case said <- string(line):
			default:
			}
		}), nil)
		if got := <-said; !strings.HasPrefix(got, `{"type":"hello"`) || strings.Contains(got, "ping") {
			t.Errorf("the agent sent %q before the welcome", got)
		}
	})
}

// TestAnotherVersionIsRefused sends a hello of another version with members
// this one lacks.
func TestAnotherVersionIsRefused(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		p := dialPeer(t, over.dial(t, c.Controller, testHost))
		p.send(`{"type":"hello","protocol":2,"cluster":{"members":[1]},"host":"of another form"}`)
		p.expect(`{"type":"goodbye","reason":"protocol-differs"}`)
		p.close()
		c.expect(t)
		if !slices.Equal(c.differs, []int{2}) {
			t.Errorf("versions %v were refused", c.differs)
		}

		a := newAgent(t, over.script(t, func(p *peer) {
			p.read()
			p.send(`{"type":"goodbye","reason":"protocol-differs"}`)
			p.expect("")
		}), nil)
		time.Sleep(10 * time.Second)
		a.expect(t)
		if got := a.logs(); len(got) != 1 || !strings.Contains(got[0], "protocol-differs") {
			t.Errorf("the agent logged %q", got)
		}
		if got, want := a.waits(), []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}; !slices.Equal(got, want) {
			t.Errorf("the agent waited %v", got)
		}
	})
}

// TestTheEndOfASessionLeavesARequestUnknown ends a session while a request
// waits, on both sides.
func TestTheEndOfASessionLeavesARequestUnknown(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		waits := func(ctx context.Context, _ *Session, _ agentprotocol.Params) (agentprotocol.Result, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		c.answer = waits
		a := newAgent(t, over.dial(t, c.Controller, testHost), func(a *agentRig) { a.answer = waits })
		errs := make(chan error, 2)
		cs, as := c.session(t), a.session(t)
		go func() {
			_, err := Call(t.Context(), cs, agentprotocol.CancelJob{JobID: jobA})
			errs <- err
		}()
		go func() {
			_, err := Call(t.Context(), as, agentprotocol.RecordBackupRepository{JobID: jobA, Workspace: "sample", WorkspaceID: jobA})
			errs <- err
		}()
		synctest.Wait()
		_ = a.connection().Close()
		for range 2 {
			if err := <-errs; !errors.Is(err, ErrEnded) {
				t.Errorf("the request ended with %v", err)
			}
		}
		if _, err := Call(t.Context(), cs, agentprotocol.CancelJob{JobID: jobA}); !errors.Is(err, ErrEnded) {
			t.Errorf("a request after the end: %v", err)
		}
		if err := as.Send(t.Context(), event(1)); !errors.Is(err, ErrEnded) {
			t.Errorf("a report after the end: %v", err)
		}
	})
}

// replyTo is a valid reply to the request on a line, as method.
func replyTo(t *testing.T, line, method, result string) string {
	t.Helper()
	var request struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(line), &request); err != nil {
		t.Errorf("no request: %q", line)
	}
	return `{"type":"reply","id":"` + request.ID + `","method":"` + method + `","result":` + result + `}`
}

// TestAReplyHasItsRequestsMethod answers a waiting request with its ID and the
// valid reply of another method, on both sides.
func TestAReplyHasItsRequestsMethod(t *testing.T) {
	t.Parallel()
	refused := func(t *testing.T, s *side, asked error) {
		t.Helper()
		var invalid *agentprotocol.InvalidError
		if err := s.cause(t); !errors.As(err, &invalid) || invalid.Path != "/id" {
			t.Errorf("the session of %s ended with %v", s.name, err)
		}
		if !errors.Is(asked, ErrEnded) {
			t.Errorf("the request of %s ended with %v", s.name, asked)
		}
	}
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		p := dialPeer(t, over.dial(t, c.Controller, testHost))
		p.send(helloText)
		p.expect(welcomeText)
		go func() { p.send(replyTo(t, p.read(), "check-backup-repository", `{}`)) }()
		_, err := c.session(t).call(t.Context(), agentprotocol.CancelJob{JobID: jobA})
		refused(t, &c.side, err)

		a := newAgent(t, over.script(t, func(p *peer) {
			defer p.close()
			p.read()
			p.send(welcomeText)
			p.send(replyTo(t, p.read(), "take-over", `{"workspaces":[],"nameTaken":[],"kept":[]}`))
			p.read()
		}), nil)
		_, err = a.session(t).call(t.Context(), agentprotocol.RecordBackupRepository{JobID: jobA, Workspace: "sample", WorkspaceID: jobA})
		a.stop()
		refused(t, &a.side, err)
	})
}

// TestAReplyBeforeTheEndCounts has a reply and the end of the session come
// together, before the one who asked looks. The request has its answer, not an
// unknown outcome. It plays the writer and the reader itself, because over a
// connection the two seldom come so close.
func TestAReplyBeforeTheEndCounts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for range 500 {
			_, conn := net.Pipe()
			s := newSession(newLife(t.Context(), nil, nil), agentprotocol.Controller, testHost, conn, Handler{}, nil)
			s.open = true
			go func() {
				synctest.Wait() // The request waits for the writer.
				s.mu.Lock()
				var id string
				for id = range s.waiting {
				}
				s.mu.Unlock()
				<-s.lines
				if err := s.deliver(agentprotocol.Reply{ID: id, Method: "cancel-job", Result: agentprotocol.CancelJobResult{}}); err != nil {
					t.Error(err)
				}
				s.end(io.EOF)
			}()
			if _, err := s.call(t.Context(), agentprotocol.CancelJob{JobID: jobA}); err != nil {
				t.Fatalf("the request ended with %v", err)
			}
		}
	})
}

// TestARequestCanBeGivenUp ends a request's own context. Its late reply does
// not end the session.
func TestARequestCanBeGivenUp(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		newAgent(t, over.dial(t, c.Controller, testHost), func(a *agentRig) {
			a.answer = func(context.Context, *Session, agentprotocol.Params) (agentprotocol.Result, error) {
				time.Sleep(10 * time.Second)
				return agentprotocol.CancelJobResult{}, nil
			}
		})
		s := c.session(t)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := Call(ctx, s, agentprotocol.CancelJob{JobID: jobA}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the request ended with %v", err)
		}
		time.Sleep(20 * time.Second)
		if _, err := Call(t.Context(), s, agentprotocol.CancelJob{JobID: jobA}); err != nil {
			t.Errorf("the next request: %v", err)
		}
		c.expect(t, "started")
	})
}

// kept is a request that can be kept back, and what became of it.
type kept struct {
	asked atomic.Int32
	err   error
}

// kept makes a request of the agent, whose arrival its answer counts, and has says decide
// whether it is sent.
func (s *Session) kept(ctx context.Context, says func() error) (k *kept, done chan struct{}) {
	k, done = &kept{}, make(chan struct{})
	go func() {
		defer close(done)
		_, k.err = CallIf(ctx, s, agentprotocol.CancelJob{JobID: jobA}, func() error { k.asked.Add(1); return says() })
	}()
	return k, done
}

// notSent checks that a request was kept back by an end, and that nobody was asked.
func (k *kept) notSent(t *testing.T, because error) {
	t.Helper()
	if !errors.Is(k.err, ErrNotSent) || errors.Is(k.err, ErrEnded) || !strings.HasSuffix(k.err.Error(), because.Error()) {
		t.Errorf("the request ended with %v, not because of %v", k.err, because)
	}
	if n := k.asked.Load(); n != 0 {
		t.Errorf("it was decided %d times", n)
	}
}

func counts(arrived *atomic.Int32) func(*agentRig) {
	return func(a *agentRig) {
		a.answer = func(context.Context, *Session, agentprotocol.Params) (agentprotocol.Result, error) {
			arrived.Add(1)
			return agentprotocol.CancelJobResult{}, nil
		}
	}
}

// TestARequestIsWrittenOnceItsSenderSaysSo has the sender look at what the other side
// got, and say yes, or no. The session goes on after both.
func TestARequestIsWrittenOnceItsSenderSaysSo(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		var arrived atomic.Int32
		newAgent(t, over.dial(t, c.Controller, testHost), counts(&arrived))
		s := c.session(t)
		for want, says := range []error{errors.New("no"), nil} {
			k, done := s.kept(t.Context(), func() error {
				// Whatever was written has arrived by then.
				time.Sleep(time.Second)
				if n := arrived.Load(); n != 0 {
					t.Error("the request is there before its sender has decided")
				}
				return says
			})
			<-done
			synctest.Wait()
			if k.err != says || k.asked.Load() != 1 || int(arrived.Load()) != want {
				t.Errorf("the sender says %v: the request ended with %v, was decided %d times and arrived %d times", says, k.err, k.asked.Load(), arrived.Load())
			}
		}
		if _, err := Call(t.Context(), s, agentprotocol.CancelJob{JobID: jobA}); err != nil {
			t.Errorf("the next request: %v", err)
		}
		c.expect(t, "started")
	})
}

// TestARequestIsNotSentAfterTheEnd ends a session before a request that can be kept back
// is made, and while it waits for a line before it.
func TestARequestIsNotSentAfterTheEnd(t *testing.T) {
	t.Parallel()
	removed := &GoodbyeError{agentprotocol.HostRemoved}
	yes := func() error { return nil }
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		p := dialPeer(t, over.dial(t, c.Controller, testHost))
		p.send(helloText)
		p.read()
		s := c.session(t)
		// The other side reads nothing, so the writer waits with this.
		go func() {
			_, _ = Call(t.Context(), s, agentprotocol.AnswerJob{JobID: jobA, AnswerID: idB, Session: longText(8 << 20), Submission: json.RawMessage(`{}`)})
		}()
		synctest.Wait()
		ctx, stop := context.WithCancel(t.Context())
		givenUp, up := s.kept(ctx, yes)
		interrupted, ended := s.kept(t.Context(), yes)
		synctest.Wait()
		stop()
		<-up
		givenUp.notSent(t, context.Canceled)
		c.End(testHost, agentprotocol.HostRemoved)
		<-ended
		interrupted.notSent(t, removed)
		late, done := s.kept(t.Context(), yes)
		<-done
		late.notSent(t, removed)
		// The writer can have the line by the end.
		out := outgoing{ctx: t.Context(), sends: func() error { late.asked.Add(1); return nil }, decided: make(chan error, 1)}
		if s.accepts(out) {
			t.Error("a session that has ended accepts a line")
		}
		late.err = <-out.decided
		late.notSent(t, removed)
	})
}

// TestARequestIsNotSentForACallerWhoHasGivenUp makes requests in an open session whose
// writer waits for a line, with a context that has ended before.
func TestARequestIsNotSentForACallerWhoHasGivenUp(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		var arrived atomic.Int32
		newAgent(t, over.dial(t, c.Controller, testHost), counts(&arrived))
		s := c.session(t)
		ctx, stop := context.WithCancel(t.Context())
		stop()
		for range 64 {
			synctest.Wait()
			k, done := s.kept(ctx, func() error { return nil })
			<-done
			k.notSent(t, context.Canceled)
		}
		synctest.Wait()
		if n := arrived.Load(); n != 0 {
			t.Errorf("%d requests arrived", n)
		}
		if _, err := Call(t.Context(), s, agentprotocol.CancelJob{JobID: jobA}); err != nil {
			t.Errorf("the next request: %v", err)
		}
		c.expect(t, "started")
	})
}

// TestARequestThatMayHaveArrivedIsUnknown ends the call's context, and then the session,
// after the sender has said yes and before the first byte. The request can arrive all the same, beside the goodbye, but
// no reply comes.
func TestARequestThatMayHaveArrivedIsUnknown(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		newAgent(t, over.dial(t, c.Controller, testHost), func(a *agentRig) {
			a.answer = func(ctx context.Context, _ *Session, _ agentprotocol.Params) (agentprotocol.Result, error) {
				<-ctx.Done()
				time.Sleep(time.Minute)
				return nil, ctx.Err()
			}
		})
		s := c.session(t)
		ctx, stop := context.WithCancel(t.Context())
		givenUp, up := s.kept(ctx, func() error { stop(); return nil })
		<-up
		if givenUp.err != context.Canceled || givenUp.asked.Load() != 1 {
			t.Errorf("the request that was given up ended with %v, decided %d times", givenUp.err, givenUp.asked.Load())
		}
		k, done := s.kept(t.Context(), func() error { c.End(testHost, agentprotocol.HostRemoved); return nil })
		<-done
		if !errors.Is(k.err, ErrEnded) || errors.Is(k.err, ErrNotSent) || k.asked.Load() != 1 {
			t.Errorf("the request ended with %v, decided %d times", k.err, k.asked.Load())
		}
	})
}

// TestTheEndAndADecisionAtOnce ends sessions as a request that can be kept back is made.
// What arrived was decided, and what was not sent never arrives.
func TestTheEndAndADecisionAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := newRig(t)
		var arrived atomic.Int32
		newAgent(t, c.Pipe(testHost), counts(&arrived))
		kinds := map[string]int{}
		for range 300 {
			for len(c.Hosts()) == 0 {
				time.Sleep(time.Second)
			}
			s, before := c.session(t), arrived.Load()
			ends := make(chan struct{})
			go func() { defer close(ends); c.End(testHost, agentprotocol.HostRemoved) }()
			k, done := s.kept(t.Context(), func() error { return nil })
			<-done
			<-ends
			synctest.Wait()
			switch came := arrived.Load() - before; {
			case k.err == nil && k.asked.Load() == 1 && came == 1:
				kinds["answered"]++
			case errors.Is(k.err, ErrNotSent) && k.asked.Load() == 0 && came == 0:
				kinds["not sent"]++
			case errors.Is(k.err, ErrEnded) && !errors.Is(k.err, ErrNotSent) && k.asked.Load() == 1 && came <= 1:
				kinds["unknown"]++
			default:
				t.Fatalf("the request ended with %v, was decided %d times and arrived %d times", k.err, k.asked.Load(), came)
			}
		}
		t.Log(kinds)
	})
}

// TestAMessageThatDoesNotFitIsNotSent makes each kind of message one that is
// larger than a line can be. Its sender learns it and the session goes on.
func TestAMessageThatDoesNotFitIsNotSent(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		long := longText(agentprotocol.MaxLine)
		a := newAgent(t, over.dial(t, c.Controller, testHost), func(a *agentRig) {
			a.answer = func(_ context.Context, _ *Session, params agentprotocol.Params) (agentprotocol.Result, error) {
				return agentprotocol.AnswerJobResult{Reply: json.RawMessage(`{"batch":` + string(long) + `}`)}, nil
			}
		})
		s := c.session(t)
		answer := agentprotocol.AnswerJob{JobID: jobA, AnswerID: idB, Session: long}
		if _, err := Call(t.Context(), s, answer); !errors.Is(err, agentprotocol.ErrTooLarge) {
			t.Errorf("a request: %v", err)
		}
		if _, err := CallIf(t.Context(), s, answer, func() error { t.Error("it is decided"); return nil }); !errors.Is(err, agentprotocol.ErrTooLarge) {
			t.Errorf("a request that can be kept back: %v", err)
		}
		report := event(1)
		report.Event.Data = long
		if err := a.session(t).Send(t.Context(), report); !errors.Is(err, agentprotocol.ErrTooLarge) {
			t.Errorf("a report: %v", err)
		}
		answer.Session = json.RawMessage(`{}`)
		var refused *agentprotocol.Error
		if _, err := Call(t.Context(), s, answer); !errors.As(err, &refused) || refused.Kind != "internal-error" {
			t.Errorf("a reply: %v", err)
		}
		c.expect(t, "started")
		a.expect(t, "started")
	})
}

// TestASideThatWritesStillReads has the controller write a long message to an
// agent that reads nothing, and the agent send pings and a report meanwhile. A
// reader that waited for its writer would leave both sides waiting for ever.
func TestASideThatWritesStillReads(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		p := dialPeer(t, over.dial(t, c.Controller, testHost))
		p.send(helloText)
		p.expect(welcomeText)
		s := c.session(t)
		go func() {
			_, _ = Call(t.Context(), s, agentprotocol.AnswerJob{JobID: jobA, AnswerID: idB, Session: longText(8 << 20)})
		}()
		synctest.Wait()
		line, err := agentprotocol.Encode(agentprotocol.Agent, event(1))
		if err != nil {
			t.Fatal(err)
		}
		p.send(`{"type":"ping"}`, `{"type":"ping"}`, `{"type":"ping"}`, strings.TrimSpace(string(line)))
		c.expect(t, "started", "event 1")
	})
}

// TestAPingIsAnswered checks both that a side answers a ping and that it sends
// its own every 15 seconds.
func TestAPingIsAnswered(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		p := dialPeer(t, over.dial(t, c.Controller, testHost))
		p.send(helloText)
		p.expect(welcomeText)
		began := time.Now()
		p.send(`{"type":"ping"}`)
		line, err := agentprotocol.ReadLine(p.lines)
		if err != nil || string(line) != `{"type":"pong"}` || time.Since(began) != 0 {
			t.Errorf("a ping is answered with %q (%v) after %v", line, err, time.Since(began))
		}
		for i := range 2 {
			line, err = agentprotocol.ReadLine(p.lines)
			if want := time.Duration(i+1) * designPing; err != nil || string(line) != `{"type":"ping"}` || time.Since(began) != want {
				t.Errorf("after %v the side sent %q (%v)", time.Since(began), line, err)
			}
		}
	})
}

// repeatedChange is a request that changes something, and its first answer.
type repeatedChange struct {
	params agentprotocol.Params
	result agentprotocol.Result
}

var testAssignment = agentprotocol.Assignment{Workspace: "sample", WorkspaceID: strings.Repeat("5", 32), Role: agentprotocol.RoleActive}

var repeatedChanges = []repeatedChange{
	{agentprotocol.StartJob{JobID: jobA, Operation: "start", Assignment: testAssignment, Parameters: agentprotocol.NoParameters{}}, agentprotocol.StartJobResult{JobID: jobA}},
	{agentprotocol.AnswerJob{JobID: jobA, AnswerID: idB, Session: json.RawMessage(`{}`), Submission: json.RawMessage(`{}`)}, agentprotocol.AnswerJobResult{Reply: json.RawMessage(`{"complete":true}`)}},
	{agentprotocol.CancelJob{JobID: jobA}, agentprotocol.CancelJobResult{}},
	{agentprotocol.Assign{Revision: 12, Assignments: []agentprotocol.Assignment{testAssignment}}, agentprotocol.AssignResult{Revision: 12}},
	{agentprotocol.RecordBackupRepository{JobID: jobA, Workspace: "sample", WorkspaceID: jobA, URL: "https://example.org/b.git"}, agentprotocol.RecordBackupRepositoryResult{}},
	{agentprotocol.TakeOver{OfferID: idB, PolicySettings: json.RawMessage(`{}`)}, agentprotocol.TakeOverResult{Workspaces: []string{"sample"}}},
}

// TestEveryRequestIsRepeatedOrNamed checks that the repetition test leaves out
// only requests that change nothing, and pairing-token by name.
func TestEveryRequestIsRepeatedOrNamed(t *testing.T) {
	t.Parallel()
	known := map[string]string{
		"job-events": "reads", "policies": "reads", "credentials": "reads", "read-template-address": "reads", "check-template": "reads", "check-backup-repository": "reads", "plan-move": "reads",
		"pairing-token": "the exception, in TestAPairingTokenIsNotRepeated",
	}
	for _, change := range repeatedChanges {
		known[change.params.Method()] = "repeated"
	}
	for _, m := range examples(t, "request") {
		if method := m.(agentprotocol.Request).Params.Method(); known[method] == "" {
			t.Errorf("no test says what a repeated %s does", method)
		}
	}
}

// TestARequestSentTwiceHasOneEffect sends each request that changes something
// twice in one session, and once more in the next one after its answer was
// lost. The receiver keeps what the protocol says it does: what the change is
// for, and its first answer. The session has to bring each repetition to it
// with the same name, and its answer back as the first one was.
func TestARequestSentTwiceHasOneEffect(t *testing.T) {
	t.Parallel()
	for _, change := range repeatedChanges {
		t.Run(change.params.Method(), func(t *testing.T) {
			each(t, func(t *testing.T, over transport) {
				effects, arrivals := 0, 0
				lose := false
				var lost *tap
				answers := map[string]agentprotocol.Result{}
				answer := func(_ context.Context, _ *Session, params agentprotocol.Params) (agentprotocol.Result, error) {
					arrivals++
					key := changeKey(params)
					if _, ok := answers[key]; !ok {
						effects++
						answers[key] = change.result
					}
					if lose {
						_ = lost.Close()
					}
					return answers[key], nil
				}
				c := newRig(t)
				c.answer = answer
				a := newAgent(t, over.dial(t, c.Controller, testHost), func(a *agentRig) { a.answer = answer })
				sender := func() *Session {
					switch change.params.(type) {
					case agentprotocol.RecordBackupRepository, agentprotocol.TakeOver:
						return a.session(t)
					}
					return c.session(t)
				}
				first, err := sender().call(t.Context(), change.params)
				if err != nil {
					t.Fatal(err)
				}
				again, err := sender().call(t.Context(), change.params)
				if err != nil {
					t.Fatal(err)
				}
				lost, lose = a.connection(), true
				if _, err := sender().call(t.Context(), change.params); !errors.Is(err, ErrEnded) {
					t.Errorf("the lost answer gave %v", err)
				}
				lose = false
				time.Sleep(time.Second)
				next, err := sender().call(t.Context(), change.params)
				if err != nil {
					t.Fatal(err)
				}
				if effects != 1 || arrivals != 4 {
					t.Errorf("%d effects of %d arrivals", effects, arrivals)
				}
				if !reflect.DeepEqual(first.Result, again.Result) || !reflect.DeepEqual(first.Result, next.Result) {
					t.Errorf("answered %+v, %+v and %+v", first.Result, again.Result, next.Result)
				}
				if first.ID == again.ID || first.ID == next.ID {
					t.Error("two requests have one ID")
				}
			})
		})
	}
}

// TestAPairingTokenIsNotRepeated asks for two tokens and gets two, and loses
// the reply of a third request, which nothing sends again.
func TestAPairingTokenIsNotRepeated(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		minted := 0
		var lost *tap
		a := newAgent(t, over.dial(t, c.Controller, testHost), func(a *agentRig) {
			a.answer = func(context.Context, *Session, agentprotocol.Params) (agentprotocol.Result, error) {
				minted++
				if lost != nil {
					_ = lost.Close()
				}
				return agentprotocol.PairingTokenResult{Token: fmt.Sprint("token ", minted), ExpiresAt: time.Now()}, nil
			}
		})
		ask := agentprotocol.PairingToken{Workspace: "sample"}
		for _, want := range []string{"token 1", "token 2"} {
			if got, err := Call(t.Context(), c.session(t), ask); err != nil || got.Token != want {
				t.Errorf("got %q (%v), not %q", got.Token, err, want)
			}
		}
		lost = a.connection()
		if _, err := Call(t.Context(), c.session(t), ask); !errors.Is(err, ErrEnded) {
			t.Errorf("the lost reply gave %v", err)
		}
		time.Sleep(time.Hour)
		c.expect(t, "started", "ended", "started")
		if minted != 3 {
			t.Errorf("%d tokens were minted for 3 requests", minted)
		}
	})
}

// changeKey names what a request changes, as the protocol does.
func changeKey(params agentprotocol.Params) string {
	switch p := params.(type) {
	case agentprotocol.StartJob:
		return p.JobID
	case agentprotocol.AnswerJob:
		return p.AnswerID
	case agentprotocol.CancelJob:
		return p.JobID
	case agentprotocol.Assign:
		return fmt.Sprint(p.Revision)
	case agentprotocol.RecordBackupRepository:
		return p.JobID
	case agentprotocol.TakeOver:
		return p.OfferID
	}
	panic("no change: " + params.Method())
}
