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
//   - asked: Start sent its command, and no event of it has come.
//   - told: an agent named it as running, and no event of it has come. A hello
//     names the jobs of the agent's process, and a refusal the job that keeps the
//     workspace busy.
//   - told-ended: a hello named it as ended, and no event of it has come.
//   - shown: its first event has come.
//   - cancelled: shown, and the agent said that it ended the job as it was asked
//     to. The rest of its events has not come.
//   - ended: its result has come, or none can come any more.
//
// Only Start makes a job asked, and only an agent makes one told. From shown on
// it makes no difference where a job came from. The API shows a job from shown
// on.
//
// # What happens to a job
//
// Someone can wait for a job to go on: in asked who started it, in told and
// told-ended who was refused because of it, and in cancelled who cancelled it.
// The table says what they get. It also says what becomes of the name that a
// create reserved, whether the policies queued for the workspace are tried, and
// whether an alert is due.
//
//	What happens             In          Then        Who waits gets       The name  Policies  Alert
//	refused                  asked       gone        the refusal          released  -         -
//	started                  asked       asked       -                    kept      -         -
//	started                  shown       shown       -                    kept      -         -
//	started                  ended       ended       -                    kept      -         -
//	cut                      asked       asked       -                    kept      -         -
//	cut                      told        told        -                    kept      -         -
//	cut                      told-ended  told-ended  -                    kept      -         -
//	cut                      shown       shown       -                    kept      -         -
//	cut                      cancelled   cancelled   -                    kept      -         -
//	cut                      ended       ended       -                    kept      -         -
//	returns with it          asked       asked       -                    kept      tried     -
//	returns with it          told        told        -                    kept      tried     -
//	returns with it          shown       shown       -                    kept      tried     -
//	returns with it          cancelled   cancelled   -                    kept      tried     -
//	returns with its end     asked       asked       -                    kept      tried     -
//	returns with its end     told        told-ended  -                    kept      tried     -
//	returns with its end     told-ended  told-ended  -                    kept      tried     -
//	returns with its end     shown       shown       -                    kept      tried     -
//	returns with its end     cancelled   cancelled   -                    kept      tried     -
//	returns with its end     ended       ended       -                    kept      tried     -
//	returns without it       asked       asked       -                    kept      tried     -
//	restarts                 asked       ended       the failed job       kept      tried     failed
//	restarts                 told        ended       the job's ID         kept      tried     failed
//	restarts                 told-ended  gone        no ID                kept      tried     -
//	restarts                 shown       ended       -                    kept      tried     failed
//	restarts                 cancelled   ended       done                 released  tried     -
//	restarts                 ended       ended       -                    kept      tried     -
//	its first event          gone        shown       -                    kept      -         -
//	its first event          asked       shown       the job              kept      -         -
//	its first event          told        shown       the job's ID         kept      -         -
//	its first event          told-ended  shown       the job's ID         kept      -         -
//	its next event           shown       shown       -                    kept      -         -
//	its next event           cancelled   cancelled   -                    kept      -         -
//	its end                  shown       ended       -                    released  tried     -
//	its end                  cancelled   ended       done                 released  tried     -
//	its failure              shown       ended       -                    released  tried     failed
//	its failure              cancelled   ended       not cancelled        released  tried     failed
//	another event            gone        gone        -                    kept      -         -
//	another event            asked       asked       -                    kept      -         -
//	another event            told        told        -                    kept      -         -
//	another event            told-ended  told-ended  -                    kept      -         -
//	another event            shown       shown       -                    kept      -         -
//	another event            cancelled   cancelled   -                    kept      -         -
//	another event            ended       ended       -                    kept      -         -
//	cancelled                shown       cancelled   -                    kept      -         -
//	cancelled                ended       ended       -                    kept      -         -
//	who waits leaves         asked       asked       -                    kept      -         -
//	who waits leaves         told        told        -                    kept      -         -
//	who waits leaves         told-ended  told-ended  -                    kept      -         -
//	who waits leaves         cancelled   cancelled   -                    kept      -         -
//	the controller stops     asked       gone        offline              kept      -         -
//	the controller stops     told        gone        offline              kept      -         -
//	the controller stops     told-ended  gone        offline              kept      -         -
//	the controller stops     shown       gone        -                    kept      -         -
//	the controller stops     cancelled   gone        offline              kept      -         -
//	the controller stops     ended       gone        -                    kept      -         -
//	starts, told of it       gone        told        -                    kept      -         -
//	starts, told of its end  gone        told-ended  -                    kept      -         -
//
// What happens, in words: the agent refuses the command, or says that the job
// started. The connection is cut. The agent's process returns, and its hello
// names the job as running, or as ended, or does not name it. The agent restarts,
// so another process of it connects. An event comes: the first, the one whose
// number follows the last, which can be the result of a job that failed or did
// not, or any other. The agent says that it cancelled the job. Who waits goes
// away. The controller stops, or it starts again and an agent names the job.
//
// While a job is asked, its command is sent again in each session of the process
// it was first sent to. While the copy lacks events that a hello named, they are
// asked for. An agent sends the events after the one the controller names, in
// order, so what was left out as another event comes again.
//
// A job that restarts ends has failed as agent-restarted, unless its agent said
// before that it had cancelled it: then it has ended, as it would have.
//
// # Who owns what
//
//   - A create reserves its workspace's name for its job's ID. Only the end of that
//     job releases it, before anyone sees the end, and only while the job has not
//     made the folder. Whoever sees the end can therefore use the name again. A
//     create whose agent restarted keeps it, because its folder may be there: the
//     inventory settles that.
//   - What a manager asked for belongs to the controller from the moment it was
//     accepted: a command, an answer, a cancellation, the policies queued for a
//     workspace. It goes on when the manager's request ends.
//   - The policies of a workspace are queued until its agent has started the job
//     that applies them, or has refused it for another reason than a busy
//     workspace. They are tried when they are queued, when a job of the workspace
//     has ended or gone, and when its host connects.
//   - A refusal names the job that keeps a workspace busy only when the controller
//     shows that job. It waits for the job's first event.
//
// # Alerts
//
// An alert is due once for each job and kind, and is recorded in the database
// once its delivery was attempted. The record is kept for as long as the job's
// agent knows the job, so that a controller that starts again and gets the job's
// events again does not send it again. An alert that was dropped before any
// attempt has no record and is sent then. A controller that stops between the
// attempt and the record sends it twice.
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
