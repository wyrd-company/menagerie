// ---
// relationships:
//   implements: [agent-protocol, controller-and-agents]
// ---

// Package agentsession runs the sessions between the controller and its
// agents: over SSH, which an agent on another host dials, and over a pipe in
// memory, which the agent in the controller's own process uses. Both carry the
// same lines and run the same code.
//
// A Controller has at most one session for each host. Run keeps an agent's
// session, and dials again when it ends. Each side gives a Handler what
// arrives, sends reports with Session.Send and makes requests with Call.
package agentsession

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// ErrEnded means that the session is over. A request it interrupted has an
// unknown outcome: the other side may have done it. Its sender may send it
// again in the next session, a StartJob only to the same process of the agent,
// which Session.Hello names.
var ErrEnded = errors.New("the session ended")

// GoodbyeError is the end of a session the controller ended with a goodbye.
type GoodbyeError struct{ Reason agentprotocol.Reason }

func (e *GoodbyeError) Error() string {
	return "the controller ended the session: " + string(e.Reason)
}

// Handler is what a side does with a session. The context of a call ends with
// the session, and a call must return soon after: the next session of the same
// host starts when every call of this one has returned.
type Handler struct {
	// Started is called first. Nil does nothing.
	Started func(ctx context.Context, s *Session)
	// Received is called with each report, in the order they were sent, one at
	// a time, after Started returned. It can make requests. Reports that wait
	// for it are lost when the session ends. Nil ignores them. Only an agent
	// sends reports.
	Received func(ctx context.Context, s *Session, report agentprotocol.Report)
	// Answer is called with each request, at any time after the session
	// began, and concurrently. An *agentprotocol.Error is answered as it is,
	// and any other error as an internal-error with its text.
	Answer func(ctx context.Context, s *Session, params agentprotocol.Params) (agentprotocol.Result, error)
	// Ended is called last, once for each session that started, with what ended
	// it. Nil does nothing.
	Ended func(s *Session, cause error)
}

// Session is one running session, seen from one of its sides.
type Session struct {
	side    agentprotocol.Side
	host    string
	hello   agentprotocol.Hello
	link    *link
	handler Handler
	logf    func(format string, args ...any)

	// ctx ends with the session. Its cause is what ended it.
	ctx    context.Context
	cancel context.CancelCauseFunc
	// lines go to the writer, one at a time, in the order they are taken.
	lines chan []byte
	// pong asks the writer for a pong. The reader never waits for the writer:
	// two sides that both write a long message would wait for each other.
	pong chan struct{}
	// arrived says that reports were added.
	arrived chan struct{}
	// finished is closed when every call of the handler has returned.
	finished chan struct{}

	mu    sync.Mutex
	open  bool
	ended bool
	// waiting are the requests this side made that have no reply, by ID.
	waiting map[string]pending
	// reports are those the handler has not had. They are not bounded, because
	// the reader never waits: the controller keeps every job event in memory
	// anyway.
	reports []agentprotocol.Report
	answers sync.WaitGroup
}

type pending struct {
	method string
	reply  chan agentprotocol.Reply
}

func newSession(side agentprotocol.Side, host string, hello agentprotocol.Hello, l *link, handler Handler, logf func(string, ...any)) *Session {
	s := &Session{
		side: side, host: host, hello: hello, link: l, handler: handler, logf: logf,
		lines: make(chan []byte), pong: make(chan struct{}, 1), arrived: make(chan struct{}, 1),
		finished: make(chan struct{}), waiting: map[string]pending{},
	}
	s.ctx, s.cancel = context.WithCancelCause(context.Background())
	return s
}

// Host is the agent's name, on the controller's side.
func (s *Session) Host() string { return s.host }

// Hello is the agent's first message.
func (s *Session) Hello() agentprotocol.Hello { return s.hello }

// Send hands a report to the connection, after those sent before. It waits
// while the other side is slow. A report that is no valid message, or larger
// than one can be (agentprotocol.ErrTooLarge), is an error and leaves the
// session as it is. A nil error does not say that the report arrived.
func (s *Session) Send(ctx context.Context, report agentprotocol.Report) error {
	line, err := agentprotocol.Encode(s.side, report)
	if err != nil {
		return err
	}
	return s.put(ctx, line)
}

