// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
//   references: workspace-api
// ---

// Package controller is the controller's side of the sessions with its agents:
// what the workspace API asks of a host, and the jobs of every host.
//
// # A job at the controller
//
// A job runs on an agent. The controller has a copy of its events, which is all
// it knows of the job: the API, the browsers' streams and the alerts read the
// copy. A manager's job begins with a command, a start-job that Start sends. The
// job is then in one of these states:
//
//   - asked: no event of it has come. The API does not show it, and Start waits.
//   - shown: its first event has come, which says that it started. Start returns.
//   - ended: its result has come, or its agent's process is gone. Nothing follows.
//   - refused: the agent refused the command. There is no job, and Start returns
//     the refusal.
//
// A job that an agent started itself is shown with its first event too. This is
// what moves a job on:
//
//	What happens                   asked                  shown                  ended
//	its first event                shown                  -                      -
//	its next event                 -                      joins the copy         -
//	its result                     -                      ended                  -
//	any other event                left out               left out               left out
//	the agent refuses it           refused                -                      -
//	the session ends               the command waits for the next one; the job stays as it is
//	the next one is of the same    the command is sent    the events after the   the same
//	process                        again                  last one are asked for
//	the next one is of another     ended, as              ended, as              nothing
//	process                        agent-restarted        agent-restarted
//
// Answers and cancellations are asked in the same way: a request whose reply was
// lost is made again in the next session of the same process, with the same ID,
// for as long as its manager waits.
//
// The copy takes the event whose number follows its last and leaves out every
// other. An agent sends the events after the one the controller names, in order,
// so what was left out because of a gap comes again.
//
// # What follows from an event
//
//   - The workspace of a create that ended is released before the result is
//     shown: whoever sees the result can use the name again, unless the create
//     made the folder.
//   - The policies queued for a workspace are applied when its job has ended or
//     its host connects.
//   - An alert is sent once for each job and kind. The database remembers it for
//     as long as the job's agent knows the job, so a controller that restarted
//     and gets the job's events again sends it no second time.
//
// A job's start, its end and its running time are those of its events' times,
// by the agent's clock, never of their arrival. The controller's clock measures
// only how long a job has run since its last event. While the copy lacks events
// that the agent has, or its host is away, the running time is not judged.
//
// # What belongs to the inventory
//
// Nothing here says whether a create made its folder but the mark that the agent
// takes off the workspace's data. The workspace of a create that ended as
// agent-restarted therefore keeps its name, until the start of Menagerie finds
// no folder.
package controller
