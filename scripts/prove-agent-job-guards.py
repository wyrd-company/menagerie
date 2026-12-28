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
ASSIGNMENT = AGENT + "/assignment.go"
LOOKS = AGENT + "/looks.go"
AGENT_EVENTS = AGENT + "/events.go"
AGENT_MAIN = AGENT + "/agent.go"
NAMES = CONTROLLER + "/names.go"
REPORTS = CONTROLLER + "/reports.go"
ALERTS = "backend/internal/alerts"
LIFE = CONTROLLER + "/life.go"
ASSIGNER = CONTROLLER + "/assigner.go"
COPY = CONTROLLER + "/job.go"
CLOCK = CONTROLLER + "/clock.go"
ALERTING = CONTROLLER + "/alerts.go"
WEBHOOK = ALERTS + "/alerts.go"
QUEUE = CONTROLLER + "/policies.go"
COMMANDS = CONTROLLER + "/jobs.go"
SESSIONS = CONTROLLER + "/controller.go"
ENGINE = JOBS + "/jobs.go"
RUN = JOBS + "/run.go"
REQUESTS = API + "/requests.go"
ANSWERS = API + "/answers.go"
SESSION = "backend/internal/agentsession/session.go"
REFUSALS = API + "/refusals.go"
SELECTION = API + "/selection.go"

# The cases made from the table in the package documentation of controller.
TABLE = "TestWhatHappensToAJob"
# The same, of each two things that can happen in turn.
TURN = "TestWhatHappensToAJobInTurn"
RETURNED = "TestTheReturnOfTheRootHasItsPoliciesTried"

