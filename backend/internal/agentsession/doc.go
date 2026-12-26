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
//
// # The end of a session
//
// A session has one end, and nothing takes it back. It is the first of these to
// come:
//
//   - A stop: the context of the Controller or of Run ended.
//   - A removal: Controller.End was called for the host.
//   - A replacement: a later connection of the host was approved. It ends only a
//     session that is its host's already. Of two connections that are not yet,
//     the one approved last stays.
//   - A goodbye, on the agent's side. A stop, a removal and a replacement on the
//     controller's side reach the agent as one.
//   - A connection that closed, broke the protocol or was silent for 45 seconds.
//     A side notices it, and a goodbye, while it waits for the hello or its
//     answer, and from the moment the session is open.
//
// # The steps of a session
//
// A session takes these steps in this order. Each begins only if the end has not
// come, which is decided once, as the step begins. The end can come right after
// that, so a step can be under way when it comes. Then no later step begins, and
// the table says what still happens.
//
//	Step         Side        What it does                 When the end comes during it
//	key          controller  Approved, after SSH proved   Approved returns. The connection closes.
//	                         the key. No session yet, so
//	                         a removal shows at approval.
//	hello        controller  waits for the agent's hello  The connection closes. An agent whose
//	                                                      hello just arrived can get the goodbye.
//	hello        agent       Hello, then waits for the    Hello returns. The connection closes.
//	                         controller's answer
//	approval     controller  Approved, again              Approved returns, and its answer does not
//	                                                      count.
//	version      controller  ProtocolDiffers, for another ProtocolDiffers returns. It is the last
//	                         version of the protocol      step of such a connection in any case.
//	replacement  controller  ends the host's session      The wait goes on until that session's
//	                         before and waits for its     last call returned. Nothing is called for
//	                         last call                    this one.
//	Starting     both        sets this session up         Starting returns, then Ended is called.
//	welcome      controller  tells the agent              The agent can get it, and the goodbye
//	                                                      after it. Then Ended is called.
//	open         both        shows the session and
//	                         begins to read
//	Started      both        makes the first requests     Started returns, then Ended is called.
//	                         and reports
//	running      both        Received and Answer          Those under way return, then Ended is
//	                                                      called.
//	Ended        both        takes down what Starting     Ended returns.
//	                         set up
//
// So Ended is called exactly once when Starting was, as the last call of the
// session, whatever ended it and when. When Starting was not called, neither is
// any other function of the Handler.
//
// The context of each call ends with the session, so a call under way learns of
// the end at once. The session is over from then on: Controller.Session and
// Controller.Hosts do not show it, and Call and Send fail with ErrEnded. A call
// has to return soon after its context ended, because the host's next session
// waits for it.
//
// # What a Handler can rely on
//
//   - Nothing else of the session happens until Starting returned: no other call
//     is made, nothing the other side sent is handled, and Controller.Session and
//     Controller.Hosts do not show the session. State the other calls use is set
//     up there. It cannot make requests or send reports, which fail with
//     ErrNotStarted. It has to be quick, because the other side hears nothing
//     until it returned.
//   - Started can make requests and send reports.
//   - Answer is called at most once for each request, from the moment the session
//     is open, so also while Started runs, and beside itself and every other call
//     but Ended. Two sides can therefore wait for each other's replies in Started.
//     A request that arrives with the end is dropped.
//   - Received is called with one report at a time, in the order they were sent,
//     after Started returned.
//   - Two sessions of one host never overlap: Starting of the next is called
//     after Ended of the one before returned.
//   - A connection that does not come as far as the replacement leaves the
//     running session of its host as it is.
//   - Controller.Wait and Run return after the last call has.
//
// # Requests whose reply is lost
//
// The session sends nothing again by itself. ErrEnded says that the outcome of a
// request is unknown, and its documentation says what its sender may send again.
package agentsession
