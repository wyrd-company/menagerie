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
//	its host is removed            chosen      gone        offline        -         done          -          -
//	its host is removed            sent        gone        offline        -         done          -          -
//	its host is removed            told        gone        no ID          -         -             -          -
//	its host is removed            told-ended  gone        no ID          -         -             -          -
//	its host is removed            shown       gone        -              -         -             -          -
//	its host is removed            cancelling  gone        offline        -         -             -          -
//	its host is removed            cancelled   gone        offline        -         -             -          -
//	its host is removed            unanswered  ended       not waiting    -         -             -          -
//	its host is removed            ended       ended       -              -         -             -          -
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
// it. The agent restarts, so another process of it connects. A manager removes the
// host. An event comes: the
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
// A host can be removed only while it has no workspace. A job can be there still whose
// workspace has gone: the delete of the last one, of which only the end has not come. No
// session of the host brings that any more. A job that stayed would run for ever, and
// would be shown for a workspace that gets the name on another host. So the controller
// forgets every job of the host that has not ended, as when it stops, and whoever watches
// one hears that nothing follows. A host that is approved again is one that the controller
// hears of for the first time, and its hello brings its jobs back.
//
// # The keys of the hosts
//
// An agent on another host is known by its key and by the name that it dials with, and its
// key is approved for that name. For the name the key is in one of these states:
//
//   - unknown: the controller does not know it.
//   - pending: its agent has dialed, and no manager has decided. It is in the list that
//     managers see, and only there. A session does not begin.
//   - approved: it is the key of the host that has the name. A host has one key.
//
// The name is that of nobody, of the host with this key, which is its host in the table, of
// another host, which has another key, or of the own host: the one of the agent in the
// controller's own process, which has no key and is known by a mark. A process that had both
// roles and is the controller alone now has no agent that could speak for that host. Its data
// keep the mark, for a start with both roles again, and until then the host is another one in the
// table, without a key: it can be removed, and a key that is approved for it takes the mark away
// in the same transaction. A key can be approved
// for one name and pending for another. The table says what becomes of the two. Each row is
// decided in enroll, in the transaction that stores it, while nobody else decides anything of
// a key or a host. A session ends once that is stored, so that whoever dials meanwhile is
// refused by the data.
//
//	What happens                       The name is   The key is  Then it is    And the key  A manager gets  A session ends
//	it dials                           nobody        unknown     nobody        pending      -               -
//	it dials                           nobody        pending     nobody        pending      -               -
//	it dials                           another       unknown     another       pending      -               -
//	it dials                           another       pending     another       pending      -               -
//	it dials                           its host      approved    its host      approved     -               -
//	it dials                           the own host  unknown     the own host  pending      -               -
//	it dials                           the own host  pending     the own host  pending      -               -
//	it is approved                     nobody        unknown     nobody        unknown      unknown key     -
//	it is approved                     nobody        pending     its host      approved     done            -
//	it is approved                     another       unknown     another       unknown      unknown key     -
//	it is approved                     another       pending     its host      approved     done            replaced
//	it is approved                     its host      approved    its host      approved     done            -
//	it is approved                     the own host  unknown     the own host  unknown      unknown key     -
//	it is approved                     the own host  pending     the own host  pending      in use          -
//	it is rejected                     nobody        unknown     nobody        unknown      done            -
//	it is rejected                     nobody        pending     nobody        unknown      done            -
//	it is rejected                     another       unknown     another       unknown      done            -
//	it is rejected                     another       pending     another       unknown      done            -
//	it is rejected                     its host      approved    its host      approved     unknown key     -
//	it is rejected                     the own host  unknown     the own host  unknown      done            -
//	it is rejected                     the own host  pending     the own host  unknown      done            -
//	another key is approved            nobody        unknown     another       unknown      done            -
//	another key is approved            nobody        pending     another       pending      done            -
//	another key is approved            another       unknown     another       unknown      done            replaced
//	another key is approved            another       pending     another       pending      done            replaced
//	another key is approved            its host      approved    another       unknown      done            replaced
//	another key is approved            the own host  unknown     the own host  unknown      in use          -
//	another key is approved            the own host  pending     the own host  pending      in use          -
//	the host is removed                nobody        unknown     nobody        unknown      done            -
//	the host is removed                nobody        pending     nobody        pending      done            -
//	the host is removed                another       unknown     nobody        unknown      done            host-removed
//	the host is removed                another       pending     nobody        pending      done            host-removed
//	the host is removed                its host      approved    nobody        unknown      done            host-removed
//	the host is removed                the own host  unknown     the own host  unknown      in use          -
//	the host is removed                the own host  pending     the own host  pending      in use          -
//	it is to go, and has a workspace   another       unknown     another       unknown      in use          -
//	it is to go, and has a workspace   another       pending     another       pending      in use          -
//	it is to go, and has a workspace   its host      approved    its host      approved     in use          -
//	too many keys dial after it        nobody        unknown     nobody        unknown      -               -
//	too many keys dial after it        nobody        pending     nobody        unknown      -               -
//	too many keys dial after it        another       unknown     another       unknown      -               -
//	too many keys dial after it        another       pending     another       unknown      -               -
//	too many keys dial after it        its host      approved    its host      approved     -               -
//	too many keys dial after it        the own host  unknown     the own host  unknown      -               -
//	too many keys dial after it        the own host  pending     the own host  unknown      -               -
//	the controller restarts            nobody        unknown     nobody        unknown      -               -
//	the controller restarts            nobody        pending     nobody        unknown      -               -
//	the controller restarts            another       unknown     another       unknown      -               -
//	the controller restarts            another       pending     another       unknown      -               -
//	the controller restarts            its host      approved    its host      approved     -               -
//	the controller restarts            the own host  unknown     the own host  unknown      -               -
//	the controller restarts            the own host  pending     the own host  unknown      -               -
//
// A request that is repeated changes nothing and gets the same answer, also when nobody
// heard the first. So an approval is done for the key that the host has, a rejection for a
// key that is not pending, and a removal for a host that is not there. A key is approved
// only by its fingerprint: when it is not in the list any more, nothing is approved, whatever
// other key has the name.
//
// Anyone who reaches the port can offer a key. So the list is in memory, where nobody who is
// not approved can write to the data, and has 256 keys at most. Then the one that dialed
// longest ago goes, by the order of the dials. An agent that waits dials at least once a
// minute, so it is in the list again soon, however many keys come once. A key that a
// manager rejected is unknown again, as one that never dialed.
//
// # Who speaks for a host
//
// Only the agent with the key that the host has now does. The transaction that stores what
// an agent said, or what follows from what it answered, looks whether its session's key is
// still that one. What came before the key was retired and is not stored by then is dropped:
// a report, an inventory, what the host is, the version of its protocol and a repository
// that a job asked to record. An agent that begins a session has the records of its host's
// earlier processes forgotten in the same way. A change that a manager asked for and that relies on an agent's
// answer, such as the policies that its grant covers or the check of a repository, is refused
// then; see store.Relying. What an agent says of a job is in memory alone, and goes with the
// host. That a create has ended or was refused gives its name back whoever has the host by
// then: the command was for that agent alone, and what the host has decides the rest.
//
// A key that is approved in place of another gets the host with all its workspaces. The
// session of the agent before has ended when the one of the new agent begins, so its jobs are
// those of an earlier process. The agent does not take its workspace root for the host's unless
// it has one of these workspaces; its package says how.
//
// With the sessions of the agent before, whether its key was replaced or the host removed,
// the controller forgets what it has of that agent in memory: the credentials that it last
// answered, and that its inventory came. The next agent of the host is asked for its
// credentials as any other, and its inventory is the host's first, which applies the policies
// again. An answer or an inventory of an ended session that is recorded after that brings
// nothing back. When the host was removed, its jobs go too, and so does what is queued for a
// workspace that no host has any more.
//
// The version of the protocol for which an agent was refused is recorded in the order of the
// host's reports, for the key that it dialed with. A session takes it back, and so does another
// key.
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
// Docker Engine, the folder or the workspace root does not answer, or which is the copy of a move.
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
// The data of a held workspace that go because its host has another folder of the name can be
// of the very work that is in it, as after a database was restored that names workspaces which
// the host has ended since. So the log says which repository they had, for a manager to attach
// when it is.
//
// A workspace whose data is found is a discovery: the data has its host, what its
// applied record says and what its agent named, and no backup repository. It keeps the ID that
// its host reports, which it got from an earlier controller, or from this one before its data
// were lost. A database that is put back then has the same workspace, with all that managers
// had decided of it. It gets an ID of its own when its host knows none, when another workspace
// has that ID here, and when the one that has just lost the name had it: a host whose data were
// copied from another's has the same IDs. When a name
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
// # A host that was an install of its own
//
// The hello of such a host names an offer: what managers had registered there. Until that is
// settled the host has not joined. It is sent no assignments, because the first ones would take
// the backup repository of every workspace that this controller does not know, and the agent
// goes on with its own. What it reports is not recorded, so none of its workspaces is found here
// as a discovery before it is taken with its data. No job and no pairing token that a manager asks
// for is asked of it, and policies stay queued. It still is asked for what only reads: the
// credentials that it offers, the policies that it can grant, and the check of an address, a
// template or a backup repository, for which any connected host may be chosen.
//
// The events of its jobs are taken as those of any host, so a manager hears of a backup that
// fails. That is so also of a commit of a folder whose name a workspace of another host has,
// because the host backs that folder up until its offer is settled, and such an offer waits the
// longest. A commit is all that a host begins by itself, so nothing else is taken on such a name. A
// job is of the host that runs it, and is in the list with that host. The jobs of a workspace are
// those of the host that has it.
//
// The offer is taken whole, in the transaction that stores the report of it, or it waits: for a
// manager when a workspace of another host has the name of one that it brings, and for the
// operator when the host does not offer the credential of a registration here that its workspaces
// would use. It is looked at again after each change of the data and while time passes. The ID of
// the offer says that it was taken, so one that comes again, because its answer was lost, gets
// the same answer, and what managers have changed since stays. With the answer the host joins:
// it is sent its assignments, and its next inventory is its first.
//
// A hello without an offer ends one that waits: the agent has other data then, as on a new
// volume, and nothing to hand over.
//
// # The moves of workspaces
//
// A move is a job of the controller and of no agent, so nothing of the first table happens to it.
// Its steps are jobs of its two hosts, to which all of that does, but for this: managers see none
// of them, they raise no alert, and an agent's word of one counts only while the move waits for
// it. A step that no move waits for any more is cancelled when its agent says that it still runs.
// movesteps.go has the steps with what follows each, and the two rules that keep a workspace from
// running on two hosts.
//
// A move is a row of the data, and each change of it one transaction. What is to be sent is
// recorded before it is, so a controller that starts again knows of every job that an agent may
// have. It goes on with the one that is recorded when the agent's hello names it, and counts it as
// lost when not. What a manager decides, that a move is cancelled or that its destination is
// off, is in the row by the time that the manager hears of it.
//
// While a move is unfinished nothing that a host reports takes the workspace's data away, on
// whichever of its hosts it is: the destination says that its folder is a copy until it has the
// assignment that makes it the workspace. A folder that is a copy is what the table of names calls
// unsaid, on every host and at any time, so it is never found, and has no name. Nor is a folder
// found that a host holds for a move while another host has its workspace, or nobody has.
//
// The policies that are chosen for a workspace while it is moved stay queued, and are tried when
// the move has ended, as those of a workspace that has a job.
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