# name, file, the text it replaces (once), its replacement, the test it fails,
# and that test's package when it is not the file's.
MUTANTS = [
    # The agent: a start-job is decided once.
    ("a-start-runs-once", AGENT_JOBS, "\tif !c.decided {\n", "\tif true {\n", "TestARepeatedStartIsAnsweredAsTheFirst"),
    ("a-lost-start-runs-once", AGENT_JOBS, "\tif !c.decided {\n", "\tif p.JobID = agentprotocol.NewID(); true {\n", "TestALostStartRunsOnce", CONTROLLER),
    ("a-refusal-is-kept", AGENT_JOBS, "c.decided, c.refusal = true, err", "c.decided, c.refusal = err == nil, err", "TestARepeatedStartIsAnsweredAsTheFirst"),
    ("a-lost-refusal-is-kept", AGENT_JOBS, "c.decided, c.refusal = true, err", "c.decided, c.refusal = err == nil, err", "TestALostRefusalStaysOne", CONTROLLER),
    ("an-interrupted-start-decides-nothing", AGENT_JOBS, "(ctx.Err() != nil || errors.Is(err, errOutdated))", "errors.Is(err, errOutdated)", "TestAStartTheSessionInterruptedIsDecidedAnew"),
    # A job never works from an assignment older than what a job has changed.
    ("an-outdated-assignment-decides-nothing", AGENT_JOBS, "(ctx.Err() != nil || errors.Is(err, errOutdated))", "ctx.Err() != nil", "TestAnOutdatedAssignmentDecidesNothing"),
    ("compares-the-repository", ASSIGNMENT, "case stored != nil && repository(given) != repository(*stored):", "case false:", "TestAnOutdatedAssignmentDecidesNothing"),
    ("compares-the-applied-version", ASSIGNMENT, "case record != nil && given.Template != nil && older(", "case false && older(", "TestAnOutdatedAssignmentDecidesNothing"),
    ("compares-the-selection", ASSIGNMENT, "case stored != nil && given.SelectionRevision < stored.SelectionRevision:", "case false:", "TestAnOutdatedAssignmentDecidesNothing"),
    ("compares-the-values", ASSIGNMENT, "\tcase value:\n", "\tcase false && value:\n", "TestAnOutdatedAssignmentDecidesNothing"),
    ("compares-the-key", ASSIGNMENT, "\tcase key:\n", "\tcase false && key:\n", "TestAnOutdatedAssignmentDecidesNothing"),
    ("a-newer-selection-is-not-outdated", ASSIGNMENT, "given.SelectionRevision < stored.SelectionRevision", "given.SelectionRevision != stored.SelectionRevision", "TestAnOutdatedAssignmentDecidesNothing"),
    ("an-assignment-holds-as-the-slot-is-taken", ENGINE, "if after != nil && m.ended[workspace] != *after {", "if false && after != nil {", "TestAnAssignmentHoldsAsTheJobTakesTheSlot", AGENT),
    ("a-job-rests-on-what-its-caller-found", ENGINE, "if after != nil && m.ended[workspace] != *after {", "if false && after != nil {", "TestAJobRestsOnWhatItsCallerFound"),
    ("a-free-slot-is-taken", ENGINE, "\treturn m.start(nil, id,", "\tended := m.Ended(workspace)\n\treturn m.start(&ended, id,", "TestAFreeSlotIsTaken"),
    ("an-assignment-that-cannot-be-read-decides-nothing", LOOKS, "\terr := retry.Until(ctx, l.a.logged(\"reading what the host holds for workspace \"+workspace), ", "\terr := func(do func(context.Context) error) error { return do(ctx) }(", "TestAnAssignmentThatCannotBeReadDecidesNothing"),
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
    ("sends-new-jobs", AGENT_EVENTS, "\tif c.open && c.senders[job.ID()] == nil {\n\t\tc.send(job, 0)\n\t}", "", "TestTheEventsOfASession"),
    ("a-job-has-one-sender", AGENT_EVENTS, "if c.open && c.senders[job.ID()] == nil {", "if c.open {", "TestAJobHasOneSender"),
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
    ("a-refusal-ends-the-command", LIFE, "\tcase cannotBeSent, isRefused:\n\t\tif !s.known() {", "\tcase cannotBeSent, isRefused:\n\t\tif false {", TABLE),
    ("a-hello-tells-of-a-job", LIFE, "\t\t\treturn told\n", "\t\t\treturn toldEnded\n", TABLE),
    ("a-hello-tells-of-an-end", LIFE, "if s == gone || s == told {", "if s == gone {", TABLE),
    ("a-command-outlives-a-hello-of-its-end", LIFE, "if s == gone || s == told {", "if s == gone || s == told || s == sent {", "TestAStartIsAnsweredWhenItsJobEndedUnseen"),
    ("nothing-is-said-of-an-unseen-end", LIFE, "if s == gone || s == toldEnded {", "if s == gone {", TABLE),
    ("a-restart-ends-a-job", LIFE, "\t\treturn ended\n\tcase losesHost:\n", "\t\treturn s\n\tcase losesHost:\n", TABLE),
    ("an-event-leaves-a-cancelled-job", LIFE, "\tcase getsEvent:\n\t\tif !s.known() {", "\tcase getsEvent:\n\t\tif true {", TABLE),
    ("a-cancelled-job-has-ended-so", LIFE, "\tif s == cancelled {\n\t\treturn jobs.ResultData", "\tif false {\n\t\treturn jobs.ResultData", TABLE),
    ("takes-the-next-event-alone", LIFE, "x.event.ID != job.next()", "x.event.ID < job.next()", TABLE),
    ("another-process-ends-the-jobs", SESSIONS, "job.host == host && job.process != p.process", "false && job.host == host", TABLE),
    ("a-start-is-asked-for-as-it-is-listed", COMMANDS, "\t// This also puts it in the list.\n", "\tc.mu.Lock()\n\tc.jobs[job.id] = job\n\tc.mu.Unlock()\n", "TestARestartFindsNoJobThatIsNotAskedFor"),
    ("a-command-is-sent", LIFE, "\t\ts := job.session\n\t\tc.spawn(func() { c.sendStart(job, s) })\n", "\t\t_ = c.sendStart\n", TURN),
    ("a-request-to-cancel-is-sent", LIFE, "\t\tc.spawn(func() { c.sendCancel(job) })\n", "\t\t_ = c.sendCancel\n", TURN),
    ("a-process-that-is-gone-gets-no-job", COMMANDS, "\tif errors.Is(err, agentsession.ErrNotSent) {\n\t\tc.happen(job, happened{h: isCut})\n\t\treturn\n\t}\n", "", "TestAnAgentThatRestartsWhileItsCommandIsPreparedGetsNone"),
    ("a-replaced-process-settles-its-create", COMMANDS, "\tif errors.Is(err, agentsession.ErrNotSent) {\n\t\tc.happen(job, happened{h: isCut})\n\t\treturn\n\t}\n", "", "TestAnAgentIsReplacedWhileACreateIsAdmitted"),
    # The host of a workspace.
    ("a-host-is-looked-up-until-it-is-found", SESSIONS, "\terr := retry.Until(ctx, c.logged(\"finding the host of workspace \"+name), ", "\t_ = retry.Until\n\terr := func(do func(context.Context) error) error { return do(ctx) }(", "TestAWorkspacesHostIsLookedUpUntilItIsFound"),
    ("a-workspace-that-is-gone-is-its-hosts", SESSIONS, "(on == host || on == \"\")", "on == host", "TestAWorkspacesHostIsLookedUpUntilItIsFound"),
    ("a-command-needs-its-workspaces-host", COMMANDS, "\tif err != nil {\n\t\tc.happen(job, happened{h: cannotBeSent, refusal: err})\n\t\treturn job\n\t}\n\ts, open", "\t_ = err\n\ts, open", "TestAWorkspacesHostIsLookedUpUntilItIsFound"),
    # A cancellation needs the agent's word and the job's end, in either order.
    ("an-end-does-not-answer-a-cancellation", LIFE, "\t\tif s == cancelling {\n\t\t\treturn unanswered\n", "\t\tif false {\n\t\t\treturn unanswered\n", "TestAnInterviewThatEndedByItselfIsNotCancelled"),
    ("the-end-comes-before-the-reply", LIFE, "\t\tif s == cancelling {\n\t\t\treturn unanswered\n", "\t\tif false {\n\t\t\treturn unanswered\n", TABLE),
    ("a-reply-to-a-cancellation-counts", LIFE, "\t\tif s == cancelling {\n\t\t\treturn cancelled\n", "\t\tif false {\n\t\t\treturn cancelled\n", "TestACancelIsAnsweredAsItsJobEnds"),
    ("a-refused-cancellation-leaves-the-job", LIFE, "\t\tif s == cancelling {\n\t\t\treturn shown\n", "\t\tif false {\n\t\t\treturn shown\n", TABLE),
    ("an-end-alone-is-no-cancellation", LIFE, "&& (from == cancelled || x.h == saysCancelled):", "&& (true || from == cancelled):", TABLE),
    ("a-failed-job-was-not-cancelled", LIFE, "case j.view.State == jobs.Ended && (", "case (", TABLE),
    ("a-refusal-to-cancel-is-told", LIFE, "\tcase x.h == refusesCancel:\n\t\treturn x.refusal\n", "", TABLE),
    ("one-cancellation-at-a-time", LIFE, "(s != cancelling || h == isToCancel)", "s != cancelling", "TestOneRequestAtATimeCancelsAJob"),
    ("a-job-that-is-cancelled-can-be-answered", LIFE, "(s != cancelling || h == isToCancel)", "true", TABLE),
    ("what-is-not-shown-cannot-be-asked", LIFE, "\tcase !s.known():\n\t\treturn ErrNoJob\n", "", TABLE),
    ("a-host-that-is-away-is-not-asked", LIFE, "\tcase away:\n\t\treturn ErrOffline\n", "", TABLE),
    # The name of a create.
    ("a-refused-create-is-released", LIFE, "h == isRefused && !s.known() || ", "", TABLE),
    ("an-ended-create-is-released", LIFE, "h == getsEnd || h == getsResult || ", "", TABLE),
    ("a-cancelled-create-is-released", LIFE, " || h == restarts && s == cancelled", "", TABLE),
    ("a-lost-create-keeps-its-name", LIFE, "h == restarts && s == cancelled", "h == restarts", TABLE),
    ("a-create-releases-its-own-name", NAMES, "\tcase x.host == \"\" && create.Job != x.job:\n", "\tcase false:\n", TABLE),
    ("an-earlier-create-leaves-a-later-one", NAMES, "\tcase x.host == \"\" && create.Job != x.job:\n", "\tcase false:\n", "TestAnEarlierCreateLeavesTheNameToALaterOne"),
    ("a-create-of-an-earlier-release-is-nobodys", NAMES, "create.Workspace != \"\" && create.Process != x.process", "create.Process != \"\" && create.Process != x.process", "TestACreateOfAnEarlierReleaseIsSettledByTheFirstInventory"),
    ("released-before-the-end-is-shown", LIFE, "\t\tif before != nil {\n\t\t\tc.hold(job, x, before)\n\t\t\treturn true\n\t\t}\n", "\t\t_ = before\n", TABLE),
    ("a-busy-database-keeps-no-name", REPORTS, "\t\tif err := retry.Until(r.c.ctx, r.c.logged(change.what), ", "\t\t_ = retry.Until\n\t\tif err := func(do func(context.Context) error) error { return do(r.c.ctx) }(", TABLE),
    ("what-follows-waits-behind-the-release", LIFE, "\tif job.held != nil {\n", "\tif false {\n", TURN),
    # Commands.
    ("a-command-outlives-who-sent-it", COMMANDS, "\tif err := c.settled(ctx, job); err != nil {\n\t\treturn nil, err\n\t}\n", "\tif err := c.settled(ctx, job); err != nil {\n\t\tjob.mu.Lock()\n\t\tdefer job.mu.Unlock()\n\t\tc.forget(job)\n\t\treturn nil, err\n\t}\n", TABLE),
    ("a-command-is-sent-again", COMMANDS, "if !errors.Is(err, agentsession.ErrEnded) && !errors.Is(err, agentsession.ErrNotSent) {", "if true {", "TestACommandOnASessionThatEndsIsNotLost"),
    ("a-lost-command-is-sent-again", COMMANDS, "\tif errors.Is(err, agentsession.ErrEnded) {\n", "\tif false {\n", "TestALostStartRunsOnce"),
    ("an-answer-only-to-the-same-process", COMMANDS, "\t\tif s.Hello().ProcessID != job.process {\n", "\t\tif false {\n", "TestARequestAboutAJobOfAGoneProcessIsRefused"),
    ("a-command-has-the-present-assignment", COMMANDS, "\tsend := func(on *agentsession.Session) (none agentprotocol.StartJobResult, err error) {\n\t\ts = on\n\t\tstart := agentprotocol.StartJob{JobID: job.id, Operation: job.operation, Parameters: job.parameters}\n\t\tif job.operation == agentprotocol.OperationRemoveCopy {\n\t\t\tstart.Assignment, err = c.copyOn(job.host, job.workspace)\n\t\t} else {\n\t\t\tstart.Assignment, err = c.present(job.workspace)\n\t\t}\n", "\tfirst, unread := c.present(job.workspace)\n\tsend := func(on *agentsession.Session) (none agentprotocol.StartJobResult, err error) {\n\t\ts = on\n\t\tstart := agentprotocol.StartJob{JobID: job.id, Operation: job.operation, Parameters: job.parameters}\n\t\tstart.Assignment, err = first, unread\n", "TestARepeatedCommandHasThePresentAssignment"),
    ("an-outdated-command-is-sent-again", COMMANDS, "refused.Kind == agentprotocol.KindAssignmentOutdated && job.again():", "refused.Kind == \"\" && job.again():", TABLE),
    ("it-is-sent-each-time", LIFE, "\t\t\t\t\tc.sendStart(job, x.session)\n", "", "TestARepeatedCommandHasThePresentAssignment"),
    ("a-busy-database-delays-a-command", COMMANDS, "\tif err := retry.Until(c.ctx, c.logged(\"reading the assignment", "\t_ = retry.Until\n\tonce := func(ctx context.Context, _ func(error), do func(context.Context) error) error { return do(ctx) }\n\tif err := once(c.ctx, c.logged(\"reading the assignment", "TestACommandWaitsForItsAssignment"),
    ("a-busy-job-can-be-opened", COMMANDS, "\t\tif err := c.settled(ctx, holder); err != nil {\n\t\t\treturn err\n\t\t}\n\t\tif _, known := holder.look(); known {\n\t\t\treturn refusal\n\t\t}\n", "\t\treturn refusal\n", "TestTheJobThatKeepsAWorkspaceBusyCanBeOpened"),
    ("no-id-that-cannot-be-opened", COMMANDS, "if _, known := holder.look(); known {", "if true {", TABLE),
    ("a-stop-answers-who-waits", COMMANDS, "\tcase <-c.ctx.Done():\n\t\terr = ErrOffline\n", "", TABLE),
    ("a-stop-answers-who-awaits-the-host", SESSIONS, "\t\tcase <-c.ctx.Done():\n\t\t\treturn nil, ErrOffline\n", "", "TestAStoppedControllerAnswersWhoWaits"),
    ("offline-before-the-data", COMMANDS, "\tif !open {\n", "\tif !open {\n\t\t_ = c.opts.Data.Update(ctx, func(tx *store.Tx) error { _, err := command.Prepare(tx, store.Create{Workspace: job.workspace, Host: host, Job: job.id}); return err })\n", "TestNothingIsRecordedForAHostThatIsAway"),
    ("asks-for-the-events-it-lacks", SESSIONS, "\t\tif !lacks {\n", "\t\tif after >= 0 || !lacks {\n", "TestTheStreamGoesOnAcrossACut"),
    ("a-restarted-controller-asks-too", SESSIONS, "\t\tif !lacks {\n", "\t\tif after == 0 || !lacks {\n", "TestARestartedControllerGetsTheJobsBack"),
    ("only-its-own-hosts-jobs", SESSIONS, "if job == nil || job.host != host || job.process != process {", "if false {", "TestTheEventsOfAnotherHostsJobAreLeftOut"),
    ("only-its-own-workspaces", SESSIONS, "operation == agentprotocol.OperationRemoveCopy || agentprotocol.HostBegins(operation) && p != nil && p.offered || c.holds(ctx, host, workspace)", "p == nil || p != nil", "TestTheEventsOfAnotherHostsJobAreLeftOut"),
    # What the API says of a job is of one moment.
    ("shown-with-its-first-event", COMMANDS, "\t_, known := job.look()\n\treturn job, known\n", "\t_, _ = job.look()\n\treturn job, true\n", "TestALostStartRunsOnce"),
    ("the-active-job-has-not-ended", COMMANDS, "known && !snap.State.Terminal() &&", "known &&", "TestAJobIsShownAsItsAgentHasIt"),
    ("the-active-job-is-read-once", COMMANDS, "active, ok = snap, true", "active, ok = job.Snapshot(), true", "TestTheActiveJobIsUnfinished"),
    ("the-active-job-is-looked-for-in-its-workspace", COMMANDS, "return job.host == host && job.workspace == workspace", "return true", "TestTheActiveJobIsLookedForInItsWorkspaceAlone"),
    ("the-newest-job-is-the-active-one", COMMANDS, "b.CreatedAt.Compare(a.CreatedAt)", "a.CreatedAt.Compare(b.CreatedAt)", "TestTheNewestUnfinishedJobIsTheActiveOne"),
    # What is queued.
    ("policies-are-tried-after-a-job", LIFE, "\tif to.over() && !from.over() || from == toldEnded && to == gone {\n", "\tif from == toldEnded && to == gone {\n", TABLE),
    ("policies-are-tried-when-the-host-connects", SESSIONS, "\tc.policies.tryOn(ctx, s.Host())\n", "", TABLE),
    # What was not sent, and what may have been.
    ("a-command-is-sent-from-its-first-write-on", COMMANDS, "\t\t\tif !c.happen(job, happened{h: isSent}) {\n\t\t\t\treturn errOver\n\t\t\t}\n", "", TABLE),
    ("the-session-decides-that-it-is-sent", COMMANDS, "\t\treturn agentsession.CallIf(c.ctx, s, start, func() error {\n\t\t\tif !c.happen(job, happened{h: isSent}) {", "\t\tsent := c.happen(job, happened{h: isSent})\n\t\treturn agentsession.CallIf(c.ctx, s, start, func() error {\n\t\t\tif !sent {", "TestACommandThatWasNeverSentGoesWithItsSession"),
    ("an-unsent-job-goes-with-its-session", SESSIONS, "\t\tc.happen(job, happened{h: isCut})\n", "\t\t_ = job\n", TABLE),
    ("an-unsent-job-goes-with-its-process", LIFE, "(h == isCut || h == restarts)", "h == isCut", "TestARestartBeforeTheCommandWasSentLeavesNoJob"),
    ("a-sent-job-does-not-go", LIFE, "return s == chosen && (h", "return (s == chosen || s == sent) && (h", TABLE),
    ("an-unsent-create-is-released", LIFE, "h == isRefused && !s.known() || s.unsent(h)", "h == isRefused && !s.known()", TABLE),
    ("an-unsent-policy-change-stays-queued", LIFE, " || from.unsent(x.h) ||\n\t\terrors.As", " ||\n\t\terrors.As", "TestPoliciesAreOwnedUntilTheAgentDecides"),
    ("so-does-one-that-lacks-the-root", LIFE, " && refused.Kind == kindWorkspaceBusy || lacksRoot(x.refusal)\n", " && refused.Kind == kindWorkspaceBusy\n", "TestPoliciesAreOwnedUntilTheAgentDecides"),
    ("which-is-tried-when-the-root-is-back", REPORTS, "\t\t\t\tif m.Host.WorkspaceRootProblem == nil {\n\t\t\t\t\tr.c.spawn(", "\t\t\t\tif false {\n\t\t\t\t\tr.c.spawn(", "TestPoliciesWaitForTheRoot"),
    ("and-not-before", REPORTS, "\t\t\t\tif m.Host.WorkspaceRootProblem == nil {\n\t\t\t\t\tr.c.spawn(", "\t\t\t\tif true {\n\t\t\t\t\tr.c.spawn(", RETURNED),
    ("alone", QUEUE, "q != nil && q.rootless {", "q != nil {", RETURNED),
    ("also-when-it-is-back-before-the-refusal", QUEUE, "q.rootless && q.back {", "false && q.back {", RETURNED),
    ("and-one-whose-job-lost-the-root", LIFE, "x.lostRoot() {\n", "false && x.lostRoot() {\n", RETURNED),
    ("nothing-starts-by-itself-before-the-first-assignments", COMMANDS, "command.Queued && p != nil {", "false && p != nil {", "TestPoliciesWaitForTheFirstAssignments"),
    ("who-waits-for-an-unsent-job-hears-of-the-host", LIFE, "\t\tif from.unsent(x.h) || x.h == losesHost {\n\t\t\tjob.refusal = ErrOffline\n\t\t}\n", "", TABLE),
    ("an-outdated-command-is-unsent-again", LIFE, "\t\tif s == sent {\n\t\t\treturn chosen\n\t\t}\n", "", TABLE),
    ("nothing-is-sent-for-an-ended-job", LIFE, "\tif x.h == isSent && from.over() {\n\t\treturn false\n\t}\n", "", "TestACommandOfAJobThatEndedIsNotSentAgain"),
    ("nothing-is-sent-while-a-name-is-released", LIFE, "\tif job.held != nil && x.h == isSent {\n\t\t// What holds the job ends it.\n\t\treturn false\n\t}\n", "", "TestNothingIsSentForAJobThatEnds"),
    ("an-outdated-reply-as-the-session-ends", LIFE, "\t\t\t\t\tc.sendStart(job, x.session)\n", "\t\t\t\t\tif now, open := c.sessions.Session(job.host); open {\n\t\t\t\t\t\tc.sendStart(job, now)\n\t\t\t\t\t}\n", "TestAnOutdatedReplyComesAsTheSessionEnds"),
    ("a-chosen-command-belongs-to-its-session", COMMANDS, "\tif errors.Is(err, agentsession.ErrNotSent) {\n\t\tc.happen(job, happened{h: isCut})\n\t\treturn\n\t}\n\tif errors.Is(err, agentsession.ErrEnded) {", "\tif errors.Is(err, agentsession.ErrNotSent) || errors.Is(err, agentsession.ErrEnded) {", "TestACreateWhoseSessionEndsAsItIsPreparedReachesNobody"),
    ("a-command-is-not-sent-to-another-process", COMMANDS, "\t\tif s.Hello().ProcessID != job.process {\n", "\t\tif false {\n", "TestACommandOnASessionThatEndsIsNotLost"),
    ("policies-stay-queued-while-busy", LIFE, "refused.Kind == kindWorkspaceBusy", "refused.Kind == \"\"", "TestPoliciesAreOwnedUntilTheAgentDecides"),
    ("policies-stay-queued-while-the-host-is-away", LIFE, "return x.h == cannotBeSent && ", "return false && ", "TestPoliciesAreOwnedUntilTheAgentDecides"),
    ("policies-of-a-workspace-that-is-gone-are-dropped", LIFE, "!errors.Is(x.refusal, workspace.ErrNotFound)", "!errors.Is(nil, workspace.ErrNotFound)", "TestAQueuedSelectionIsAppliedOnce"),
    ("policies-stay-queued-without-their-manager", QUEUE, "\tcase <-ctx.Done():\n", "\tcase <-ctx.Done():\n\t\tc.policies.mu.Lock()\n\t\tdelete(c.policies.queued, workspace)\n\t\tc.policies.mu.Unlock()\n", "TestASelectionStaysQueuedWithoutItsManager"),
    ("decided-policies-are-not-tried-again", QUEUE, "q.wanted, q.tried, q.waiting = false, false, nil", "q.tried, q.waiting = false, nil", "TestPoliciesAreOwnedUntilTheAgentDecides"),
    ("a-slot-that-was-free-too-soon-counts", QUEUE, "\tq.tried = true\n\tif !q.trying {\n", "\tif !q.trying {\n\t\tq.tried = true\n", "TestPoliciesAreOwnedUntilTheAgentDecides"),
    # Alerts.
    ("an-alert-is-raised-once", ALERTING, "\tif c.raised[a] {\n\t\treturn false\n\t}\n", "", "TestAnAlertIsRecordedOnceItWasAttempted"),
    ("the-records-are-read-at-the-start", SESSIONS, "\t\tc.raised[a] = true\n", "\t\t_ = a\n", "TestAReplacedAgentsReplaySendsNoAlertTwice"),
    ("an-alert-sent-before-takes-no-place", SESSIONS, "\t\tc.raised[a] = true\n", "\t\t_ = a\n", "TestAlertsSentBeforeTakeNoPlaceInTheQueue"),
    ("no-start-without-the-records", SESSIONS, "\tif err != nil {\n\t\treturn nil, err\n\t}\n\tfor _, a := range sent {\n", "\t_ = err\n\tfor _, a := range sent {\n", "TestAControllerThatCannotReadItsDataDoesNotStart"),
    ("nothing-is-recorded-before-the-attempt", ALERTING, "\tswitch d.event {\n", "\tattempted(c.ctx)\n\tswitch d.event {\n", "TestAnAlertIsRecordedOnceItWasAttempted"),
    ("a-dropped-alert-is-sent-after-the-restart", ALERTING, "\tswitch d.event {\n", "\tattempted(c.ctx)\n\tswitch d.event {\n", "TestAnAlertNobodyHeardIsSentAfterTheRestart"),
    ("an-alert-that-found-the-queue-full-is-sent-after-the-restart", ALERTING, "\tswitch d.event {\n", "\tattempted(c.ctx)\n\tswitch d.event {\n", "TestAlertsThatFoundTheQueueFullAreSentByTheNextController"),
    ("an-attempt-is-recorded-while-the-controller-stops", ALERTING, "retry.Until(ctx, c.logged(\"recording", "retry.Until(c.ctx, c.logged(\"recording", "TestAnAlertIsRecordedOnceItWasAttempted"),
    ("a-record-ends-with-the-time-it-is-given", ALERTING, "retry.Until(ctx, c.logged(\"recording", "retry.Until(context.WithoutCancel(ctx), c.logged(\"recording", "TestARecordEndsWithTheTimeItIsGiven"),
    ("a-stop-bounds-a-record", WEBHOOK, "a.attempted(w.stop)", "a.attempted(context.Background())", "TestCloseBoundsTheRecordOfAnAttempt"),
    ("a-stop-waits-for-the-records", WEBHOOK, "\tdefer recording.Wait()\n", "", "TestCloseBoundsTheRecordOfAnAttempt"),
    ("a-delivery-does-not-wait-for-a-record", WEBHOOK, "recording.Go(func() { a.attempted(w.stop) })", "a.attempted(w.stop)", "TestABusyDatabaseSendsNoAlertTwice", CONTROLLER),
    ("a-dropped-alert-was-not-attempted", WEBHOOK, "\t\tif w.stop.Err() == nil {\n", "\t\tif true {\n", "TestAnAlertSaysOnceItsDeliveryWasTried"),
    ("the-queue-is-bounded", WEBHOOK, "make(chan queued, QueueSize)", "make(chan queued, 10*QueueSize)", "TestAlertsThatFoundTheQueueFullAreSentByTheNextController", CONTROLLER),
    ("alerts-are-kept-while-the-agent-knows-the-job", SESSIONS, "c.opts.Data.KeepJobs(ctx, s.Host(), s.Key(), s.Hello().ProcessID)", "c.opts.Data.KeepJobs(ctx, s.Host(), s.Key(), \"\")", "TestAnAlertIsRecordedOnceItWasAttempted"),
    ("records-go-with-the-agents-process", SESSIONS, "c.opts.Data.KeepJobs(ctx, s.Host(), s.Key(), s.Hello().ProcessID)", "error(nil)", "TestAnAlertIsRecordedOnceItWasAttempted"),
    ("a-late-record-goes-with-the-next-process", SESSIONS, "c.opts.Data.KeepJobs(ctx, s.Host(), s.Key(), s.Hello().ProcessID)", "error(nil)", "TestARecordThatComesAfterItsAgentWasReplacedIsPrunedByTheNext"),
    ("an-alert-is-remembered-while-the-controller-runs", SESSIONS, "\tif err := c.opts.Data.KeepJobs(ctx, s.Host(), s.Key(), s.Hello().ProcessID); err", "\tc.mu.Lock()\n\tclear(c.raised)\n\tc.mu.Unlock()\n\tif err := c.opts.Data.KeepJobs(ctx, s.Host(), s.Key(), s.Hello().ProcessID); err", "TestAReplacedAgentsHeldResultSendsNoAlertTwice"),
    ("what-a-session-records-as-it-starts-is-of-its-process", LIFE, "c.alert(job.host, job.process, a)", "c.alert(job.host, \"\", a)", "TestWhatIsRecordedAsASessionStartsStays"),
    ("so-is-what-became-of-a-request", ASSIGNER, "Process: process, ", "", "TestWhatIsRecordedAsASessionStartsStays"),
    ("only-a-failure-is-alerted", COPY, "if data.State == jobs.Failed {", "if true {", "TestAnAlertIsSentOnceForAJob"),
    # The time a job ran.
    ("the-start-is-the-first-events", COPY, "\t\tj.created = event.At\n", "\t\tj.created = time.Now()\n", "TestARestartedControllerGetsTheJobsBack"),
    ("the-end-is-the-results", COPY, "\t\tat := event.At\n", "\t\tat := time.Now()\n", "TestAJobThatEndedWhileTheConnectionWasAwayIsWhole"),
    ("an-interval-that-is-over-is-the-agents", COPY, "max(event.At.Sub(j.since), 0)", "time.Since(j.open)", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("an-open-interval-is-the-controllers", COPY, "j.since, j.open = event.At, opened", "j.since, j.open = event.At, event.At", "TestARunningTimeIsOfOneClock"),
    ("a-replayed-interval-began-before-the-hello", CLOCK, "return p.heard.Add(-max(p.said.Sub(event.At), 0))", "return time.Now()", "TestTheTimeOfAnOpenIntervalIsOneClocks"),
    ("the-hello-is-told-by-the-agents-clock", CLOCK, "p.said.Sub(event.At)", "p.heard.Sub(event.At)", "TestTheTimeOfAnOpenIntervalIsOneClocks"),
    ("a-lost-interval-is-not-counted", LIFE, "\t\tjob.since, job.open = time.Time{}, time.Time{}\n", "", "TestTheTimeOfAnOpenIntervalIsOneClocks"),
    ("waiting-is-no-running-time", COPY, "\t\tif data.State == jobs.Running {\n", "\t\tif true {\n", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("not-judged-while-the-host-is-away", SESSIONS, "\tdelete(c.hosts, s.Host())\n", "", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("a-timer-decides-nothing", LIFE, "if x.h == runsLong && job.judged(c.at(job)) {", "if x.h == runsLong {", "TestATimerThatComesAsTheHostGoesDecidesNothing"),
    ("not-judged-before-the-events-came", CLOCK, "int64(len(j.events)) >= p.named[j.id] && ", "", "TestAJobThatRunsForLongIsAlertedOnce"),
    ("a-job-started-on-retry-is-judged", LIFE, "\tc.watch(job)\n", "", "TestAJobThatStartedOnRetryIsWatched"),
    ("judged-at-each-event", COPY, "\t\t\traised = j.warn(j.ran)\n", "", "TestAJobThatRunsForLongIsAlertedOnce"),
    # The API.
    ("a-create-has-its-data-first", REQUESTS, "\tif err := tx.BeginCreate(req.asked, template.ID, backups.ID); err != nil {\n\t\treturn nil, err\n\t}\n\tif err := tx.SetCreateSelection(req.Workspace, req.Policies, req.allowed); err != nil {\n\t\treturn nil, selectionError(err)\n\t}\n", "\t_ = backups\n", "TestACreateTakesItsNameBeforeItsHostIsAsked"),
    ("a-folder-has-its-name-before-it-is-found", REQUESTS, "\tcase there && report.HasFolder() && (on == \"\" || on == req.asked.Host):\n", "\tcase false && there && report.HasFolder():\n", "TestACreateTakesItsNameBeforeItsHostIsAsked"),
    # What is chosen for a workspace is checked against its host's grant.
    ("a-selection-asks-its-own-host", SELECTION, "\thost, err := s.opts.Hosts.WorkspaceHost(r.Context(), name)\n", "\thost, err := s.opts.Hosts.Hosts()[0], error(nil)\n", "TestWorkspacePolicySelectionUsesItsOwnHostsGrant"),
    ("a-create-asks-its-own-host", SELECTION, "s.grantedPolicies(ctx, req.Host)", "s.grantedPolicies(ctx, \"local\")", "TestACreateIsForTheHostThatItNames"),
    ("a-create-needs-its-hosts-answer", SELECTION, "\tif err != nil {\n\t\treturn nil, err\n\t}\n\tif !granted && len(selected) > 0 {\n", "\tif !granted && len(selected) > 0 {\n", "TestAPolicySelectionIsRefusedBeforeAnyJob"),
    ("a-create-needs-wyrwood-to-choose", SELECTION, "\tif !granted && len(selected) > 0 {\n", "\tif false && !granted {\n", "TestAPolicySelectionIsRefusedBeforeAnyJob"),
    ("a-saved-selection-needs-wyrwood", SELECTION, "\tif !granted {\n", "\tif false && !granted {\n", "TestAPolicySelectionIsRefusedBeforeAnyJob"),
    ("a-grant-that-cannot-be-read-is-unavailable", REFUSALS, "\t\"wyrwood-unavailable\":      http.StatusServiceUnavailable,\n", "", "TestAPolicySelectionIsRefusedBeforeAnyJob"),
    ("a-host-request-waits-for-no-job", SESSION, "\ts.answers.Go(func() {\n", "\tfunc(answer func()) { s.mu.Unlock(); defer s.mu.Lock(); answer() }(func() {\n", "TestAJobAndAHostRequestShareASession", API),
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
