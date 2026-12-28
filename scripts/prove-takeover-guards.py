#!/usr/bin/env python3
"""Prove the guards of a takeover with compiling Go mutants.

Run from any directory:
  python3 scripts/prove-takeover-guards.py --report report.json
Each mutant breaks one promise about an install that becomes the agent of
another controller, or about the removal of a folder whose name another host's
workspace has, as scripts/prove-agent-session-guards.py describes. The sources
are not changed.
"""
import importlib.util
from pathlib import Path
import sys

START = "backend/internal/firststart"
CONTROLLER = "backend/internal/controller"
AGENT = "backend/internal/agent"
PROVISIONING = "backend/internal/provisioning"
API = "backend/internal/api"
HANDS = START + "/handover.go"
RUNS = START + "/firststart.go"
TAKES = CONTROLLER + "/takeover.go"
SESSIONS = CONTROLLER + "/controller.go"
COMMANDS = CONTROLLER + "/jobs.go"
OFFERS = AGENT + "/handover.go"
EVENTS = AGENT + "/events.go"
STORED = "backend/internal/agentstore/offer.go"
DATA = "backend/internal/store/takeover.go"
COPY = PROVISIONING + "/copy.go"

WALK = "TestATakeoverStoppedAtAnyStepCompletes"
STOPS = "TestAnAgentAloneStopsWhereSomethingWouldBeLost"
BACK = "TestAnInstallThatWasTakenOverCanGoBack"
RULES = "TestWhatAControllerTakesOfAnOffer"
NAMES = "TestAnOfferWaitsForAManagerWhenANameIsTaken"
CREDENTIALS = "TestAnOfferWaitsForACredential"
ALONE = "TestAHostThatWaitsIsLeftAlone"
ONCE = "TestAnOfferIsTakenOnce"
GOES = "TestAnOfferGoesWithItsHost"
WORKS = "TestAnInstallWorksOnUntilItIsTakenOver"
MADE = "TestAnOfferIsMadeUntilItsAnswerIsStored"
STOPPED = "TestAJobOfATakenNameEndsBeforeTheHostHasJoined"
UNENDED = "TestASessionThatEndsDoesNotWaitForAJobOfATakenName"
SEES = "TestAManagerSeesTheJobsOfAHostThatWaits"
SENT = "TestARemovalIsSentOnlyWhileTheNameIsAnothers"
NO_COPY = "TestAFolderThatIsNoCopyStays"
REPEATED = "TestARemovalOfACopyThatStoppedCanBeRepeated"
LEAVES = "TestRemovingACopyLeavesWhatIsTheOtherWorkspaces"