// Call makes a request and waits for its reply. A refusal is an
// *agentprotocol.Error. A request that is no valid message, or larger than one
// can be (agentprotocol.ErrTooLarge), is an error and leaves the session as it
// is. When the session ends first the error is ErrEnded, and when ctx does,
// its own; the outcome is then unknown.
func Call[R agentprotocol.Result](ctx context.Context, s *Session, params agentprotocol.ParamsFor[R]) (R, error) {
	var none R
	reply, err := s.call(ctx, params)
	if err != nil {
		return none, err
	}
	if reply.Error != nil {
		return none, reply.Error
	}
	return reply.Result.(R), nil
}

func (s *Session) call(ctx context.Context, params agentprotocol.Params) (agentprotocol.Reply, error) {
	request := agentprotocol.Request{ID: agentprotocol.NewID(), Params: params}
	line, err := agentprotocol.Encode(s.side, request)
	if err != nil {
		return agentprotocol.Reply{}, err
	}
	reply := make(chan agentprotocol.Reply, 1)
	s.mu.Lock()
	s.waiting[request.ID] = pending{params.Method(), reply}
	s.mu.Unlock()
	if err := s.put(ctx, line); err != nil {
		s.mu.Lock()
		delete(s.waiting, request.ID)
		s.mu.Unlock()
		return agentprotocol.Reply{}, err
	}
	select {
	case r := <-reply:
		return r, nil
	case <-ctx.Done():
		// The request stays in waiting, so that its late reply is known.
		return agentprotocol.Reply{}, ctx.Err()
	case <-s.ctx.Done():
	}
	select {
	case r := <-reply:
		return r, nil
	default:
		return agentprotocol.Reply{}, s.over()
	}
}

// put gives the writer a line.
func (s *Session) put(ctx context.Context, line []byte) error {
	select {
	case s.lines <- line:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return s.over()
	}
}

func (s *Session) over() error { return fmt.Errorf("%w: %w", ErrEnded, context.Cause(s.ctx)) }

// end ends the session once. On the controller's side a GoodbyeError is told
// to the agent, which then closes the connection; otherwise it closes now.
func (s *Session) end(cause error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.ended, s.open = true, false
	s.cancel(cause)
	if s.goodbye() == nil {
		s.link.close()
		return
	}
	time.AfterFunc(goodbyeLimit, s.link.close)
}

// goodbye is the line that tells the agent why the session ended, nil when
// nothing does.
func (s *Session) goodbye() []byte {
	var cause *GoodbyeError
	if s.side != agentprotocol.Controller || !errors.As(context.Cause(s.ctx), &cause) {
		return nil
	}
	line, _ := agentprotocol.Encode(s.side, agentprotocol.Goodbye{Reason: cause.Reason})
	return line
}

// isOpen says that requests and reports can be sent.
func (s *Session) isOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open
}

// run writes the welcome, when there is one, and runs the session to its end:
// until its connection closed and every call of the handler returned.
func (s *Session) run(welcome []byte) {
	var loops sync.WaitGroup
	defer loops.Wait()
	defer close(s.finished)
	if welcome != nil && s.ctx.Err() == nil {
		if err := s.link.write(welcome); err != nil {
			s.end(err)
		}
	}
	// Before anything is read: a session that starts calls Started, and one
	// that does not calls nothing.
	s.mu.Lock()
	s.open = !s.ended
	starts := s.open
	s.mu.Unlock()
	loops.Go(s.read)
	loops.Go(s.write)
	if !starts {
		return
	}
	if s.handler.Started != nil {
		s.handler.Started(s.ctx, s)
	}
	for report := s.next(); report != nil; report = s.next() {
		if s.handler.Received != nil {
			s.handler.Received(s.ctx, s, report)
		}
	}
	s.answers.Wait()
	if s.handler.Ended != nil {
		s.handler.Ended(s, context.Cause(s.ctx))
	}
}

