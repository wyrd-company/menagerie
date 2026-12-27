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
STORE = "backend/internal/store"
ALERTS = "backend/internal/alerts"
LIFE = CONTROLLER + "/life.go"
COPY = CONTROLLER + "/job.go"
CLOCK = CONTROLLER + "/clock.go"
QUEUE = CONTROLLER + "/policies.go"
COMMANDS = CONTROLLER + "/jobs.go"
SESSIONS = CONTROLLER + "/controller.go"
ENGINE = JOBS + "/jobs.go"
RUN = JOBS + "/run.go"
REQUESTS = API + "/requests.go"
ANSWERS = API + "/answers.go"

# The cases made from the table in the package documentation of controller.
TABLE = "TestWhatHappensToAJob"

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
    # The controller: each rule of the table.
    ("a-refusal-ends-the-command", LIFE, "\tcase h == isRefused && s == asked:\n\t\treturn gone", "\tcase h == isRefused && s == asked:\n\t\treturn asked", TABLE),
    ("a-hello-tells-of-a-job", LIFE, "\tcase h == isNamed && s == gone:\n\t\treturn told", "\tcase h == isNamed && s == gone:\n\t\treturn toldEnded", TABLE),
    ("a-hello-tells-of-an-end", LIFE, "(s == gone || s == told)", "s == gone", TABLE),
    ("a-command-outlives-a-hello-of-its-end", LIFE, "(s == gone || s == told)", "(s == gone || s == told || s == asked)", "TestAStartIsAnsweredWhenItsJobEndedUnseen"),
    ("nothing-is-said-of-an-unseen-end", LIFE, "\tcase h == restarts && s == toldEnded:\n\t\treturn gone", "\tcase false:\n\t\treturn gone", TABLE),
    ("a-restart-ends-a-job", LIFE, "\tcase h == restarts && s != gone:\n\t\treturn ended", "\tcase false:\n\t\treturn ended", TABLE),
    ("an-event-leaves-a-cancelled-job", LIFE, "case h == getsEvent && s != cancelled:", "case h == getsEvent:", TABLE),
    ("a-cancelled-job-has-ended-so", LIFE, "\tif s == cancelled {\n", "\tif false {\n", TABLE),
    ("the-reply-to-a-cancel-counts", LIFE, "case h == saysCancelled && s == shown:", "case false:", "TestACancelIsAnsweredAsItsJobEnds"),
    ("takes-the-next-event-alone", LIFE, "event.ID != next {", "event.ID < next {", TABLE),
    ("a-refused-create-is-released", LIFE, "return h == isRefused || h == getsResult", "return h == getsResult", TABLE),
    ("an-ended-create-is-released", LIFE, "return h == isRefused || h == getsResult", "return h == isRefused", TABLE),
    ("a-cancelled-create-is-released", LIFE, " || h == restarts && s == cancelled", "", TABLE),
    ("a-lost-create-keeps-its-name", LIFE, "h == restarts && s == cancelled", "h == restarts", TABLE),
    ("a-create-releases-its-own-name", STORE + "/workspaces.go", "` AND created_by IS ?`", "` AND (1 OR created_by IS ?)`", TABLE, CONTROLLER),
    ("an-earlier-create-leaves-a-later-one", STORE + "/workspaces.go", "` AND created_by IS ?`", "` AND (1 OR created_by IS ?)`", "TestAnEarlierCreateLeavesTheNameToALaterOne", CONTROLLER),
    ("a-create-marks-its-own-folder", STORE + "/workspaces.go", "WHERE name = ? AND created_by IS ?`, name", "WHERE name = ? AND (1 OR created_by IS ?)`, name", "TestACreateEndsOnlyItsOwnData"),
    ("released-before-the-end-is-shown", LIFE, "\t\tif unreleased = c.release(job); unreleased != nil {\n", "\t\tdefer func() { _ = c.release(job) }()\n\t\tif unreleased != nil {\n", "TestTheNameOfACreateIsReleased"),
    ("policies-are-tried-after-a-job", LIFE, "\tif from != to && (to == ended ||", "\tif false && (to == ended ||", TABLE),
    ("policies-are-tried-when-the-host-connects", SESSIONS, "\tc.policies.tryOn(s.Host())\n", "", TABLE),
    ("another-process-ends-the-jobs", SESSIONS, "\t\tif job.process != p.process {\n", "\t\tif false {\n", TABLE),
    ("a-process-that-is-gone-gets-no-job", SESSIONS, "p != nil && p.process != job.process {\n\t\treturn job, false", "false && p.process != job.process {\n\t\treturn job, false", "TestAnAgentThatRestartsWhileItsCommandIsPreparedGetsNone"),
    ("a-command-outlives-who-sent-it", COMMANDS, "\tcase <-ctx.Done():\n\t\treturn ctx.Err()\n\tcase <-c.ctx.Done():\n\t\treturn ErrOffline\n\t}\n}\n\n// ask", "\tcase <-ctx.Done():\n\t\tc.forget(job)\n\t\treturn ctx.Err()\n\tcase <-c.ctx.Done():\n\t\treturn ErrOffline\n\t}\n}\n\n// ask", TABLE),
    ("a-command-is-sent-again", COMMANDS, "if !errors.Is(err, agentsession.ErrEnded) {\n\t\t\treturn result, err", "if true {\n\t\t\treturn result, err", "TestALostStartRunsOnce"),
    ("only-to-the-same-process", COMMANDS, "\t\tif s.Hello().ProcessID != job.process {\n", "\t\tif false {\n", "TestAJobOfAnAgentThatRestartedFails"),
    ("an-answer-only-to-the-same-process", COMMANDS, "\t\tif s.Hello().ProcessID != job.process {\n", "\t\tif false {\n", "TestARequestAboutAJobOfAGoneProcessIsRefused"),
    ("a-busy-job-can-be-opened", COMMANDS, "\tif err := c.settled(ctx, holder); err != nil {\n\t\treturn err\n\t}\n", "\t_ = holder\n", "TestTheJobThatKeepsAWorkspaceBusyCanBeOpened"),
    ("no-id-that-cannot-be-opened", COMMANDS, "if in, _ := holder.at(); in == gone {", "if false {", TABLE),
    ("one-cancellation-at-a-time", COMMANDS, "(j.cancelling || j.state != shown)", "j.state != shown", "TestOneRequestAtATimeCancelsAJob"),
    ("a-failed-job-was-not-cancelled", COMMANDS, "if j.view.State != jobs.Ended {", "if false {", TABLE),
    ("a-cancel-tells-of-a-reserved-name", COMMANDS, "\treturn j.unreleased\n", "\treturn nil\n", "TestACancelSaysThatTheNameIsStillReserved"),
    ("a-stop-answers-a-start", COMMANDS, "\t\treturn ctx.Err()\n\tcase <-c.ctx.Done():\n\t\treturn ErrOffline\n\t}\n}\n\n// ask", "\t\treturn ctx.Err()\n\t}\n}\n\n// ask", TABLE),
    ("a-stop-answers-who-awaits-the-host", SESSIONS, "\t\tcase <-c.ctx.Done():\n\t\t\treturn nil, ErrOffline\n", "", "TestAStoppedControllerAnswersWhoWaits"),
    ("offline-before-the-data", COMMANDS, "\tif !ok {\n\t\treturn nil, ErrOffline\n\t}\n\tstart := ", "\tif !ok {\n\t\t_ = c.opts.Data.Update(ctx, func(tx *store.Tx) error { _, err := command.Prepare(tx, agentprotocol.NewID()); return err })\n\t\treturn nil, ErrOffline\n\t}\n\tstart := ", "TestNothingIsRecordedForAHostThatIsAway"),
    ("shown-with-its-first-event", COMMANDS, "\treturn job, in.known()\n", "\treturn job, in != gone\n", "TestALostStartRunsOnce"),
    ("asks-for-the-events-it-lacks", SESSIONS, "\t\tif next > named.LastEventID {\n", "\t\tif true {\n", "TestTheStreamGoesOnAcrossACut"),
    ("a-restarted-controller-asks-too", SESSIONS, "\t\tif next > named.LastEventID {\n", "\t\tif next == 1 || next > named.LastEventID {\n", "TestARestartedControllerGetsTheJobsBack"),
    ("only-its-own-hosts-jobs", SESSIONS, "if job.host != s.Host() || job.process != s.Hello().ProcessID {", "if false {", "TestTheEventsOfAnotherHostsJobAreLeftOut"),
    ("only-its-own-workspaces", SESSIONS, "if c.opts.HostOf(workspace) != s.Host() {", "if false {", "TestTheEventsOfAnotherHostsJobAreLeftOut"),
    ("the-newest-job-is-the-active-one", COMMANDS, "if snap := job.Snapshot(); !ok || snap.CreatedAt.After(active.CreatedAt) {", "if snap := job.Snapshot(); !ok || snap.CreatedAt.Before(active.CreatedAt) {", "TestTheNewestUnfinishedJobIsTheActiveOne"),
    # What is queued.
    ("policies-stay-queued-while-busy", QUEUE, " || errors.As(err, &refused) && refused.Kind == \"workspace-busy\"", " || errors.As(err, &refused) && refused.Kind == \"\"", "TestPoliciesAreOwnedUntilTheAgentDecides"),
    ("policies-stay-queued-without-their-manager", QUEUE, "\tcase <-ctx.Done():\n", "\tcase <-ctx.Done():\n\t\tc.policies.mu.Lock()\n\t\tdelete(c.policies.queued, workspace)\n\t\tc.policies.mu.Unlock()\n", "TestASelectionStaysQueuedWithoutItsManager"),
    ("decided-policies-are-not-tried-again", QUEUE, "q.wanted, q.tried, q.waiting = false, false, nil", "q.tried, q.waiting = false, nil", "TestPoliciesAreOwnedUntilTheAgentDecides"),
    ("a-slot-that-was-free-too-soon-counts", QUEUE, "\tq.tried = true\n\tif !q.trying {\n", "\tif !q.trying {\n\t\tq.tried = true\n", "TestPoliciesAreOwnedUntilTheAgentDecides"),
    # Alerts.
    ("an-attempted-alert-is-not-sent-again", LIFE, "\tcase sent:\n\t\treturn\n", "\tcase false:\n\t\treturn\n", "TestAnAlertIsRecordedOnceItWasAttempted"),
    ("nothing-is-recorded-before-the-attempt", LIFE, "\tswitch a.event {\n", "\tattempted()\n\tswitch a.event {\n", "TestAnAlertIsRecordedOnceItWasAttempted"),
    ("a-dropped-alert-is-sent-after-the-restart", LIFE, "\tswitch a.event {\n", "\tattempted()\n\tswitch a.event {\n", "TestAnAlertNobodyHeardIsSentAfterTheRestart"),
    ("an-attempt-is-recorded-while-the-controller-stops", LIFE, "context.WithoutCancel(c.ctx)", "c.ctx", "TestAnAlertIsRecordedOnceItWasAttempted"),
    ("alerts-are-kept-while-the-agent-knows-the-job", SESSIONS, "c.opts.Data.KeepAlerts(ctx, s.Host(), ids)", "c.opts.Data.KeepAlerts(ctx, s.Host(), nil)", "TestAnAlertIsRecordedOnceItWasAttempted"),
    ("alerts-are-forgotten-with-the-agents-process", SESSIONS, "c.opts.Data.KeepAlerts(ctx, s.Host(), ids)", "error(nil)", "TestAnAlertIsRecordedOnceItWasAttempted"),
    ("only-a-failure-is-alerted", COPY, "if data.State == jobs.Failed {", "if true {", "TestAnAlertIsSentOnceForAJob"),
    ("a-dropped-alert-was-not-attempted", ALERTS + "/alerts.go", "\t\t\terr = w.deliver(a.body)\n\t\t\ta.attempted()\n\t\t}\n", "\t\t\terr = w.deliver(a.body)\n\t\t}\n\t\ta.attempted()\n", "TestAnAlertSaysOnceItsDeliveryWasTried"),
    # The time a job ran.
    ("the-start-is-the-first-events", COPY, "\t\tj.created = event.At\n", "\t\tj.created = time.Now()\n", "TestARestartedControllerGetsTheJobsBack"),
    ("the-end-is-the-results", COPY, "\t\tat := event.At\n", "\t\tat := time.Now()\n", "TestAJobThatEndedWhileTheConnectionWasAwayIsWhole"),
    ("an-interval-that-is-over-is-the-agents", COPY, "max(event.At.Sub(j.since), 0)", "time.Since(j.open)", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("an-open-interval-is-the-controllers", COPY, "j.since, j.open = event.At, opened", "j.since, j.open = event.At, event.At", "TestARunningTimeIsOfOneClock"),
    ("a-replayed-interval-began-before-the-hello", CLOCK, "return p.heard.Add(-max(p.said.Sub(event.At), 0))", "return time.Now()", "TestTheTimeOfAnOpenIntervalIsOneClocks"),
    ("the-hello-is-told-by-the-agents-clock", CLOCK, "p.said.Sub(event.At)", "p.heard.Sub(event.At)", "TestTheTimeOfAnOpenIntervalIsOneClocks"),
    ("a-lost-interval-is-not-counted", LIFE, "\t\tjob.stand()\n", "", "TestTheTimeOfAnOpenIntervalIsOneClocks"),
    ("waiting-is-no-running-time", COPY, "\t\tif data.State == jobs.Running {\n", "\t\tif true {\n", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("not-judged-while-the-host-is-away", SESSIONS, "\tdelete(c.hosts, s.Host())\n", "", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("not-judged-before-the-events-came", CLOCK, "int64(len(j.events)) >= p.named[j.id] && ", "", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("judged-when-the-host-returns", SESSIONS, "\tfor _, job := range c.of(host) {\n\t\tc.watch(job)\n\t}\n", "", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("a-job-started-on-retry-is-judged", LIFE, "\tc.watch(job)\n", "", "TestAJobThatStartedOnRetryIsWatched"),
    ("judged-at-each-event", COPY, "\t\t\traised = append(raised, j.warnLocked(j.ran)...)\n", "", "TestAJobThatRunsForLongIsAlertedOnce"),
    # The API.
    ("a-create-has-its-data-first", REQUESTS, "\tif err := tx.BeginCreateFrom(req.Workspace, req.job, template.ID, backups.ID); err != nil {\n\t\treturn nil, err\n\t}\n\tif err := tx.SetCreateSelection(req.Workspace, req.Policies, req.allowed); err != nil {\n\t\treturn nil, selectionError(err)\n\t}\n", "\t_ = backups\n", "TestACreateTakesItsNameBeforeItsHostIsAsked"),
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