# name, file, the text it replaces (once), its replacement, the test it fails,
# and that test's package when it is not the file's.
MUTANTS = [
    # The start of an install as an agent.
    ("an-offer-keeps-its-id", HANDS, '\tif id != "" {\n', '\tif false && id != "" {\n', WALK),
    ("one-that-was-settled-is-not-made", HANDS, "\tif made.Settled {\n", "\tif false && made.Settled {\n", WALK),
    ("a-database-is-put-away-later", START + "/roles.go", "\tcase made.Settled:\n", "\tcase false && made.Settled:\n", WALK),
    ("the-offer-is-forgotten-last", HANDS, "\tif err := held.ForgetOffer(ctx); err != nil {\n\t\treturn err\n\t}\n\treturn o.reach(stepHandedOver)", "\treturn o.reach(stepHandedOver)", BACK),
    ("a-controller-of-other-hosts-stops", HANDS, "!h.Own && len(names) > 0", "false && !h.Own && len(names) > 0", STOPS),
    ("hosts-without-workspaces-do-not", HANDS, "!h.Own && len(names) > 0", "!h.Own && len(names) >= 0", STOPS),
    ("a-lost-database-stops", START + "/roles.go", "\tcase made.Open():\n", "\tcase false && made.Open():\n", STOPS),
    ("an-install-of-its-own-offers-nothing", RUNS, "\tif err := held.ForgetOffer(ctx); err != nil {\n", "\tif err := ctx.Err(); err != nil {\n", BACK),
    ("a-create-that-made-its-folder-is-done", HANDS, "folder.There && folder.ID == a.WorkspaceID", "false && folder.There && folder.ID == a.WorkspaceID", "TestACreateThatMadeItsFolderIsHandedOver"),
    # The agent, until the answer and with it.
    ("the-hello-names-the-offer", AGENT + "/agent.go", "Takeover: a.offers()}", "Takeover: nil}", WORKS),
    ("nothing-is-reported-before", EVENTS, "\tif s.Hello().Takeover == nil {\n\t\ta.looks.starting(s)\n", "\tif true {\n\t\ta.looks.starting(s)\n", WORKS),
    ("everything-is-after", EVENTS, "s.Hello().Takeover != nil && a.handsOver(ctx, s) {\n", "s.Hello().Takeover != nil && a.handsOver(ctx, s) && false {\n", WORKS),
    ("a-taken-name-is-backed-up-no-more", STORED, "DELETE FROM assignments WHERE workspace = ?", "DELETE FROM assignments WHERE workspace = ? AND 0", WORKS, AGENT),
    ("its-job-is-stopped", OFFERS, "ended != nil {\n\t\t\t\ta.stopping", "false && ended != nil {\n\t\t\t\ta.stopping", STOPPED),
    ("and-its-push-does-not-land-later", "backend/internal/jobs/jobs.go", "\tjob.cancel(errors.New(why.Message))\n", "", "TestABackupThatRunsAtTheAnswerEndsWithIt", "backend/cmd/menagerie"),
    ("which-has-ended-before-the-host-joins", OFFERS, "\t\tcase <-ended:\n", "\t\tcase <-ended:\n\t\tdefault:\n", STOPPED),
    ("a-session-does-not-wait-for-it", OFFERS, "\t\tcase <-ctx.Done():\n\t\t\treturn false\n\t\t}\n\t}\n\tfor _, name", "\t\t}\n\t}\n\tfor _, name", UNENDED),
    ("nor-reports-before-it-has-ended", OFFERS, "\t\tcase <-ctx.Done():\n\t\t\treturn false\n\t\t}\n\t}\n\tfor _, name", "\t\tcase <-ctx.Done():\n\t\t}\n\t}\n\tfor _, name", "TestAHostReportsOnlyOnceTheCommitsOfATakenNameHaveEnded", "backend/cmd/menagerie"),
    ("nor-is-the-answer-stored-again", OFFERS, "\tif !a.settled {\n", "\tif true {\n", UNENDED),
    ("another-job-of-the-name-goes-on", "backend/internal/jobs/jobs.go", "\tif !ok || job.operation != operation {\n", "\tif !ok {\n", STOPPED, AGENT),
    ("and-says-why", "backend/internal/jobs/limits.go", "\tcase err != nil && j.stopped != nil:\n", "\tcase false && err != nil && j.stopped != nil:\n", "TestAJobThatIsStoppedSaysWhenItHasEnded"),
    ("not-that-it-timed-out", "backend/internal/jobs/limits.go", "j.timedOut == nil && j.stopped == nil && ", "j.timedOut == nil && ", "TestAJobThatIsStoppedDoesNotTimeOut"),
    # A transfer to a Git host ends with its context.
    ("a-transfer-is-bound", "backend/internal/backup/push.go", "\t\tt.proxy, t.release = options, ", "\t\t_ = options\n\t\tt.release = ", "TestEachTransferEndsWithItsContext"),
    ("its-connection-is-closed", "backend/internal/backup/gitclient/bound.go", "context.AfterFunc(d.ctx, func() { _ = c.drop() })", "context.AfterFunc(d.ctx, func() {})", "TestABoundConnectionSendsNothingAfterItsContext"),
    ("nothing-is-sent-later", "backend/internal/backup/gitclient/bound.go", "\t\t_ = tcp.SetLinger(0)\n", "\t\t_ = tcp\n", "TestABoundConnectionSendsNothingAfterItsContext"),
    ("also-when-the-transport-closes-first", "backend/internal/backup/gitclient/bound.go", "c.of.given.Err() != nil || c.of.ctx.Err() != nil", "false", "TestABoundConnectionSendsNothingAfterItsContext"),
    ("and-before-the-transfer-knows", "backend/internal/backup/gitclient/bound.go", "c.of.given.Err() != nil || ", "", "TestABoundConnectionSendsNothingAfterItsContext"),
    ("nothing-of-a-transfer-stays-open", "backend/internal/backup/gitclient/bound.go", "bound.Delete(name); end() }", "bound.Delete(name); _ = end }", "TestABoundConnectionSendsNothingAfterItsContext"),
    ("a-failure-is-no-answer", OFFERS, "\t\tcase <-time.After(offerAgain):\n", "\t\tcase <-time.After(offerAgain):\n\t\t\treturn false\n", MADE),
    ("an-answer-that-is-not-stored-is-none", OFFERS, "\t\t}); err != nil {\n\t\t\treturn false\n\t\t}\n\t\ta.settled", "\t\t}); false && err != nil {\n\t\t\treturn false\n\t\t}\n\t\ta.settled", MADE),
    # The controller takes it once.
    ("a-taken-offer-is-answered-again", TAKES, "before.Offer == p.OfferID && before.Report != nil {", "before.Offer == p.OfferID && before.Report != nil && false {", ONCE),
    ("only-the-key-of-the-host-offers", TAKES, "err != nil || !speaks {\n\t\t\t\t\treturn err\n\t\t\t\t}\n\t\t\t\tnow, taken", "err != nil {\n\t\t\t\t\treturn err\n\t\t\t\t}\n\t\t\t\tspeaks = true\n\t\t\t\tnow, taken", "TestWhatAnAgentSaysCountsOnlyWhileItsKeyIsTheHosts"),
    ("an-offer-ends-with-its-agent", SESSIONS, "\t\t\tif hello.Takeover == nil {\n\t\t\t\tif err := tx.EndTakeover(host)", "\t\t\tif false && hello.Takeover == nil {\n\t\t\t\tif err := tx.EndTakeover(host)", GOES),
    ("its-report-stays", DATA, "|| now.Report != nil {\n\t\treturn err\n", "|| now.Report != nil && false {\n\t\treturn err\n", GOES, CONTROLLER),
    # What it waits for.
    ("a-taken-name-waits", TAKES, "\tif len(unconfirmed(taken, now.Confirmed)) == 0 && ", "\tif ", NAMES),
    ("a-confirmation-has-the-names", TAKES, "more := unconfirmed(taken, names); len(more) > 0", "more := unconfirmed(taken, names); false && len(more) > 0", NAMES),
    ("a-confirmation-is-of-one-offer", TAKES, "\tif before.Offer == p.OfferID {\n\t\tnow.Confirmed", "\tif true {\n\t\tnow.Confirmed", "TestAConfirmationIsOfOneOffer"),
    ("a-change-lets-it-go-on", TAKES, "\t\tcase <-is.stirred:\n", "\t\tcase <-make(chan struct{}):\n", NAMES),
    ("a-lacking-credential-waits", TAKES, " && len(now.Lacks) == 0", "", CREDENTIALS),
    ("what-a-host-cannot-say-waits", TAKES, ' && now.Problem == "" {', " {", CREDENTIALS),
    ("which-is-not-that-it-lacks-one", TAKES, "\tcase of.Key != \"\" && o.answer.SSHAgent != nil:\n", "\tcase false && of.Key != \"\" && o.answer.SSHAgent != nil:\n", CREDENTIALS),
    ("a-host-is-asked-again", TAKES, "\t\tcase <-ask.C:\n\t\t\toffers = c.offersOf(ctx, s)\n", "\t\tcase <-ask.C:\n", CREDENTIALS),
    ("one-that-the-url-chooses-does-not-wait", TAKES, "\t\tif of.IsZero() {\n\t\t\treturn\n\t\t}\n", "", CREDENTIALS),
    # Meanwhile the host is left alone.
    ("it-gets-no-assignments", SESSIONS, "\tif joined {\n\t\tassign()\n\t}\n", "\tassign()\n", ALONE),
    ("nothing-is-found-there", SESSIONS, "p != nil && p.hasJoined() {\n\t\t\tc.reports", "p != nil {\n\t\t\tc.reports", ALONE),
    ("no-command-goes-there", COMMANDS, "p != nil && !p.hasJoined() {", "false && p != nil && !p.hasJoined() {", ALONE),
    ("nor-a-pairing-token", CONTROLLER + "/hostrequests.go", "p != nil && !p.hasJoined() {", "false && p != nil && !p.hasJoined() {", ALONE),
    ("policies-that-wait-stay", SESSIONS, "\t\tcase <-p.joined:\n\t\t\tassign()\n", "\t\tcase <-p.joined:\n\t\t\t_ = assign\n", ALONE),
    ("nobody-waits-for-policies-there", COMMANDS, "\t\t\trefusal = ErrOffline\n", "\t\t\t<-p.assigned\n\t\t\trefusal = ErrOffline\n", ALONE),
    ("its-next-inventory-is-the-first", TAKES, "\t\t\t\tc.reports.forget(host)\n", "", "TestPoliciesThatJoinAreAppliedAlsoTheSecondTime"),
    ("its-jobs-are-seen", SESSIONS, "p != nil && p.offered || c.holds", "false && p != nil || c.holds", SEES),
    ("to-their-end", SESSIONS, "p != nil && p.offered || c.holds", "p != nil && !p.hasJoined() || c.holds", SEES),
    ("only-while-it-offers-something", SESSIONS, "p != nil && p.offered || c.holds", "p != nil || c.holds", SEES),
    ("and-only-those-that-it-begins", SESSIONS, "agentprotocol.HostBegins(operation) && p != nil", "p != nil", SEES),
    ("they-are-not-the-other-workspaces", COMMANDS, "return job.host == host && job.workspace == workspace", "return job.workspace == workspace", SEES),
    ("nor-do-its-policies-wait-for-them", CONTROLLER + "/life.go", "\t\t\t\tif c.holds(c.ctx, job.host, job.workspace) {\n", "\t\t\t\tif true {\n", "TestPoliciesThatLostTheirRootAreNotThoseOfAnotherHost"),
    # What is taken.
    ("settings-of-a-manager-stay", TAKES, "\tif here.Revision == 0 {\n", "\tif true {\n", RULES),
    ("nor-do-they-reach-other-hosts", TAKES, "\t\tif !others {\n", "\t\tif !others || true {\n", RULES),
    ("a-create-elsewhere-counts", DATA, "FROM workspaces WHERE host != ? LIMIT 1", "FROM workspaces WHERE host != ? AND creating = 0 LIMIT 1", RULES, CONTROLLER),
    ("required-policies-join", DATA, "\t\thas = with(w.Policies, settings.Required)\n", "\t\thas = with(w.Policies, nil)\n", RULES, CONTROLLER),
    ("which-is-another-selection", DATA, "\t\t\trevision++\n", "", RULES, CONTROLLER),
    ("a-selection-of-a-binding-is-not-here", DATA, "revision, w.Imported, w.Name)", "revision, true, w.Name)", RULES, CONTROLLER),
    ("the-newer-version-stays", TAKES, "return here.ID, tx.TakeVersion(here.ID, brought, applied.Newer)", "return here.ID, tx.TakeVersion(here.ID, brought, func(a, b string) bool { return true })", RULES),
    ("a-newer-version-is-taken", TAKES, "return here.ID, tx.TakeVersion(here.ID, brought, applied.Newer)", "return here.ID, nil", RULES),
    ("an-unfinished-create-is-not-taken", TAKES, "\t\tif w.Assignment.Role == agentprotocol.RoleCreating {\n\t\t\tout.Unfinished = append(out.Unfinished, name)\n\t\t\tcontinue\n", "\t\tif w.Assignment.Role == agentprotocol.RoleCreating {\n\t\t\tout.Unfinished = append(out.Unfinished, name)\n", RULES),
    ("the-same-workspace-stays", TAKES, "\tif id == a.WorkspaceID {\n", "\tif false && id == a.WorkspaceID {\n", RULES),
    ("another-one-goes", TAKES, "\t\tout.Replaced = append(out.Replaced, a.Workspace)\n", "", RULES),
    ("an-id-is-of-one-repository", "backend/internal/store/backups.go", "SELECT count(*) FROM backup_repositories WHERE id = ?", "SELECT count(*) FROM backup_repositories WHERE id = ? AND removed_at IS NULL AND 0", RULES, CONTROLLER),
    # The removal of a folder, at the controller.
    ("the-name-is-another-hosts", TAKES, '|| on == "" || on == host {', '|| on == "" {', "TestWhatIsACopy"),
    ("somebody-has-it", TAKES, '|| on == "" || on == host {', '|| on == host {', "TestWhatIsACopy"),
    ("the-host-has-the-folder", TAKES, "!found || !report.HasFolder() || ", "false && (!found || !report.HasFolder()) || ", "TestWhatIsACopy"),
    ("each-sending-looks-again", COMMANDS, "\t\t\tstart.Assignment, err = c.copyOn(job.host, job.workspace)\n", "\t\t\tstart.Assignment, err = agentprotocol.Assignment{Workspace: job.workspace, WorkspaceID: job.of, Role: agentprotocol.RoleOldCopy}, nil\n", SENT),
    ("it-is-shown-after-a-restart", SESSIONS, "operation == agentprotocol.OperationRemoveCopy || ", "", SENT),
    ("it-is-no-job-of-the-workspace", COMMANDS, "return job.host == host && job.workspace == workspace", "return job.workspace == workspace", "TestAFolderOfATakenNameIsRemovedThroughTheAPI", API),
    # And on the host.
    ("an-open-offer-has-the-name", STORED, "\tcase offer.Open():\n", "\tcase false && offer.Open():\n", NO_COPY, PROVISIONING),
    ("an-assignment-has-the-name", STORED, '\tcase assigned != "":\n', '\tcase false && assigned != "":\n', NO_COPY, PROVISIONING),
    ("the-folder-is-known", STORED, "\tcase !folder.There:\n", "\tcase false && !folder.There:\n", NO_COPY, PROVISIONING),
    ("it-is-not-the-workspace-itself", STORED, 'id == "" || folder.ID == id:', 'id == "":', NO_COPY, PROVISIONING),
    ("it-is-decided-at-its-turn", COPY, "\tif err := s.opts.Data.RemovesCopy(ctx, name, s.assignment.WorkspaceID, is); err != nil {\n", "\tif err := s.opts.Data.SetRemoving(ctx, name, is); err != nil {\n", NO_COPY),
    ("and-stored", STORED, "\t\treturn t.SetRemoving(name, folder)\n", "\t\treturn nil\n", REPEATED, PROVISIONING),
    ("a-replaced-folder-stays-once", STORED, 'replaced = began != "" && began != folder; replaced {', 'replaced = false && began != folder; replaced {', "TestAFolderInThePlaceOfOneThatBeganToGoStaysOnce", PROVISIONING),
    ("and-is-not-refused-for-ever", STORED, '\t\t\treturn t.SetRemoving(name, "")\n', '\t\t\treturn nil\n', "TestAFolderInThePlaceOfOneThatBeganToGoStaysOnce", PROVISIONING),
    ("another-folder-stays", COPY, 'now == "" || now != is {', 'now == "" {', NO_COPY),
    ("its-key-is-left", COPY, "\t\tif err := s.opts.Data.ForgetKey(ctx, name, key); err != nil {\n", "\t\tif err := s.revokeKey(ctx, name, key, p); err != nil {\n", LEAVES),
    ("the-console-names-the-volumes", COPY, "\tif len(volumes) > 0 {\n", "\tif false && len(volumes) > 0 {\n", LEAVES),
]


def load_prover():
    path = Path(__file__).resolve().parent / "prove-agent-session-guards.py"
    spec = importlib.util.spec_from_file_location("session_guards", path)
    module = importlib.util.module_from_spec(spec)
    sys.dont_write_bytecode = True
    spec.loader.exec_module(module)
    return module


if __name__ == "__main__":
    load_prover().main(MUTANTS, "TAKEOVER", __doc__)
