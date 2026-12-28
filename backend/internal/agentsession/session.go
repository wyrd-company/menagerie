// ---
// relationships:
//   implements: [agent-protocol, controller-and-agents]
// ---

package agentsession

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// ErrEnded means that the session is over. A request it interrupted has an
// unknown outcome: the other side may have done it. Its sender may send it
// again in the next session, with two exceptions. A StartJob is sent again only
// to the same process of the agent, which Session.Hello names. A PairingToken is
// never sent again: the manager's request fails as host-offline.
var ErrEnded = errors.New("the session ended")

// ErrNotSent means that nothing of a request made with CallIf was sent, because the
// session or the context of the call ended first. The other side never hears of it.
var ErrNotSent = errors.New("the request was not sent")

// ErrNotStarted means that the session is not open yet, so it carries nothing.
var ErrNotStarted = errors.New("the session has not started")

// GoodbyeError is the end of a session the controller ended with a goodbye.
type GoodbyeError struct{ Reason agentprotocol.Reason }

func (e *GoodbyeError) Error() string {
	return "the controller ended the session: " + string(e.Reason)
}

// Handler is what a side does with a session. The package documentation says in
// which order its functions are called. Each but Answer can be nil, which does
// nothing.
type Handler struct {
	// Starting sets up what the other functions need for this session.
	Starting func(s *Session)
	// Started begins this side's part: what it asks for and reports first.
	Started func(ctx context.Context, s *Session)
	// Received takes a report. Reports that wait for it are lost when the
	// session ends. Only an agent sends reports.
	Received func(ctx context.Context, s *Session, report agentprotocol.Report)
	// Answer answers a request. An *agentprotocol.Error is answered as it is,
	// and any other error as an internal-error with its text.
	Answer func(ctx context.Context, s *Session, params agentprotocol.Params) (agentprotocol.Result, error)
	// Ended takes down what Starting set up. cause is what ended the session.
	Ended func(s *Session, cause error)
}

// Session is one session, seen from one of its sides.
type Session struct {
	*life
	side    agentprotocol.Side
	host    string
	key     string
	link    *link
	handler Handler
	logf    func(format string, args ...any)
	// hello is set before Starting.
	hello agentprotocol.Hello

	// lines go to the writer, one at a time, in the order they are taken.
	lines chan outgoing
	// pong asks the writer for a pong. The reader never waits for the writer:
	// two sides that both write a long message would wait for each other.
	pong chan struct{}
	// arrived says that something was added to inbox.
	arrived chan struct{}
	// finished is closed when every call of the handler has returned.
	finished chan struct{}

	mu sync.Mutex
	// open says that the session carries requests and reports.
	open bool
	// waiting are the requests this side made that have no reply, by ID.
	waiting map[string]pending
	// inbox are the reports that the handler has not had, in the order they came, and between
	// them the replies that came after one of them. It is not bounded, because the reader
	// never waits: the controller keeps every job event in memory anyway. handing says that
	// the handler has one.
	inbox   []arrival
	handing bool
	// answers counts the requests being answered. None is added once done.
	answers sync.WaitGroup
	done    bool
}

// arrival is a report for the handler, or hands a reply to who waits for it.
type arrival struct {
	report agentprotocol.Report
	hands  func()
}

type pending struct {
	method string
	reply  chan agentprotocol.Reply
}

// outgoing is a line for the writer. sends, when it is not nil, says at last whether
// the line is written, unless ctx, which is the call's, has ended by then. decided gets
// what came of that.
type outgoing struct {
	line    []byte
	ctx     context.Context
	sends   func() error
	decided chan error
}

// newSession returns the session of a connection. Its caller makes the steps
// before Starting and then calls run, whatever came of them.
func newSession(l *life, side agentprotocol.Side, host string, conn io.ReadWriteCloser, handler Handler, logf func(string, ...any)) *Session {
	s := &Session{
		life: l, side: side, host: host, link: newLink(conn), handler: handler, logf: logf,
		lines: make(chan outgoing), pong: make(chan struct{}, 1), arrived: make(chan struct{}, 1),
		finished: make(chan struct{}), waiting: map[string]pending{},
	}
	context.AfterFunc(s.ctx, s.hangUp)
	return s
}

// goesOn takes a step whose error ends the session, and says whether the session
// goes on.
func (s *Session) goesOn(at step, do func() error) bool {
	err := s.take(at, do)
	if err != nil {
		s.end(err)
	}
	return err == nil
}

// hangUp closes the connection of a session that ended. With a goodbye to tell,
// the agent closes it when it has read that, or the time for it passes.
func (s *Session) hangUp() {
	if s.goodbye() == nil {
		s.link.close()
		return
	}
	time.AfterFunc(goodbyeLimit, s.link.close)
}

// Host is the agent's name, on the controller's side.
func (s *Session) Host() string { return s.host }

