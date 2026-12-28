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
//   - A replacement: another connection of the host came to that step. It ends the
//     one that came to it before, so the last to come there stays.
//   - A goodbye, on the agent's side. A stop, a removal and a replacement on the
//     controller's side reach the agent as one.
//   - A lost connection: it closed, broke the protocol or was silent for 45
//     seconds. A side notices this, and a goodbye, while it waits for the other
//     side: for the channel at key, for the hello or its answer, and from the
//     moment the session is open.
//   - A step that failed: Dial or Approved returned an error, the key is not
//     approved, or the welcome cannot be written.
//
// # The steps of a session
//
// A connection and its session take these steps in this order. Each begins only
// if the end has not come, which is decided once, as the step begins. The end can
// come right after that, so a step can be under way when it comes. Then no later
// step begins, and the table says what still happens.
//
//	Step         Side        What it does                 When the end comes during it
//	dial         agent       Dial                         Dial returns. The connection closes.
//	key          controller  Approved, after SSH proved   Approved returns. The connection closes.
//	                         the key, then waits for the
//	                         agent's channel. A pipe has
//	                         none.
//	hello        agent       Hello, then waits for the    Hello returns. The connection closes.
//	                         controller's answer
//	hello        controller  waits for the agent's hello  The connection closes. An agent whose
//	                                                      hello just arrived can get the goodbye.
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
//	open         both        begins to carry requests     The session is not shown and carries
//	                         and to read                  nothing. Then Ended is called.
//	Started      both        makes the first requests     Started returns, then Ended is called.
//	                         and reports
//	Received     controller  takes one report, beside     Received returns, then Ended is called.
//	                         Started
//	Answer       both        answers one request, beside  Answer returns, then Ended is called.
//	                         Started and Received
//	Ended        both        takes down what Starting     Ended returns. It is the one step that an
//	                         set up                       end does not keep from beginning.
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
//     after Starting returned, so also while Started runs.
//   - What the other side sent is handled in the order it came: a reply is given to whoever
//     waits for it once Received has returned from each report that came before it, also to
//     Started. So what a side reports before it answers is known where the answer is acted
//     on. Received has to be quick therefore, and it cannot wait for a reply: that one can be
//     behind the next report. A reply that is still behind a report as the session ends is
//     lost, as one that never came.
//   - Two sessions of one host never overlap: Starting of the next is called
//     after Ended of the one before returned.
//   - A connection that does not come as far as the replacement leaves the
//     running session of its host as it is.
//   - Controller.Wait and Run return after the last call has.
//
// # A request that can be kept back
//
// ErrEnded leaves open whether a request arrived. CallIf is for a sender that has to
// know when it did not. It takes a function that the session calls where it accepts the
// line. These hold:
//
//   - The function is called at most once, by the session's writer, after that has found
//     that neither the session nor the context of the call has ended.
//   - Until it returned nil nothing of the request is written, and after an error
//     nothing ever is. CallIf returns that error.
//   - When the session or the context of the call ends before that point, the function
//     is not called and never will be. The error is ErrNotSent.
//   - After it returned nil the request may have arrived, even if the end comes before
//     the first byte. A reply counts. ErrEnded leaves the outcome unknown, and so does
//     the error of the call's context when that ends after this point.
//   - The session writes nothing between the function and the line. So the function
//     must not wait. It is called with no lock of the session held, so it can take
//     its caller's, as long as nobody holds those while waiting for the session.
//
// # Who reaches the port
//
// Anyone who reaches the agents' port can open connections and offer keys. Until its key is
// approved, a connection is a stranger's. There are at most 64 of them at a time, and the
// next one closes the one that came first, so connections that say nothing keep no agent out.
// A stranger that says nothing is closed after 45 seconds.
//
// An agent whose session another connection of its host replaced waits before it dials again
// as after a dial that failed: one second, and twice as long each time, up to a minute. Two
// agents with one key therefore do not keep ending each other's session.
//
// # Requests whose reply is lost
//
// The session sends nothing again by itself. ErrEnded says that the outcome of a
// request is unknown, and its documentation says what its sender may send again.
package agentsession
