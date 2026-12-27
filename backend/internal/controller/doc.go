// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
//   references: workspace-api
// ---

// Package controller is the controller's side of the sessions with its agents:
// what the workspace API asks of a host, and the jobs of every host.
//
// # The states of a job
//
// A job runs on an agent. The controller has a copy of its events, which is all
// it knows of the job: the API, the browsers' streams and the alerts read the
// copy. A job is known by its ID, and at the controller it is in one of these
// states:
//
//   - gone: the controller does not know it, not yet or not any more.
//   - chosen: Start has made its command for the session that was open then, and nothing
//     of it was sent. Or the agent refused it because its assignment was out of date, and
//     it is for the session that this came on. No agent has the job.
//   - sent: that session has accepted its command, which it writes next, so the agent
//     may have the job. No event of it has come.
//   - told: an agent named it as running, and no event of it has come. A hello
//     names the jobs of the agent's process, and a refusal the job that keeps the
//     workspace busy.
//   - told-ended: a hello named it as ended, and no event of it has come.
//   - shown: its first event has come.
//   - cancelling: shown, and the agent was asked to cancel it. Neither its answer
//     nor the end of the job has come.
//   - cancelled: shown, and the agent said that it ended the job as it was asked
//     to. The rest of its events has not come.
//   - unanswered: it has ended as a cancelled job does, before the agent said what
//     came of cancelling it. An interview can end so by itself.
//   - ended: its result has come, or none can come any more.
//
// Only Start makes a job chosen, in the same step that puts it in the controller's
// list: whatever finds it there finds it chosen. The session itself has it sent, right
// before the first write of its command (agentsession.CallIf). Only an agent makes one told. From shown on it makes no
// difference where a job came from. The API shows a job from shown
// on, and in unanswered and ended it shows one that has ended.
//
// # What happens to a job
//
// Someone can wait for a job to go on: in chosen and sent who started it, in told and
// told-ended who was refused because of it, and in cancelling, cancelled and
// unanswered who cancelled it. The table says what they get, and what a manager
// gets who asks something of the job. It also says what becomes of the name that a
// create reserved, whether policies that the job was to apply stay queued, whether
// the policies queued for the workspace are tried, and which alert is due. Each row
// is decided in Controller.take, and nothing of it anywhere else.
//
// What tells chosen from sent is what is known when the agent goes. Of a job that was
// chosen it is known that no agent has it. So it ends with its session, however soon the
// same process or another one is back, as if the host had been away when it was asked for: nobody hears of it but who waits, its name is
// free, and policies that it was to apply stay queued. An agent that was sent the
// command may have begun, so only that job has failed as agent-restarted. An agent that
// says that the assignment was out of date has not begun, now or when the command was
// sent before: it would have answered as it did then. So the job is chosen again. Its
// command is made anew once what the agent has reported is in the data. One that is out of
// date still is sent once more, because another job can have ended meanwhile. The third
// refusal is one that is shown, as any other: the two databases do not agree then.
//
// A try belongs to an open session, as each command does. Without one the policies stay
// queued, and the next session tries them when it opens.
//
//	What happens                   In          Then        Who waits gets  The name  Its policies  The queue  Alert
//	is asked for                   gone        chosen      -               kept      -             -          -
//	is asked for, host away        gone        gone        offline         kept      stay          -          -
//	cannot be prepared             gone        gone        the error       kept      -             -          -
//	cannot be carried              chosen      gone        the refusal     released  done          -          -
//	is sent                        chosen      sent        -               kept      -             -          -
//	refused                        sent        gone        the refusal     released  done          -          -
//	refused for now                sent        gone        -               released  stay          -          -
//	outdated                       sent        chosen      -               kept      -             -          -
//	started                        sent        sent        -               kept      -             -          -
//	started                        shown       shown       -               kept      -             -          -
//	started                        cancelling  cancelling  -               kept      -             -          -
//	started                        cancelled   cancelled   -               kept      -             -          -
//	started                        unanswered  unanswered  -               kept      -             -          -
//	started                        ended       ended       -               kept      -             -          -
//	cut                            chosen      gone        offline         released  stay          -          -
//	cut                            sent        sent        -               kept      -             -          -
//	cut                            told        told        -               kept      -             -          -
//	cut                            told-ended  told-ended  -               kept      -             -          -
//	cut                            shown       shown       -               kept      -             -          -
//	cut                            cancelling  cancelling  -               kept      -             -          -
//	cut                            cancelled   cancelled   -               kept      -             -          -
//	cut                            unanswered  unanswered  -               kept      -             -          -
//	cut                            ended       ended       -               kept      -             -          -
//	returns with it                sent        sent        -               kept      -             tried      -
//	returns with it                told        told        -               kept      -             tried      -
//	returns with it                shown       shown       -               kept      -             tried      -
//	returns with it                cancelling  cancelling  -               kept      -             tried      -
//	returns with it                cancelled   cancelled   -               kept      -             tried      -
//	returns with its end           sent        sent        -               kept      -             tried      -
//	returns with its end           told        told-ended  -               kept      -             tried      -
//	returns with its end           told-ended  told-ended  -               kept      -             tried      -
//	returns with its end           shown       shown       -               kept      -             tried      -
//	returns with its end           cancelling  cancelling  -               kept      -             tried      -
//	returns with its end           cancelled   cancelled   -               kept      -             tried      -
//	returns with its end           unanswered  unanswered  -               kept      -             tried      -
//	returns with its end           ended       ended       -               kept      -             tried      -
//	returns without it             sent        sent        -               kept      -             tried      -
//	restarts                       chosen      gone        offline         released  stay          tried      -
//	restarts                       sent        ended       the failed job  kept      done          tried      failed
//	restarts                       told        ended       the job's ID    kept      -             tried      failed
//	restarts                       told-ended  gone        no ID           kept      -             tried      -
//	restarts                       shown       ended       -               kept      -             tried      failed
//	restarts                       cancelling  ended       not waiting     kept      -             tried      failed
//	restarts                       cancelled   ended       done            released  -             tried      -
//	restarts                       unanswered  ended       not waiting     kept      -             tried      -
//	restarts                       ended       ended       -               kept      -             tried      -
//	its first event                gone        shown       -               kept      -             -          -
//	its first event                sent        shown       the job         kept      done          -          -
//	its first event                told        shown       the job's ID    kept      -             -          -
//	its first event                told-ended  shown       the job's ID    kept      -             -          -
//	its next event                 shown       shown       -               kept      -             -          -
//	its next event                 cancelling  cancelling  -               kept      -             -          -
//	its next event                 cancelled   cancelled   -               kept      -             -          -
//	its end                        shown       ended       -               released  -             tried      -
//	its end                        cancelling  unanswered  -               released  -             tried      -
//	its end                        cancelled   ended       done            released  -             tried      -
//	its success                    shown       ended       -               released  -             tried      -
//	its success                    cancelling  ended       not waiting     released  -             tried      -
//	its success                    cancelled   ended       not waiting     released  -             tried      -
//	its failure                    shown       ended       -               released  -             tried      failed
//	its failure                    cancelling  ended       not waiting     released  -             tried      failed
//	its failure                    cancelled   ended       not waiting     released  -             tried      failed
//	another event                  gone        gone        -               kept      -             -          -
//	another event                  chosen      chosen      -               kept      -             -          -
//	another event                  sent        sent        -               kept      -             -          -
//	another event                  told        told        -               kept      -             -          -
//	another event                  told-ended  told-ended  -               kept      -             -          -
//	another event                  shown       shown       -               kept      -             -          -
//	another event                  cancelling  cancelling  -               kept      -             -          -
//	another event                  cancelled   cancelled   -               kept      -             -          -
//	another event                  unanswered  unanswered  -               kept      -             -          -
//	another event                  ended       ended       -               kept      -             -          -
//	runs too long                  shown       shown       -               kept      -             -          long-running
//	runs too long                  cancelling  cancelling  -               kept      -             -          long-running
//	is to be answered              gone        gone        no job          kept      -             -          -
//	is to be answered              chosen      chosen      no job          kept      -             -          -
//	is to be answered              sent        sent        no job          kept      -             -          -
//	is to be answered              told        told        no job          kept      -             -          -
//	is to be answered              told-ended  told-ended  no job          kept      -             -          -
//	is to be answered              shown       shown       -               kept      -             -          -
//	is to be answered              cancelling  cancelling  -               kept      -             -          -
//	is to be answered              cancelled   cancelled   not waiting     kept      -             -          -
//	is to be answered              unanswered  unanswered  not waiting     kept      -             -          -
//	is to be answered              ended       ended       not waiting     kept      -             -          -
//	is to be answered, host away   gone        gone        no job          kept      -             -          -
//	is to be answered, host away   sent        sent        no job          kept      -             -          -
//	is to be answered, host away   told        told        no job          kept      -             -          -
//	is to be answered, host away   told-ended  told-ended  no job          kept      -             -          -
//	is to be answered, host away   shown       shown       offline         kept      -             -          -
//	is to be answered, host away   cancelling  cancelling  offline         kept      -             -          -
//	is to be answered, host away   cancelled   cancelled   not waiting     kept      -             -          -
//	is to be answered, host away   unanswered  unanswered  not waiting     kept      -             -          -
//	is to be answered, host away   ended       ended       not waiting     kept      -             -          -
//	is to be cancelled             gone        gone        no job          kept      -             -          -
//	is to be cancelled             chosen      chosen      no job          kept      -             -          -
//	is to be cancelled             sent        sent        no job          kept      -             -          -
//	is to be cancelled             told        told        no job          kept      -             -          -
//	is to be cancelled             told-ended  told-ended  no job          kept      -             -          -
//	is to be cancelled             shown       cancelling  -               kept      -             -          -
//	is to be cancelled             cancelling  cancelling  not waiting     kept      -             -          -
//	is to be cancelled             cancelled   cancelled   not waiting     kept      -             -          -
//	is to be cancelled             unanswered  unanswered  not waiting     kept      -             -          -
//	is to be cancelled             ended       ended       not waiting     kept      -             -          -
//	is to be cancelled, host away  gone        gone        no job          kept      -             -          -
//	is to be cancelled, host away  sent        sent        no job          kept      -             -          -
//	is to be cancelled, host away  told        told        no job          kept      -             -          -
//	is to be cancelled, host away  told-ended  told-ended  no job          kept      -             -          -
//	is to be cancelled, host away  shown       shown       offline         kept      -             -          -
//	is to be cancelled, host away  cancelling  cancelling  not waiting     kept      -             -          -
//	is to be cancelled, host away  cancelled   cancelled   not waiting     kept      -             -          -
//	is to be cancelled, host away  unanswered  unanswered  not waiting     kept      -             -          -
//	is to be cancelled, host away  ended       ended       not waiting     kept      -             -          -
//	cancelled                      cancelling  cancelled   -               kept      -             -          -
//	cancelled                      unanswered  ended       done            kept      -             -          -
//	cancelled                      ended       ended       -               kept      -             -          -
//	not cancelled                  cancelling  shown       the refusal     kept      -             -          -
//	not cancelled                  unanswered  ended       the refusal     kept      -             -          -
//	not cancelled                  ended       ended       -               kept      -             -          -
//	who waits leaves               chosen      chosen      -               kept      -             -          -
//	who waits leaves               sent        sent        -               kept      -             -          -
//	who waits leaves               told        told        -               kept      -             -          -
//	who waits leaves               told-ended  told-ended  -               kept      -             -          -
//	who waits leaves               cancelling  cancelling  -               kept      -             -          -
//	who waits leaves               cancelled   cancelled   -               kept      -             -          -
//	who waits leaves               unanswered  unanswered  -               kept      -             -          -
//	the controller stops           chosen      gone        offline         kept      -             -          -
//	the controller stops           sent        gone        offline         kept      -             -          -
//	the controller stops           told        gone        offline         kept      -             -          -
//	the controller stops           told-ended  gone        offline         kept      -             -          -
//	the controller stops           cancelling  gone        offline         kept      -             -          -
//	the controller stops           cancelled   gone        offline         kept      -             -          -
//	the controller stops           unanswered  gone        offline         kept      -             -          -
//	the controller stops           shown       gone        -               kept      -             -          -
//	the controller stops           ended       gone        -               kept      -             -          -
//	starts, told of it             gone        told        -               kept      -             -          -
//	starts, told of its end        gone        told-ended  -               kept      -             -          -
//
// What happens, in words: a manager asks for the job, while the host is there or
// away, or the data refuses what the job needs. No message can carry its command. Its
// session accepts it, so it is sent. The agent refuses the command, for
// good or because another job has the workspace, or its assignment is out of date,
// or it says that the job started. The connection is cut. The agent's process
// returns, and its hello names the job as running, or as ended, or does not name
// it. The agent restarts, so another process of it connects. An event comes: the
// first, the one whose number follows the last, which can be the result of a job
// that ended as a cancelled one does, succeeded or failed, or any other. The job has
// run for longer than someone wants to hear of. A manager answers the job's
// interview or cancels it. The agent says that it cancelled the job, or that it did
// not. Who waits goes away. The controller stops, or it starts again and an agent
// names the job.
//
// While a job is sent, its command is sent again in each session of the process it was
// first sent to. A chosen one is sent on its own session or on none. Each time a command
// has the workspace's assignment of that moment. A session does not write it when the job
// is gone or has ended by then, or waits for its name to be released. While the copy lacks events that a
// hello named, they are asked for. An agent sends the events after the one the
// controller names, in order, so what was left out as another event comes again.
//
// A cancellation is done when two things are known: the agent says that it cancelled
// the job, and the job has ended so. They come in either order. An answer to an
// interview needs only the agent's reply, which says nothing of the job. When the
// agent restarts before it replied, the job waits for no answer any more. For a
// start the job's first event is enough: an agent that started a job never refuses
// it.
//
// A job that restarts ends has failed as agent-restarted, unless its agent said
// before that it had cancelled it: then it has ended, as it would have.
//
// # Whose a name is
//
// A workspace's data is under its name, so one workspace on one host has the name. The
// workspace itself has an ID, which it gets with its data and which no later workspace of
// the name has. The name is in one of these states:
//
//   - free: no host has it.
//   - creating: a create has it, on its host and for the process of the agent there that
//     its command is for.
//   - held: a workspace on a host has it.
//
// What a host has of a name is what it last reported: nothing; itself, which is the folder
// that the host says is this very workspace, by its ID; something, which is another folder,
// or a container name or a key that it still holds for one that has gone; another, which is
// a folder that came there after the host had found the one of this workspace gone, and says
// so by its ID; or unsaid, which is another folder of which the host cannot say more, because
// Docker Engine, the folder or the workspace root does not answer.
// The table says what becomes of the name and of the workspace's data. Each row is
// decided in settle, in the transaction that records what happened, but for the first
// four, which Tx.BeginCreate decides.
//
//	What happens             In        Its host has  Then      The data
//	a create is asked for    free      nothing       creating  begins
//	a create is asked for    free      unsaid        creating  begins
//	a create is asked for    creating  -             creating  stays
//	a create is asked for    held      -             held      stays
//	its create is over       creating  nothing       free      goes
//	its create is over       creating  itself        held      stays
//	its create is over       creating  something     held      is found
//	its create is over       creating  another       held      is found
//	its create is over       creating  unsaid        free      goes
//	its host reports         creating  -             creating  stays
//	its host reports         held      nothing       free      goes
//	its host reports         held      itself        held      stays
//	its host reports         held      something     held      stays
//	its host reports         held      another       held      is found
//	its host reports         held      unsaid        held      stays
//	a later process reports  creating  nothing       free      goes
//	a later process reports  creating  itself        held      stays
//	a later process reports  creating  something     held      is found
//	a later process reports  creating  another       held      is found
//	a later process reports  creating  unsaid        free      goes
//	a later process reports  held      nothing       free      goes
//	a later process reports  held      itself        held      stays
//	a later process reports  held      something     held      stays
//	a later process reports  held      another       held      is found
//	a later process reports  held      unsaid        held      stays
//	another host reports     creating  -             creating  stays
//	another host reports     held      -             held      stays
//	a host reports           free      nothing       free      -
//	a host reports           free      something     held      is found
//	a host reports           free      unsaid        free      -
//
// A workspace whose data is found is a discovery: the data has its host, what its
// applied record says and what its agent named, and no backup repository. When a name
// becomes free while a host has something of it, the workspace there is found, that of
// the first host in name order when there are several. Until then it is a folder whose
// name another host has. No assignment of its host names it, so that nothing there
// commits it, backs it up or applies policies to it.
//
// A folder that is reported with no ID is not another: its host has not heard which
// workspace it is, as of one that was just discovered. Only the ID that has ended says that
// the data are of a workspace that is no longer there.
//
// That holds for a name that is held. A workspace that is being created has no folder but the
// one that its create makes, and the agent stores the workspace's ID with that folder as it
// makes it. While the create is not over, its assignment has the role creating, and neither
// it, nor a look, nor another command makes a folder be the workspace. So whatever way a
// create comes to its end, the name stays with it only when its host has it itself. Any other
// folder of the name was made by someone else, and is found: it gets neither the create's
// backup repository, nor its template, policies or values.
//
// A create that made the folder and could not store that removes it again, and it is empty
// then. An agent that stops between the two leaves an empty folder, which cannot be told from
// one that somebody made, and is found as such. Nothing is in it. To go on, one removes it
// and creates the workspace again. So is a folder with the name of a create that an earlier
// release did not finish: that release ended the create's mark as soon as it had made the
// folder.
//
// A create is over when it ended, when its agent refused the command, and when the command
// was not sent. It is also over when an earlier controller sent the command, and the process
// that it was for connects and does not name its job. That process has nothing of an earlier
// session left to answer when it says hello, so it refused the job or never got it.
//
// A create is not over because its own process reports no folder, which it says until
// the create has made one. A later process never gets the command, so what it reports
// is what the create left.
//
// # What a host reports
//
// Each host's reports are recorded one after another, in the order they came, and beside
// the session. The end of a job waits for those that came before it, so whoever sees the
// end sees what the job left. What the controller owns and a job changes is taken in the
// same transaction: the template and version of the applied record, the key and the values
// that the agent named, and, while the selection is not imported, what the binding holds.
//
// Of two that a host sends, the later says what the host found later, an inventory too. So the
// inventory of a session never takes back what the report of a job in it said, and what a
// host leaves out of it is gone. A host whose workspace root cannot be used says so in its
// inventory. What it leaves out then is not gone, and the state of each workspace is as it
// last was.
//
// # The assignments of a host
//
// A session's agent is sent the assignments of its host before anything else, and again
// after each change of the data that changes them. The number of a document is made in the
// transaction that reads it, above every one before and above the one that the agent said
// it has, so of two documents the one with the higher number is the newer. One document is
// on its way at a time.
//
// A job that has moved a workspace's backups asks for that to be recorded. The controller
// records it, with the job's ID, sends the assignments that say so, and answers when the
// agent has stored them. The agent stores them while the job keeps the workspace's slot,
// and the answer to the document does not wait for the controller's to the job, so
// neither waits for the other. When the session ends at any point between, the agent asks
// again in the next one: the record is there, so nothing is recorded twice, and the
// document is sent again before the answer. A job whose record is there has succeeded,
// however it ends. What is recorded is the registration that the job verified: when that was
// removed, or its URL is another's by now, the record is refused, and so is each
// repetition.
//
// An assignment names its workspace by the ID that its data have. A command is of the
// workspace that it was asked for: when another has the name by the time that it is sent, it
// is refused as one for a workspace that is not there.
//
// # The database
//
// Nothing that happens to a job waits for the database, and a change or a look that
// failed says neither that something is so nor that it is not. It is made again
// until it succeeds.
//
//   - A name is released before what releases it happens: until then the job is as it
//     was, and what comes meanwhile happens to it afterwards, in its order. Whoever
//     sees the end can therefore use the name again.
//   - A command waits until its assignment was read. Until then nothing was sent, so
//     the job does not outlive the session.
//   - A job that the controller does not know is taken once the data says that its
//     workspace is not another host's. A session whose hello names one is open from
//     then on.
//
// # Who owns what
//
//   - A create reserves its workspace's name for its job's ID, as the table of names
//     says. A create whose agent restarted keeps it, because its folder may be there: the
//     inventory settles that.
//   - What a manager asked for belongs to the controller from the moment it was
//     accepted: a command, an answer, a cancellation, the policies queued for a
//     workspace. It goes on when the manager's request ends. A command that was not
//     sent by the end of the session is not accepted.
//   - The policies of a workspace are queued until its agent has started the job
//     that applies them, or has refused it for good. It refuses one for now while another
//     job has the workspace, and while the host's workspace root is away. A job that
//     started and failed because the root went has them queued again. They are tried when
//     they are queued, when a job of the workspace has ended or gone, and when its host
//     connects. Those that were refused because the root was away are tried too when an
//     inventory says that the host has it, as its agent sends one after such a refusal.
//     What is tried waits until the first assignments of the host's session are over.
//   - A refusal names the job that keeps a workspace busy only when the controller
//     shows that job. It waits for the job's first event.
//   - What the API says of a job is of one moment: its state, whether it is the
//     workspace's unfinished one and the rest are read together.
//
// # Alerts
//
// An alert is due once for each job and kind. Whether it was sent before is decided when
// it falls due, from the controller's memory: the controller is the only one that writes
// the records of the attempts, so it reads them once, when it starts and before an agent
// connects. One that was sent, which a controller that started again gets once more with
// the job's events, never enters the queue. The queue has only alerts to send.
//
// The record of an attempt is written behind it, beside the other deliveries. When the
// controller stops, the alerts that wait and the records get the time that the alerts
// are given. An alert that was dropped before any attempt has no record, and the next
// controller sends it. One whose record was missed is sent twice.
//
// The memory only grows while the controller runs, so in one run no order of events
// raises an alert twice, whatever is still held or queued. The record of an alert goes
// when the job's agent does not know the job any more, because then no later controller
// gets the job's events. An attempt that ends after that leaves a record, which goes
// with the hello of the agent's next process. An alert that still waits is sent.
//
// # The time a job ran
//
// A job's start and end are the times of its first and last event, by the agent's
// clock. So is each interval in which it ran and that is over: its length is
// between two events of one clock. The interval that is still open is measured on
// the controller's clock, from the arrival of the event that opened it. An event
// that a hello named happened before that hello, so for it the interval is longer
// by the time between the two, both by the agent's clock. While the copy lacks
// events that the agent has, or its host is away, the open interval is not judged.
package controller