// Key is the fingerprint of the key with which the agent dialed, on the controller's side,
// and "" for the agent in the controller's own process, which has none. A host can get
// another key while a call of this session is still under way.
func (s *Session) Key() string { return s.key }

// Over says that the end of the session has come, also while a call of it is under way.
func (s *Session) Over() bool { return s.ctx.Err() != nil }

// Hello is the agent's first message.
func (s *Session) Hello() agentprotocol.Hello { return s.hello }

// Send hands a report to the connection, after those sent before. It waits
// while the other side is slow. A report that is no valid message, or larger
// than one can be (agentprotocol.ErrTooLarge), is an error and leaves the
// session as it is. A nil error does not say that the report arrived. Its other
// errors are those of Call.
func (s *Session) Send(ctx context.Context, report agentprotocol.Report) error {
	if err := s.carries(); err != nil {
		return err
	}
	line, err := agentprotocol.Encode(s.side, report)
	if err != nil {
		return err
	}
	return s.put(ctx, outgoing{line: line})
}

// Call makes a request and waits for its reply. A refusal is an
// *agentprotocol.Error. A request that is no valid message, or larger than one
// can be (agentprotocol.ErrTooLarge), is an error and leaves the session as it
// is, and so is one from inside Starting (ErrNotStarted). When the session
// ends first the error is ErrEnded, and when ctx does, its own. The outcome is
// then unknown, and ErrEnded says which requests may be sent again.
func Call[R agentprotocol.Result](ctx context.Context, s *Session, params agentprotocol.ParamsFor[R]) (R, error) {
	reply, err := s.call(ctx, params)
	return resultOf[R](reply, err)
}

// CallIf is Call for a request whose sender has to know when nothing of it was sent.
// The session calls sends once, right before it writes the request, and only when
// neither it nor ctx has ended by then. An error of sends keeps the request back and is CallIf's. When
// the session or ctx ends before that, sends is not called and the error is ErrNotSent.
// An error of the message itself also comes before that. After sends returned nil the
// request may have arrived, and everything is as with Call: ErrEnded leaves the outcome
// unknown, and so does the error of ctx.
//
// The session writes nothing else until sends returned, so sends must not wait: not for
// this session, and for no one who does. It is called with no lock of the session held,
// on another goroutine than CallIf's.
func CallIf[R agentprotocol.Result](ctx context.Context, s *Session, params agentprotocol.ParamsFor[R], sends func() error) (R, error) {
	reply, err := s.callIf(ctx, params, sends)
	return resultOf[R](reply, err)
}

func resultOf[R agentprotocol.Result](reply agentprotocol.Reply, err error) (R, error) {
	var none R
	if err != nil {
		return none, err
	}
	if reply.Error != nil {
		return none, reply.Error
	}
	return reply.Result.(R), nil
}

func (s *Session) call(ctx context.Context, params agentprotocol.Params) (agentprotocol.Reply, error) {
	return s.callIf(ctx, params, nil)
}

