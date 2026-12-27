#!/usr/bin/env python3
"""Prove the guards of what the controller and an agent each store, and of what passes
between the two, with compiling Go mutants.

Run from any directory:
  python3 scripts/prove-agent-data-guards.py --report report.json
Each mutant breaks one promise of the package documentation of controller, agent,
agentstore or firststart, as scripts/prove-agent-session-guards.py describes.
"""
import importlib.util
from pathlib import Path
import sys

CONTROLLER = "backend/internal/controller"
AGENT = "backend/internal/agent"
AGENT_STORE = "backend/internal/agentstore"
FIRST_START = "backend/internal/firststart"
MENAGERIE = "backend/cmd/menagerie"
NAMES = CONTROLLER + "/names.go"
REPORTS = CONTROLLER + "/reports.go"
ASSIGNER = CONTROLLER + "/assigner.go"
SESSIONS = CONTROLLER + "/controller.go"
LIFE = CONTROLLER + "/life.go"
COMMANDS = CONTROLLER + "/jobs.go"
WORKSPACES = "backend/internal/store/workspaces.go"
API = "backend/internal/api/api.go"
SELECTION = "backend/internal/store/selection.go"
HOSTS = "backend/internal/store/hosts.go"
SIGHT = "backend/internal/workspace/sight.go"
LOOKS = AGENT + "/looks.go"
AGENT_JOBS = AGENT + "/jobs.go"
EVENTS = AGENT + "/events.go"
RECORDS = AGENT + "/records.go"
ASSIGNMENT = AGENT + "/assignment.go"
STORED = AGENT_STORE + "/assignments.go"
FOLDERS = AGENT_STORE + "/folders.go"
DELETE = "backend/internal/provisioning/delete.go"
POLICIES = "backend/internal/provisioning/policies.go"
CREATE = "backend/internal/workflows/create.go"
STEPS = FIRST_START + "/firststart.go"
UNDIVIDED = "backend/internal/store/undivided.go"
ENGINE = "backend/internal/jobs/jobs.go"
RUN = "backend/internal/jobs/run.go"
COMMITS = "backend/internal/commits/commits.go"
ROLES = MENAGERIE + "/roles.go"
SERVICE = MENAGERIE + "/main.go"

# The cases made from the table of names in the package documentation of controller.
TABLE = "TestWhatHappensToAName"
MOVED = "TestAMovedRepositoryIsRecordedOnce"
RESTARTED = "TestAMoveWhoseAgentRestartsIsAsRecorded"
STOPPED = "TestAStopAtAnyStepOfTheDivisionCompletesAtTheNextStart"
LOST = "TestAStartKeepsWhatIsNotLost"
DISAGREE = "TestACommandOnWhichTheTwoDoNotAgreeEnds"