// next waits for a report. It returns nil when the session ended.
func (s *Session) next() agentprotocol.Report {
	for {
		s.mu.Lock()
		if s.ended {
			s.mu.Unlock()
			return nil
		}
		if len(s.reports) > 0 {
			report := s.reports[0]
			s.reports[0] = nil
			s.reports = s.reports[1:]
			s.mu.Unlock()
			return report
		}
		s.mu.Unlock()
		select {
		case <-s.arrived:
		case <-s.ctx.Done():
		}
	}
}

// read takes the other side's messages until the session ends, and then reads
// on until the connection closes.
func (s *Session) read() {
	defer s.link.close()
	for s.ctx.Err() == nil {
		line, err := s.link.read()
		if err == nil {
			err = s.receive(line)
		}
		if err != nil {
			s.end(err)
		}
	}
	s.link.drain()
}

func (s *Session) receive(line []byte) error {
	message, err := agentprotocol.Decode(s.side.Peer(), line)
	if err != nil {
		return err
	}
	switch m := message.(type) {
	case agentprotocol.Ping:
		select {
		case s.pong <- struct{}{}:
		default:
		}
	case agentprotocol.Pong:
	case agentprotocol.Goodbye:
		return &GoodbyeError{m.Reason}
	case agentprotocol.Reply:
		return s.deliver(m)
	case agentprotocol.Request:
		s.answer(m)
	case agentprotocol.Report:
		s.mu.Lock()
		s.reports = append(s.reports, m)
		s.mu.Unlock()
		select {
		case s.arrived <- struct{}{}:
		default:
		}
	default:
		return &agentprotocol.InvalidError{Path: "/type", Problem: "a first message in a running session"}
	}
	return nil
}

// deliver gives a reply to the request it answers.
func (s *Session) deliver(reply agentprotocol.Reply) error {
	s.mu.Lock()
	request, ok := s.waiting[reply.ID]
	delete(s.waiting, reply.ID)
	s.mu.Unlock()
	if !ok || request.method != reply.Method {
		return &agentprotocol.InvalidError{Path: "/id", Problem: "a reply to no request"}
	}
	request.reply <- reply
	return nil
}

// answer has the handler answer a request, beside whatever else it does.
func (s *Session) answer(request agentprotocol.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.answers.Go(func() {
		reply := agentprotocol.Reply{ID: request.ID, Method: request.Params.Method()}
		result, err := s.ask(request.Params)
		if err != nil {
			reply.Error = refusal(err)
		} else {
			reply.Result = result
		}
		line, err := agentprotocol.Encode(s.side, reply)
		if err != nil {
			s.logf("menagerie: the answer to %s cannot be sent: %v", reply.Method, err)
			reply.Result, reply.Error = nil, refusal(fmt.Errorf("the answer cannot be sent: %w", err))
			line, _ = agentprotocol.Encode(s.side, reply)
		}
		_ = s.put(s.ctx, line)
	})
}

// ask calls the handler. A panic fails the one request, as it does in the
// workspace API's own handlers.
func (s *Session) ask(params agentprotocol.Params) (result agentprotocol.Result, err error) {
	defer func() {
		if p := recover(); p != nil {
			s.logf("menagerie: answering %s panicked: %v\n%s", params.Method(), p, debug.Stack())
			result, err = nil, errors.New("answering the request panicked")
		}
	}()
	return s.handler.Answer(s.ctx, s, params)
}

func refusal(err error) *agentprotocol.Error {
	var refused *agentprotocol.Error
	if errors.As(err, &refused) {
		return refused
	}
	return &agentprotocol.Error{Kind: "internal-error", Message: err.Error()}
}

// write sends this side's lines, pings and pongs until the session ends, and
// then the goodbye when there is one.
func (s *Session) write() {
	ping, _ := agentprotocol.Encode(s.side, agentprotocol.Ping{})
	pong, _ := agentprotocol.Encode(s.side, agentprotocol.Pong{})
	pings := time.NewTicker(pingEvery)
	defer pings.Stop()
	for {
		var line []byte
		select {
		case line = <-s.lines:
		case <-s.pong:
			line = pong
		case <-pings.C:
			line = ping
		case <-s.ctx.Done():
			if goodbye := s.goodbye(); goodbye != nil {
				_ = s.link.write(goodbye)
			}
			return
		}
		if err := s.link.write(line); err != nil {
			s.end(err)
		}
	}
}