func (s *Session) callIf(ctx context.Context, params agentprotocol.Params, sends func() error) (agentprotocol.Reply, error) {
	if err := s.carries(); err != nil {
		if sends != nil && errors.Is(err, ErrEnded) {
			err = notSent(s.cause())
		}
		return agentprotocol.Reply{}, err
	}
	request := agentprotocol.Request{ID: agentprotocol.NewID(), Params: params}
	line, err := agentprotocol.Encode(s.side, request)
	if err != nil {
		return agentprotocol.Reply{}, err
	}
	reply := make(chan agentprotocol.Reply, 1)
	s.mu.Lock()
	s.waiting[request.ID] = pending{params.Method(), reply}
	s.mu.Unlock()
	if err := s.put(ctx, outgoing{line, ctx, sends, make(chan error, 1)}); err != nil {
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

// carries says why the session carries nothing, and nil when it does.
func (s *Session) carries() error {
	switch {
	case s.isOpen():
		return nil
	case s.ctx.Err() != nil:
		return s.over()
	default:
		return ErrNotStarted
	}
}

// put gives the writer a line. When the line can be kept back it waits until the writer
// has decided that, which it does at once.
func (s *Session) put(ctx context.Context, out outgoing) error {
	select {
	case s.lines <- out:
		if out.sends == nil {
			return nil
		}
		return <-out.decided
	case <-ctx.Done():
		if out.sends == nil {
			return ctx.Err()
		}
		return notSent(ctx.Err())
	case <-s.ctx.Done():
		if out.sends == nil {
			return s.over()
		}
		return notSent(s.cause())
	}
}

func notSent(cause error) error { return fmt.Errorf("%w: %w", ErrNotSent, cause) }

// accepts decides whether a line that can be kept back is written. Only the writer
// writes, and it does so next, so nothing comes between this and the line.
func (s *Session) accepts(out outgoing) bool {
	var err error
	switch {
	case s.ctx.Err() != nil:
		err = notSent(s.cause())
	case out.ctx.Err() != nil:
		// The writer can take a line of a caller who has given up.
		err = notSent(out.ctx.Err())
	default:
		err = out.sends()
	}
	out.decided <- err
	return err == nil
}

func (s *Session) over() error { return fmt.Errorf("%w: %w", ErrEnded, s.cause()) }

// goodbye is the line that tells the agent why the session ended, nil when
// nothing does.
func (s *Session) goodbye() []byte {
	var told *GoodbyeError
	if s.side != agentprotocol.Controller || !errors.As(s.cause(), &told) {
		return nil
	}
	line, _ := agentprotocol.Encode(s.side, agentprotocol.Goodbye{Reason: told.Reason})
	return line
}

// isOpen says that requests and reports can be sent.
func (s *Session) isOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open && s.ctx.Err() == nil
}

// run takes the steps from Starting on, and returns when the connection closed
// and every call of the handler returned. The controller's side gives the
// welcome. connected is logged when the session is open.
func (s *Session) run(welcome []byte, connected string) {
	var loops sync.WaitGroup
	defer loops.Wait()
	defer close(s.finished)
	setUp := s.goesOn(stepStarting, func() error {
		if s.handler.Starting != nil {
			s.handler.Starting(s)
		}
		return nil
	})
	if s.side == agentprotocol.Controller {
		s.goesOn(stepWelcome, func() error { return s.link.write(welcome) })
	}
	s.goesOn(stepOpen, func() error {
		s.mu.Lock()
		s.open = true
		s.mu.Unlock()
		s.logf("menagerie: %s", connected)
		return nil
	})
	// Of a session that has ended they only tell the goodbye.
	loops.Go(s.read)
	loops.Go(s.write)
	// Started waits for replies, and those for the reports before them.
	var started sync.WaitGroup
	begun := make(chan struct{})
	begins := sync.OnceFunc(func() { close(begun) })
	started.Go(func() {
		defer begins()
		s.goesOn(stepStarted, func() error {
			begins()
			if s.handler.Started != nil {
				s.handler.Started(s.ctx, s)
			}
			return nil
		})
	})
	<-begun
	for report := s.next(); report != nil; report = s.next() {
		s.goesOn(stepReceived, func() error {
			if s.handler.Received != nil {
				s.handler.Received(s.ctx, s, report)
			}
			return nil
		})
	}
	started.Wait()
	s.mu.Lock()
	s.done = true
	s.mu.Unlock()
	s.answers.Wait()
	if setUp {
		s.last(func() {
			if s.handler.Ended != nil {
				s.handler.Ended(s, s.cause())
			}
		})
	}
}

// next waits for a report, and hands over the replies that come before it. Whoever calls it
// is done with the last one. It returns nil when the session ended.
func (s *Session) next() agentprotocol.Report {
	for s.ctx.Err() == nil {
		s.mu.Lock()
		s.handing = false
		for len(s.inbox) > 0 && !s.handing {
			next := s.inbox[0]
			s.inbox[0] = arrival{}
			s.inbox = s.inbox[1:]
			if next.report != nil {
				s.handing = true
				s.mu.Unlock()
				return next.report
			}
			next.hands()
		}
		s.mu.Unlock()
		select {
		case <-s.arrived:
		case <-s.ctx.Done():
		}
	}
	return nil
}

// read takes the other side's messages until the session ends, and then reads
// on until the connection closes.
func (s *Session) read() {
	defer s.link.close()
	for s.ctx.Err() == nil {
		line, err := s.link.readLine()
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
		s.arrives(arrival{report: m})
		s.mu.Unlock()
	default:
		return &agentprotocol.InvalidError{Path: "/type", Problem: "a first message in a running session"}
	}
	return nil
}

// arrives puts something behind what came before it. s.mu is held.
func (s *Session) arrives(a arrival) {
	s.inbox = append(s.inbox, a)
	select {
	case s.arrived <- struct{}{}:
	default:
	}
}

// deliver gives a reply to the request it answers, once the handler has had every report that
// came before it: whoever waits for the reply can rely on what those said.
func (s *Session) deliver(reply agentprotocol.Reply) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	request, ok := s.waiting[reply.ID]
	delete(s.waiting, reply.ID)
	if !ok || request.method != reply.Method {
		return &agentprotocol.InvalidError{Path: "/id", Problem: "a reply to no request"}
	}
	// It has room for the one reply.
	hands := func() { request.reply <- reply }
	if len(s.inbox) == 0 && !s.handing {
		hands()
		return nil
	}
	s.arrives(arrival{hands: hands})
	return nil
}

// answer has the handler answer a request, beside whatever else it does.
func (s *Session) answer(request agentprotocol.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	s.answers.Go(func() {
		s.goesOn(stepAnswer, func() error {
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
			_ = s.put(s.ctx, outgoing{line: line})
			return nil
		})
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
		case out := <-s.lines:
			if out.sends != nil && !s.accepts(out) {
				continue
			}
			line = out.line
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