# name, file, the text it replaces (once), its replacement, the test it fails,
# and that test's package when it is not the file's.
MUTANTS = [
    # Whose a name is.
    ("a-folder-docker-says-nothing-of-is-not-found", NAMES, "\tcase r.Silent:\n\t\treturn unsaid\n", "", TABLE),
    ("a-later-process-settles-a-create", NAMES, "(h == createEnded || h == isReportedLater)", "h == createEnded", TABLE),
    ("the-process-of-a-create-does-not", NAMES, "create.Workspace != \"\" && create.Process != x.process", "create.Workspace != \"\"", TABLE),
    ("another-host-settles-nothing", NAMES, "\tcase x.host != on:\n\t\treturn isElsewhere\n", "", TABLE),
    ("a-create-that-never-began-leaves-nothing", NAMES, "\tcase s == creating && h == createNeverBegan:\n\t\treturn free\n", "\tcase s == creating && h == createNeverBegan:\n\t\treturn s.after(createEnded, there)\n", TABLE),
    ("a-folder-that-someone-made-is-not-the-creates", LIFE, " || foundFolder(x.event)", "", TABLE),
    ("a-create-nobody-can-send-is-stranded", SESSIONS, "\tc.strand(hello, host)\n", "", TABLE),
    ("a-create-of-another-process-is-not", REPORTS, " || create.Process != hello.ProcessID", "", TABLE),
    ("a-create-whose-job-is-named-is-not", REPORTS, " || named[create.Job]", "", TABLE),
    ("an-inventory-says-what-is-gone", NAMES, "\tfor _, r := range before {\n\t\tmissing[r.Workspace] = true\n\t}\n", "\t_ = before\n", TABLE),
    ("a-released-name-goes-to-who-has-a-folder", NAMES, "\tif i < 0 {\n\t\treturn out, nil\n\t}\n", "\tif i < 0 || x.host == \"\" || x.host != reports[i].Host {\n\t\treturn out, nil\n\t}\n", TABLE),
    ("a-name-is-taken-in-one-transaction", WORKSPACES, "\tif exists {\n", "\tif false && exists {\n", "TestTwoCreatesOfOneNameOnTwoHostsGiveOneWorkspace", CONTROLLER),
    # What a report gives.
    ("a-discovery-with-a-name-lacks-its-selection", NAMES, "\tif len(found.BoundNames) > 0 {\n", "\tif false {\n", "TestADiscoveryKeepsThePoliciesOfItsBinding"),
    ("a-binding-is-taken-once", SELECTION, "\tif err != nil || old.Imported {\n\t\treturn false, err\n\t}\n", "\tif err != nil {\n\t\treturn false, err\n\t}\n", "TestADiscoveryKeepsThePoliciesOfItsBinding", CONTROLLER),
    ("a-taken-selection-is-applied", REPORTS, "\tc.policies.want(name, nil)\n}\n", "}\n", "TestADiscoveryKeepsThePoliciesOfItsBinding"),
    ("a-start-applies-once", REPORTS, "\tif again {\n\t\treturn\n\t}\n", "\t_ = again\n", "TestAStartAppliesWhatIsNotApplied"),
    ("a-start-applies-what-is-not-applied", REPORTS, "*report.AppliedRevision != selection.Revision", "true", "TestAStartAppliesWhatIsNotApplied"),
    ("a-state-stays-while-docker-is-away", NAMES, "\t\tif before.HasFolder() {\n", "\t\tif false {\n", "TestNothingIsConcludedWhileDockerIsAway"),
    ("an-end-comes-after-what-the-job-left", LIFE, "\t\t\tbefore = c.reports.before(job.host)\n", "\t\t\tbefore = nil\n", "TestTheEndOfAJobComesAfterWhatItLeft"),
    # The assignments.
    ("numbered-above-the-agents", ASSIGNER, "s.Hello().AssignmentRevision)", "0)", "TestTheAssignmentsAreNumberedAboveTheAgents"),
    ("a-change-is-sent", SESSIONS, "\topts.Data.Watch(c.changed)\n", "", TABLE),
    ("a-document-that-is-lost-is-sent-again", ASSIGNER, "\treply, err := agentsession.Call(ctx, s, message)\n", "\ta.stored = content\n\treply, err := agentsession.Call(ctx, s, message)\n", "TestADocumentThatTheAgentDidNotStoreIsSentAgain"),
    ("an-older-document-replaces-none", STORED, "err != nil || revision <= stored {", "err != nil {", "TestTheNewestAssignmentsReplaceTheOnesBefore"),
    # Whether a folder is gone.
    ("only-the-hosts-root-lacks-a-folder", SIGHT, "\treturn len(k.Folders) == 0 ||", "\treturn true || len(k.Folders) == 0 ||", "TestAbsenceCountsOnlyInTheHostsRoot", AGENT),
    ("a-root-with-a-known-folder-is-the-hosts", SIGHT, "\t\tslices.ContainsFunc(k.Folders,", "\t\tfalse && slices.ContainsFunc(k.Folders,", "TestAbsenceCountsOnlyInTheHostsRoot", AGENT),
    ("the-hosts-root-is-remembered", FOLDERS, "\t\t_, err = t.exec(`UPDATE host SET root_identity = ?`, seen.Identity)\n", "", "TestTheRootIsTheOneWithTheHostsWorkspaces"),
    ("a-folder-is-looked-for-in-the-root-that-was-seen", LOOKS, "\t\tif err == nil && in == is {\n", "\t\tif _ = in == is; err == nil {\n", "TestAbsenceCountsOnlyInTheHostsRoot"),
    ("no-job-begins-without-the-root", AGENT_JOBS, "\tif err := a.usable(ctx); err != nil {\n\t\treturn err\n\t}\n", "", "TestAbsenceCountsOnlyInTheHostsRoot"),
    ("nor-does-a-commit", SERVICE, "\t\tif _, err := held.See(ctx, root); err != nil {\n", "\t\tif _, err := held.See(ctx, root); false && err != nil {\n", "TestCommitsAreBackedUpWithoutTheController"),
    ("a-workspace-keeps-its-socket-without-the-root", SERVICE, "\tnames = slices.Concat(names, known)\n", "\t_ = known\n", "TestWorkspaceSocketsReachTheRuntime"),
    ("the-controller-is-told-of-the-root", LOOKS, "\t\tl.a.opts.Logf(\"menagerie: the workspace root can be used again\")\n\t}\n\tl.tell()\n", "\t\tl.a.opts.Logf(\"menagerie: the workspace root can be used again\")\n\t}\n", "TestAbsenceCountsOnlyInTheHostsRoot"),
    ("an-inventory-without-the-root-leaves-out-nothing", NAMES, "\tif problem.Message != \"\" {\n\t\treturn out, nil\n\t}\n", "", "TestAHostWithoutItsRootSaysNothingOfWhatItLeavesOut"),
    ("a-create-that-made-the-folder-since-is-not-gone", FOLDERS, "\t\tif recorded = now == was; !recorded {\n", "\t\tif recorded = true; !recorded {\n", "TestAFolderThatWasMadeSinceIsNotGone"),
    ("a-folder-that-came-and-went-is-reported", LOOKS, "\t\tl.listed = seen.Names\n\t\tfor name := range there {\n\t\t\tif last, found := l.latest[name]; !found || last.State == agentprotocol.StateNoFolder {\n\t\t\t\tchanged = append(changed, name)\n\t\t\t}\n\t\t}\n\t\tfor name, last := range l.latest {\n\t\t\tif !there[name]", "\t\tbefore := l.listed\n\t\tl.listed = seen.Names\n\t\tfor name := range there {\n\t\t\tif last, found := l.latest[name]; !found || last.State == agentprotocol.StateNoFolder {\n\t\t\t\tchanged = append(changed, name)\n\t\t\t}\n\t\t}\n\t\tfor name, last := range l.latest {\n\t\t\tif slices.Contains(before, name) && !there[name]", "TestAFolderIsReportedGoneWhateverReportedIt"),
    ("a-delete-looks-in-the-hosts-root", DELETE, "\treturn s.opts.Data.SeeFolder(ctx, root, filepath.Base(folder))\n", "\tthere, _, err := root.SeeFolder(filepath.Base(folder))\n\treturn there, err\n", "TestADeleteTakesNoFolderForGoneWhileItsRootIsAway"),
    ("again-once-the-workspace-is-saved", DELETE, "; err != nil || !still {\n", "; false && (err != nil || !still) {\n", "TestADeleteTakesNoFolderForGoneWhileItsRootIsAway"),
    ("and-before-its-data-go", DELETE, "; err != nil || left {\n", "; false && (err != nil || left) {\n", "TestADeleteTakesNoFolderForGoneWhileItsRootIsAway"),
    ("a-hidden-binding-is-there", POLICIES, "\t\tif err != nil && !errors.Is(err, operator.ErrNotFound) {\n\t\t\treturn agentprotocol.Binding{}, err\n", "\t\tif false && err != nil {\n\t\t\treturn agentprotocol.Binding{}, err\n", "TestABindingIsReadForTheController"),
    ("the-only-hosts-root-fails-the-list", API, "\t\t\tif err := rootUsable(tx, hosts[0]); err != nil {\n", "\t\t\tif err := rootUsable(tx, hosts[0]); false && err != nil {\n", "TestAWorkspaceRootThatCannotBeUsedIsAnError"),
    ("one-of-several-does-not", API, "\tif report.Silent && alone {\n", "\tif report.Silent {\n", "TestTheRootOfOneHostFailsNoListOfTheOthers"),
    # Which workspace a folder is.
    ("a-folder-that-went-ends-its-workspace", FOLDERS, "\tfor _, id := range []string{folder.ID, assigned} {\n", "\t_ = assigned\n\tfor _, id := range []string{} {\n", "TestAnAssignmentIsNotOfALaterFolder", AGENT),
    ("an-ended-workspace-is-no-later-folder", FOLDERS, "\tif ended, err := t.Ended(id); err != nil || ended {\n", "\tif ended, err := t.Ended(id); err != nil || false && ended {\n", "TestAnAssignmentIsNotOfALaterFolder", AGENT),
    ("an-assignment-is-for-its-own-folder", STORED, "\tif !found || folder.ID == \"\" || folder.ID != id {\n", "\tif _ = folder; !found {\n", "TestAnAssignmentIsNotOfALaterFolder", AGENT),
    ("a-command-too", ASSIGNMENT, "\tif another {\n\t\tpart = \"folder\"\n\t}\n", "", "TestAnAssignmentIsNotOfALaterFolder"),
    ("an-id-that-is-not-known-is-taken", ASSIGNMENT, "\t_, err = tx.Take(given.Workspace, given.WorkspaceID)\n", "", "TestAnAssignmentThatIsNotKnownIsTaken"),
    ("a-create-says-which-workspace-it-made", CREATE, "\tif err := c.w.opts.Made(context.WithoutCancel(ctx), c.assignment); err != nil {\n", "\tif err := error(nil); err != nil {\n", "TestACreateRecordsItsBackupRepository"),
    ("also-when-it-is-cancelled", CREATE, "Made(context.WithoutCancel(ctx), c.assignment)", "Made(ctx, c.assignment)", "TestACreateCancelledAsItMakesItsFolderKeepsItsData"),
    ("a-later-folder-is-another-workspace", NAMES, "\tcase id != \"\" && r.Ended == id && r.HasFolder():\n\t\treturn another\n", "", TABLE),
    ("a-command-is-for-the-workspace-it-was-asked-for", COMMANDS, "\t\tif job.of != \"\" && job.of", "\t\tif false && job.of", "TestACommandIsForTheWorkspaceThatItWasAskedFor"),
    ("a-command-on-which-they-do-not-agree-ends", LIFE, "const outdatedAgain = 2\n", "const outdatedAgain = 1 << 30\n", DISAGREE),
    ("and-is-made-anew-after-the-reports", LIFE, "\t\t\tbefore := c.reports.before(job.host)\n", "\t\t\tvar before <-chan struct{}\n", DISAGREE),
    # A move of the backups.
    ("answered-once-the-host-knows", REPORTS, "\treturn none, c.assign(ctx, s)\n", "\tgo func() { _ = c.assign(ctx, s) }()\n\treturn none, nil\n", MOVED),
    ("recorded-once", ASSIGNER, "\tif asked {\n", "\tif asked && before.Refusal != \"\" {\n", MOVED),
    ("a-refusal-is-kept", ASSIGNER, "\t\tvar refusal agentprotocol.Error\n\t\treturn &refusal, json.Unmarshal([]byte(before.Refusal), &refusal)\n", "\t\treturn setRepository(tx, host, p)\n", "TestARefusedRecordStaysRefused"),
    ("a-record-is-of-its-own-host", ASSIGNER, "\tif on != host {\n", "\tif false && on != host {\n", "TestARecordIsOfAWorkspaceOfItsHost"),
    ("a-record-is-of-the-registration-that-was-verified", ASSIGNER, " || err == nil && repository.ID != p.RepositoryID", "", "TestAMoveToARegistrationThatWasReplacedIsRefused"),
    ("a-recorded-job-has-succeeded", LIFE, "\tif recorded {\n", "\tif false {\n", RESTARTED),
    ("also-when-it-says-that-it-failed", LIFE, "\tif x.h == getsResult && recorded {\n", "\tif false {\n", "TestAJobThatIsRecordedHasSucceeded"),
    ("also-at-the-next-controller", SESSIONS, "\t\t\tc.recorded[jobOf{r.Host, r.Job}] = true\n", "", "TestAJobThatIsRecordedHasSucceeded"),
    ("a-refused-one-has-not", SESSIONS, "\t\tif r.Refusal == \"\" {\n", "\t\tif true {\n", "TestARefusedRecordStaysRefused"),
    ("stored-before-it-is-asked", RECORDS, "\t\treturn data.Recording(ctx, workspace, job, r.a.process)\n", "\t\treturn nil\n", RESTARTED, CONTROLLER),
    ("the-next-process-waits-to-be-told", STORED, "\t\t} else if undecided {\n", "\t\t} else if false && undecided {\n", RESTARTED, CONTROLLER),
    ("only-a-later-document-decides", STORED, " WHERE recording_process IS NOT ?`, process)", "`)", "TestAnUnansweredRecordKeepsTheRepositoryUnknown"),
    ("a-command-waits-to-be-told", ASSIGNMENT, "\tcase undecided:\n", "\tcase false && undecided:\n", "TestAProcessThatStopsWhileItWaitsLeavesTheRepositoryUnknown"),
    ("asked-again-in-the-next-session", RECORDS, "\t\tcase <-arrived:\n", "\t\tcase <-arrived:\n\t\t\treturn nil, nil\n", MOVED, CONTROLLER),
    ("no-limit-ends-a-wait-for-the-record", RUN, "\tj.final = true\n\tj.stopTimerLocked()\n", "", "TestAFinalStepThatWaitsOutlivesTheLimit"),
    ("nothing-is-committed-without-a-known-place", COMMITS, "\tif _, err := assigned(context.Background()); err != nil {\n\t\treturn nil, nil, err\n\t}\n", "\t_ = assigned\n", "TestAWorkspaceWithoutAKnownRepositoryIsNotCommitted"),
    ("nor-another-hosts-name", COMMITS, "\tif _, err := assigned(context.Background()); err != nil {\n\t\treturn nil, nil, err\n\t}\n", "\t_ = assigned\n", "TestCommitsAreBackedUpWithoutTheController", MENAGERIE),
    # What an agent reports.
    ("a-slot-is-given-back-after-the-report", ENGINE, "\t\tending(job.workspace)\n", "\t\tgo ending(job.workspace)\n", "TestTheEndOfAJobComesAfterWhatItLeft", AGENT),
    ("an-end-is-sent-after-the-report", EVENTS, "\t\t\t\tc.settle(snap.Workspace)\n", "", "TestTheEndOfAJobComesAfterWhatItLeft"),
    ("a-job-is-reported-in-its-slot", LOOKS, "\tl.settle(workspace)\n\tl.mu.Lock()\n\ttold :=", "\tl.mu.Lock()\n\ttold :=", "TestAJobIsReportedInItsSlotWhileTheInventoryWaits"),
    ("a-look-that-answered-is-not-taken-back", LOOKS, "\tif ok && !f.answered {\n", "\tif ok {\n", "TestALookThatAnswersAtTheLastMomentIsNotTakenBack"),
    ("a-docker-that-is-away-says-nothing", LOOKS, "\t\tout.State = agentprotocol.StateUnknown\n\t} else if", "\t\tout.State = agentprotocol.StateNoContainer\n\t} else if", "TestNothingIsConcludedWhileTheHostDoesNotAnswer"),
    ("a-root-that-is-away-says-nothing", LOOKS, "\t\t\tl.trouble(err)\n\t\t\treturn false, false\n", "\t\t\tl.trouble(err)\n\t\t\treturn false, true\n", "TestAbsenceCountsOnlyInTheHostsRoot"),
    ("a-hanging-root-has-an-end", LOOKS, "\tcase <-timer.C:\n\t\tl.trouble(noAnswer)\n", "", "TestARootThatDoesNotAnswerIsAProblem"),
    ("a-change-is-reported-once", LOOKS, "\tif there && known && reflect.DeepEqual(now, told) || ", "\tif there && known && false && reflect.DeepEqual(now, told) || ", "TestAChangeIsReportedOnce"),
    ("a-look-that-hangs-has-an-end", LOOKS, "\tlookWait = 10 * time.Second\n", "\tlookWait = 10 * time.Hour\n", "TestALookThatHangsKeepsNothingElse"),
    ("one-look-at-a-workspace-at-a-time", LOOKS, "\tif running := l.flights[key]; running != nil {\n", "\tif running := l.flights[key]; false && running != nil {\n", "TestALookThatHangsKeepsNothingElse"),
    ("a-binding-is-read-while-it-is-lacked", LOOKS, "lacking := !h.Imported && ", "lacking := ", "TestTheBindingIsReadForAControllerThatLacksTheSelection"),
    ("a-create-that-runs-is-asked-of-its-host", "backend/internal/api/requests.go", "\t\tif !creating {\n", "\t\tif true || !creating {\n", "TestAJobOnAWorkspaceThatIsBeingCreatedIsForItsHostToRefuse", "backend/internal/api"),
    ("a-clone-is-looked-at-again", LOOKS, "last.State != agentprotocol.StateNoFolder && last.AppliedRecord == nil", "false && last.AppliedRecord == nil", "TestAChangeIsReportedOnce"),
    ("a-binding-is-asked-for-again", LOOKS, "\t\tl.unread[workspace] = true\n", "", "TestTheBindingIsReadForAControllerThatLacksTheSelection"),
    ("a-hanging-wyrwood-keeps-no-start", LOOKS, "\tbindingWait = 3 * time.Second\n", "\tbindingWait = time.Minute\n", "TestServiceListensWhilePolicyImportCannotReachWyrwood", MENAGERIE),
    # The first start.
    ("the-earlier-database-is-kept", STEPS, "\tcopied, err := store.CopyUndivided(ctx, o.Controller)\n", "\tcopied, err := \"\", error(nil)\n", "TestAReturnToTheEarlierReleaseAndBack"),
    ("a-copy-is-never-overwritten", UNDIVIDED, "\t\tif errors.Is(err, os.ErrNotExist) {\n\t\t\treturn to, Settle", "\t\tif true {\n\t\t\treturn to, Settle", "TestAReturnToTheEarlierReleaseAndBack", FIRST_START),
    ("written-anew-while-undivided", STEPS, "\t\tif err := os.Remove(path + of); err != nil && !errors.Is(err, os.ErrNotExist) {\n", "\t\tif err := os.Remove(path + \".none\" + of); err != nil && !errors.Is(err, os.ErrNotExist) {\n", "TestAPartOfAnUnfinishedDivisionIsWrittenAnew"),
    ("the-last-step-is-made-up-for", STEPS, "\tif !whole {\n\t\treturn remove(unfinished)\n\t}\n", "\tif !whole || stage == store.IsDivided {\n\t\treturn remove(unfinished)\n\t}\n", STOPPED),
    ("an-earlier-agents-database-is-kept", STEPS, "\tif err := o.setAside(there); err != nil {\n", "\tif err := error(nil); err != nil {\n", "TestAReturnToTheEarlierReleaseAndBack"),
    ("a-division-has-the-assignments", STEPS, "\t\t\t_, _, err = held.Assign(ctx, revision, assignments, \"\")\n", "\t\t\t_, _ = revision, assignments\n", "TestADatabaseOfTheLastReleaseIsDividedWithNothingLost"),
    ("the-database-that-is-left-stays", STEPS, "stage == store.Missing && !there && !whole {", "stage == store.Missing {", LOST),
    ("a-part-of-a-division-is-not-taken", STEPS, "\tif !whole {\n\t\treturn remove(unfinished)\n\t}\n", "\tif _, err := os.Stat(unfinished); err != nil {\n\t\treturn nil\n\t}\n", LOST),
    ("a-damaged-part-is-not-thrown-away", STEPS, "(stage == store.IsDivided || !errors.Is(err, agentstore.ErrDamaged))", "!errors.Is(err, agentstore.ErrDamaged)", "TestADamagedPartOfTheAgentStopsTheStart"),
    ("no-import-without-the-root", STEPS, "\tif !known.Is(seen) {\n", "\tif false && !known.Is(seen) {\n", "TestAStartWithoutTheHostsRootConcludesNothing"),
    ("a-new-database-lacks-the-selections", STEPS, "\t\t\t\tif bound[name] {\n", "\t\t\t\tif false && bound[name] {\n", "TestALostControllerDatabaseTakesTheConfiguredRepository"),
    # The name of the controller's own host.
    ("a-name-is-kept-while-docker-is-away", ROLES, "\t\tif err := held.SetName(ctx, name); err != nil {\n", "\t\tif err := error(nil); err != nil {\n", "TestAHostIsNamedAsDockerNamesIt"),
    ("a-renamed-host-keeps-its-workspaces", HOSTS, "UPDATE hosts SET name = ? WHERE own = 1", "UPDATE hosts SET own = 0 WHERE own = 1 AND name IS NOT ?", "TestAHostIsNamedAsDockerNamesIt", MENAGERIE),
    ("a-name-that-is-taken-is-not", HOSTS, "\t\t\tcase has != \"\" && other != \"\":\n\t\t\t\treturn nil\n", "", "TestAHostIsNamedAsDockerNamesIt", MENAGERIE),
]


def load_prover():
    path = Path(__file__).resolve().parent / "prove-agent-session-guards.py"
    spec = importlib.util.spec_from_file_location("session_guards", path)
    module = importlib.util.module_from_spec(spec)
    sys.dont_write_bytecode = True
    spec.loader.exec_module(module)
    return module


if __name__ == "__main__":
    load_prover().main(MUTANTS, "AGENT_DATA", __doc__)
