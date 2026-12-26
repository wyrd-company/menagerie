#!/usr/bin/env python3
"""Prove the guards of the jobs that run on an agent with compiling Go mutants.

Run from any directory:
  python3 scripts/prove-agent-job-guards.py --report report.json
Each mutant breaks one promise of the package documentation of agent or
controller, or one guard of their requests, as
scripts/prove-agent-session-guards.py describes.
"""
import importlib.util
from pathlib import Path
import sys

AGENT = "backend/internal/agent"
CONTROLLER = "backend/internal/controller"
JOBS = "backend/internal/jobs"
API = "backend/internal/api"
AGENT_JOBS = AGENT + "/jobs.go"
AGENT_EVENTS = AGENT + "/events.go"
AGENT_MAIN = AGENT + "/agent.go"
COPY = CONTROLLER + "/job.go"
COMMANDS = CONTROLLER + "/jobs.go"
SESSIONS = CONTROLLER + "/controller.go"
ENGINE = JOBS + "/jobs.go"
RUN = JOBS + "/run.go"
REQUESTS = API + "/requests.go"
ANSWERS = API + "/answers.go"

# name, file, the text it replaces (once), its replacement, the test it fails,
# and that test's package when it is not the file's.
MUTANTS = [
    # The agent: a start-job is decided once.
    ("a-start-runs-once", AGENT_JOBS, "\tif !c.decided {\n", "\tif true {\n", "TestARepeatedStartIsAnsweredAsTheFirst"),
    ("a-lost-start-runs-once", AGENT_JOBS, "\tif !c.decided {\n", "\tif p.JobID = agentprotocol.NewID(); true {\n", "TestALostStartRunsOnce", CONTROLLER),
    ("a-refusal-is-kept", AGENT_JOBS, "c.decided, c.refusal = true, err", "c.decided, c.refusal = err == nil, err", "TestARepeatedStartIsAnsweredAsTheFirst"),
    ("a-lost-refusal-is-kept", AGENT_JOBS, "c.decided, c.refusal = true, err", "c.decided, c.refusal = err == nil, err", "TestALostRefusalStaysOne", CONTROLLER),
    ("an-interrupted-start-decides-nothing", AGENT_JOBS, "if err != nil && ctx.Err() != nil {", "if false {", "TestAStartTheSessionInterruptedIsDecidedAnew"),
    ("busy-names-the-job", AGENT_JOBS, ", ActiveJobID: busy.ActiveJobID}", "}", "TestARepeatedStartIsAnsweredAsTheFirst"),
    # An answer is taken once.
    ("an-answer-is-taken-once", AGENT_JOBS, "\tgiven := a.answers[p.AnswerID]\n", "\tvar given *answer\n", "TestAnAnswerIsTakenOnce"),
    ("a-lost-answer-is-taken-once", AGENT_JOBS, "\tgiven := a.answers[p.AnswerID]\n", "\tvar given *answer\n", "TestALostAnswerIsTakenOnce", CONTROLLER),
    ("a-lost-refusal-of-an-answer-is-kept", AGENT_JOBS, "\tgiven := a.answers[p.AnswerID]\n", "\tvar given *answer\n", "TestALostRefusalOfAnAnswerStaysOne", CONTROLLER),
    ("an-answer-outlives-its-session", AGENT_JOBS, "a.opts.Interviews.Answer(a.ctx, p.JobID", "a.opts.Interviews.Answer(ctx, p.JobID", "TestAnAnswerIsTakenOnce"),
    # A cancellation that ended its job is answered so again.
    ("a-cancellation-is-kept", AGENT_JOBS, "\t\ta.cancelled[p.JobID] = true\n", "", "TestACancelledJobIsAnsweredWhenItEnded"),
    ("a-lost-cancellation-is-kept", AGENT_JOBS, "\t\ta.cancelled[p.JobID] = true\n", "", "TestALostCancelEndsTheJobOnce", CONTROLLER),
    ("a-cancellation-waits-for-the-end", AGENT_JOBS, "\tcase <-job.Done():\n\tcase <-ctx.Done():\n\t\treturn none, ctx.Err()\n\t}", "\tdefault:\n\t}", "TestACancelledJobIsAnsweredWhenItEnded"),
    ("a-cancellation-says-how-the-job-ended", AGENT_JOBS, "if job.Snapshot().State != jobs.Ended {", "if false {", "TestACancelledJobIsAnsweredWhenItEnded"),
    # The events of a session.
    ("begins-after-the-hello", AGENT_EVENTS, "named[job.JobID] = job.LastEventID", "_ = job", "TestTheEventsOfASession"),
    ("sends-new-jobs", AGENT_EVENTS, "\tif c.open {\n\t\tc.send(job, 0)\n\t}", "", "TestTheEventsOfASession"),
    ("sends-unfinished-jobs", AGENT_EVENTS, "\tc.open = true\n\tfor _, job := range a.opts.Jobs.All() {", "\tc.open = true\n\tfor _, job := range a.opts.Jobs.All()[:0] {", "TestTheEventsOfASession"),
    ("sends-after-what-it-is-asked", AGENT_EVENTS, "\tc.send(job, p.After)\n", "\tc.send(job, 0)\n", "TestTheEventsOfASession"),
    ("one-sender-for-a-job", AGENT_EVENTS, "\tif stop := c.senders[p.JobID]; stop != nil {\n\t\tstop()\n\t}\n", "", "TestTheEventsOfASession"),
    ("hello-can-be-sent", AGENT_MAIN, "if !agentprotocol.ValidWorkspaceName(snap.Workspace) {", "if false {", "TestAWorkspaceNoMessageCanNameKeepsNoneFromTheController"),
    # What fits a message.
    ("a-payload-fits", RUN, "if compact.Len() > agentprotocol.MaxValue {", "if false {", "TestAPayloadFitsAMessageToTheController"),
    ("a-line-fits", RUN, "if i > maxLogText || i < 0 && len(w.buf) > maxLogText {", "if false {", "TestALineOfAnyLengthReachesTheController", AGENT),
    ("a-line-is-cut-between-characters", RUN, "for cut > maxLogText-utf8.UTFMax && !utf8.RuneStart(w.buf[cut]) {", "for false && !utf8.RuneStart(w.buf[cut]) {", "TestALongLineComesInParts"),
    ("times-of-events", ENGINE, "Event{ID: int64(len(j.events)) + 1, At: at,", "Event{ID: int64(len(j.events)) + 1, At: j.created,", "TestAnEventHasTheTimeItHappened"),
    # The controller: the table of a job.
    ("shown-with-its-first-event", COMMANDS, "\tshown, _ := job.view()\n\treturn job, shown\n", "\treturn job, true\n", "TestALostStartRunsOnce"),
    ("listed-with-its-first-event", COMMANDS, "snap.LastEventID > 0 {\n\t\t\tout", "true {\n\t\t\tout", "TestALostStartRunsOnce"),
    ("takes-the-next-event-alone", COPY, "{ return !j.ended && id == int64(len(j.events))+1 }", "{ return !j.ended && id > int64(len(j.events)) }", "TestTheCopyTakesTheNextEventAlone"),
    ("a-command-is-sent-again", COMMANDS, "if !errors.Is(err, agentsession.ErrEnded) {\n\t\t\treturn result, err", "if true {\n\t\t\treturn result, err", "TestALostStartRunsOnce"),
    ("only-to-the-same-process", COMMANDS, "\t\tif s.Hello().ProcessID != job.process {\n\t\t\tc.lose(job)\n\t\t\treturn none, errRestarted\n\t\t}\n", "", "TestAJobOfAnAgentThatRestartedFails"),
    ("an-answer-only-to-the-same-process", COMMANDS, "\t\tif s.Hello().ProcessID != job.process {\n\t\t\tc.lose(job)\n\t\t\treturn none, errRestarted\n\t\t}\n", "", "TestARequestAboutAJobOfAGoneProcessIsRefused"),
    ("another-process-ends-its-jobs", SESSIONS, "if job.host == host && job.process != hello.ProcessID {", "if false && job.host == host {", "TestAJobOfAnAgentThatRestartedFails"),
    ("asks-for-the-events-it-lacks", SESSIONS, "\t\tif after >= known.LastEventID {\n", "\t\tif true {\n", "TestTheStreamGoesOnAcrossACut"),
    ("a-restarted-controller-asks-too", SESSIONS, "\t\tif after >= known.LastEventID {\n", "\t\tif after == 0 || after >= known.LastEventID {\n", "TestARestartedControllerGetsTheJobsBack"),
    ("an-unknown-end-is-not-shown", COPY, "case j.over && len(j.events) == 0:", "case false:", "TestAJobNothingIsKnownOfIsNotShown"),
    ("only-its-own-hosts-jobs", COPY, "if job.host != s.Host() || job.process != s.Hello().ProcessID {", "if false {", "TestTheEventsOfAnotherHostsJobAreLeftOut"),
    ("only-its-own-workspaces", COPY, "if c.opts.HostOf(workspace) != s.Host() {", "if false {", "TestTheEventsOfAnotherHostsJobAreLeftOut"),
    ("a-command-outlives-its-request", COMMANDS, "\tif !c.spawn(func() { c.command(job, s, start) }) {\n", "\tif _, err := agentsession.Call(ctx, s, start); err != nil {\n\t\treturn nil, err\n\t}\n\tif false {\n", "TestARequestThatEndsLeavesItsCommand"),
    ("one-cancellation-at-a-time", COMMANDS, "\tif busy {\n\t\treturn ErrNotWaiting", "\tif busy && false {\n\t\treturn ErrNotWaiting", "TestOneRequestAtATimeCancelsAJob"),
    ("a-stop-answers-a-start", COMMANDS, "\t\treturn nil, ctx.Err()\n\tcase <-c.ctx.Done():\n\t\treturn nil, ErrOffline\n", "\t\treturn nil, ctx.Err()\n", "TestAStoppedControllerAnswersWhoWaits"),
    ("a-stop-answers-who-awaits-the-host", SESSIONS, "\t\tcase <-c.ctx.Done():\n\t\t\treturn nil, ErrOffline\n", "", "TestAStoppedControllerAnswersWhoWaits"),
    ("nothing-follows-the-end", COPY, "{ return !j.ended && id ==", "{ return id ==", "TestTheCopyTakesTheNextEventAlone"),
    ("offline-before-the-data", COMMANDS, "\tif !ok {\n\t\treturn nil, ErrOffline\n\t}\n\tstart := ", "\tif !ok {\n\t\t_ = c.opts.Data.Update(ctx, func(tx *store.Tx) error { _, err := command.Prepare(tx); return err })\n\t\treturn nil, ErrOffline\n\t}\n\tstart := ", "TestNothingIsRecordedForAHostThatIsAway"),
    # A job's times are its events'.
    ("the-start-is-the-first-events", COPY, "\t\tj.created = event.At\n", "\t\tj.created = time.Now()\n", "TestARestartedControllerGetsTheJobsBack"),
    ("the-end-is-the-results", COPY, "\t\tat := event.At\n", "\t\tat := time.Now()\n", "TestAJobThatEndedWhileTheConnectionWasAwayIsWhole"),
    # What follows from an event.
    ("a-refused-create-is-released", COMMANDS, "\tif err := c.release(job); err != nil {\n\t\tc.opts.Logf(\"menagerie: %v\", err)\n\t}\n\tc.forget(job)", "\tc.forget(job)", "TestTheNameOfACreateIsReleased"),
    ("released-before-the-end-is-shown", COMMANDS, "\t\terr := c.release(job)\n\t\tif c.ctx", "\t\tvar err error\n\t\tdefer func() { _ = c.release(job) }()\n\t\tif c.ctx", "TestTheNameOfACreateIsReleased"),
    ("only-a-create-is-released", COMMANDS, "if job.operation != agentprotocol.OperationCreate {", "if false {", "TestTheNameOfACreateIsReleased"),
    ("a-lost-create-keeps-its-name", COMMANDS, "\tended, unknown := job.lose(time.Now())\n", "\t_ = c.release(job)\n\tended, unknown := job.lose(time.Now())\n", "TestTheNameOfACreateIsReleased"),
    ("applied-after-the-job", COMMANDS, "\tif job.add(event) && event.Type == jobs.EventResult {\n\t\tc.applyTo(job.workspace)\n\t}", "\tjob.add(event)", "TestAQueuedSelectionIsAppliedOnce"),
    ("applied-when-the-host-connects", SESSIONS, "\tc.applyOn(s.Host())\n", "", "TestAQueuedSelectionIsAppliedOnce"),
    ("a-refused-selection-is-not-queued", COMMANDS, "if !busy && !errors.Is(err, ErrOffline) {\n", "if !busy && !errors.Is(err, ErrOffline) {\n\t\t\tif err != nil {\n\t\t\t\tc.queue(workspace)\n\t\t\t}\n", "TestAQueuedSelectionIsAppliedOnce"),
    ("an-alert-once-across-a-restart", COPY, "} else if !first {", "} else if !first && false {", "TestAnAlertIsSentOnceForAJob"),
    ("alerts-are-kept-while-the-agent-knows-the-job", SESSIONS, "c.opts.Data.KeepAlerts(ctx, s.Host(), ids)", "c.opts.Data.KeepAlerts(ctx, s.Host(), nil)", "TestAnAlertIsSentOnceForAJob"),
    ("only-a-failure-is-alerted", COPY, "if j.state.State == jobs.Failed {", "if true {", "TestAnAlertIsSentOnceForAJob"),
    ("waiting-is-no-running-time", COPY, "\t\tif data.State == jobs.Running {\n\t\t\tj.since = event.At\n\t\t}", "\t\tj.since = event.At", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("not-judged-while-the-host-is-away", COPY, "\tj.connected = false\n", "", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("not-judged-before-the-events-came", COPY, "int64(len(j.events)) >= j.awaited && ", "", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("judged-as-the-time-passes", COPY, "\tj.timer = time.AfterFunc(max(left, 0), j.tick)\n", "\t_ = left\n", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("judged-at-each-event", COPY, "\tj.runLocked(event.At)\n", "\tif !j.since.IsZero() {\n\t\tj.total += event.At.Sub(j.since)\n\t}\n", "TestAJobThatRunsForLongIsAlertedOnce"),
    # The API.
    ("a-create-has-its-data-first", REQUESTS, "\tif err := tx.BeginCreateFrom(req.Workspace, template.ID, backups.ID); err != nil {\n\t\treturn nil, err\n\t}\n\tif err := tx.SetCreateSelection(req.Workspace, req.Policies, req.allowed); err != nil {\n\t\treturn nil, selectionError(err)\n\t}\n", "\t_ = backups\n", "TestACreateTakesItsNameBeforeItsHostIsAsked"),
    ("a-name-is-taken-once", REQUESTS, "\tcase exists:\n", "\tcase false && exists:\n", "TestACreateTakesItsNameBeforeItsHostIsAsked"),
    ("a-large-answer-is-refused", ANSWERS, "case errors.Is(err, agentprotocol.ErrTooLarge):", "case false:", "TestTheAnswersOfAnInterview"),
]


def load_prover():
    path = Path(__file__).resolve().parent / "prove-agent-session-guards.py"
    spec = importlib.util.spec_from_file_location("session_guards", path)
    module = importlib.util.module_from_spec(spec)
    sys.dont_write_bytecode = True
    spec.loader.exec_module(module)
    return module


if __name__ == "__main__":
    load_prover().main(MUTANTS, "AGENT_JOB", __doc__)
