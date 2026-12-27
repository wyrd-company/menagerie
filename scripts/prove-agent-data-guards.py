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
WORKSPACES = "backend/internal/store/workspaces.go"
SELECTION = "backend/internal/store/selection.go"
HOSTS = "backend/internal/store/hosts.go"
LOOKS = AGENT + "/looks.go"
EVENTS = AGENT + "/events.go"
RECORDS = AGENT + "/records.go"
ASSIGNMENT = AGENT + "/assignment.go"
STORED = AGENT_STORE + "/assignments.go"
STEPS = FIRST_START + "/firststart.go"
UNDIVIDED = "backend/internal/store/undivided.go"
ENGINE = "backend/internal/jobs/jobs.go"
RUN = "backend/internal/jobs/run.go"
COMMITS = "backend/internal/commits/commits.go"
ROLES = MENAGERIE + "/roles.go"

# The cases made from the table of names in the package documentation of controller.
TABLE = "TestWhatHappensToAName"
MOVED = "TestAMovedRepositoryIsRecordedOnce"
RESTARTED = "TestAMoveWhoseAgentRestartsIsAsRecorded"
STOPPED = "TestAStopAtAnyStepOfTheDivisionCompletesAtTheNextStart"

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
    # A move of the backups.
    ("answered-once-the-host-knows", REPORTS, "\treturn none, c.assign(ctx, s)\n", "\tgo func() { _ = c.assign(ctx, s) }()\n\treturn none, nil\n", MOVED),
    ("recorded-once", ASSIGNER, "\tif asked {\n", "\tif asked && before.Refusal != \"\" {\n", MOVED),
    ("a-refusal-is-kept", ASSIGNER, "\t\tvar refusal agentprotocol.Error\n\t\treturn &refusal, json.Unmarshal([]byte(before.Refusal), &refusal)\n", "\t\treturn setRepository(tx, host, p)\n", "TestARefusedRecordStaysRefused"),
    ("a-record-is-of-its-own-host", ASSIGNER, "\tif on != host {\n", "\tif false && on != host {\n", "TestARecordIsOfAWorkspaceOfItsHost"),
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
    ("a-docker-that-is-away-says-nothing", LOOKS, "\t\t\tout.State = agentprotocol.StateUnknown\n\t\t} else if", "\t\t\tout.State = agentprotocol.StateNoContainer\n\t\t} else if", "TestNothingIsConcludedWhileTheHostDoesNotAnswer"),
    ("a-root-that-is-away-says-nothing", LOOKS, "\tif info, err := os.Stat(root.Path()); err != nil || !info.IsDir() {\n\t\treturn agentprotocol.StateUnknown, \"\"\n\t}\n", "", "TestNothingIsConcludedWhileTheHostDoesNotAnswer"),
    ("no-inventory-of-a-root-that-is-away", LOOKS, "\t\tlisted = l.listed\n", "\t\tlisted = true\n", "TestNothingIsConcludedWhileTheHostDoesNotAnswer"),
    ("a-change-is-reported-once", LOOKS, "\tif there && known && reflect.DeepEqual(now, told) || ", "\tif there && known && false && reflect.DeepEqual(now, told) || ", "TestAChangeIsReportedOnce"),
    ("a-look-that-hangs-has-an-end", LOOKS, "\tlookWait = 10 * time.Second\n", "\tlookWait = 10 * time.Hour\n", "TestALookThatHangsKeepsNothingElse"),
    ("one-look-at-a-workspace-at-a-time", LOOKS, "\tif running := l.flights[key]; running != nil {\n", "\tif running := l.flights[key]; false && running != nil {\n", "TestALookThatHangsKeepsNothingElse"),
    ("a-binding-is-read-while-it-is-lacked", LOOKS, "lacking := !h.Imported && ", "lacking := ", "TestTheBindingIsReadForAControllerThatLacksTheSelection"),
    ("a-create-that-runs-is-asked-of-its-host", "backend/internal/api/requests.go", "\t\tif !creating {\n", "\t\tif true || !creating {\n", "TestAJobOnAWorkspaceThatIsBeingCreatedIsForItsHostToRefuse", "backend/internal/api"),
    ("a-clone-is-looked-at-again", LOOKS, "\t\tif l.latest[name].AppliedRecord == nil {\n", "\t\tif false {\n", "TestAChangeIsReportedOnce"),
    ("a-binding-is-asked-for-again", LOOKS, "\t\tl.unread[workspace] = true\n", "", "TestTheBindingIsReadForAControllerThatLacksTheSelection"),
    ("a-hanging-wyrwood-keeps-no-start", LOOKS, "\tbindingWait = 3 * time.Second\n", "\tbindingWait = time.Minute\n", "TestServiceListensWhilePolicyImportCannotReachWyrwood", MENAGERIE),
    # The first start.
    ("the-earlier-database-is-kept", STEPS, "\tcopied, err := store.CopyUndivided(ctx, o.Controller)\n", "\tcopied, err := \"\", error(nil)\n", "TestAReturnToTheEarlierReleaseAndBack"),
    ("a-copy-is-never-overwritten", UNDIVIDED, "\t\tif errors.Is(err, os.ErrNotExist) {\n\t\t\treturn to, Settle", "\t\tif true {\n\t\t\treturn to, Settle", "TestAReturnToTheEarlierReleaseAndBack", FIRST_START),
    ("written-anew-while-undivided", STEPS, "\t\tif err := os.Remove(path + of); err != nil && !errors.Is(err, os.ErrNotExist) {\n", "\t\tif err := os.Remove(path + \".none\" + of); err != nil && !errors.Is(err, os.ErrNotExist) {\n", "TestAPartOfAnUnfinishedDivisionIsWrittenAnew"),
    ("the-last-step-is-made-up-for", STEPS, "\tif undivided {\n\t\tif err := o.divide(ctx, unfinished); err != nil {\n", "\tif !undivided {\n\t\treturn nil\n\t}\n\tif undivided {\n\t\tif err := o.divide(ctx, unfinished); err != nil {\n", STOPPED),
    ("an-earlier-agents-database-is-kept", STEPS, "\tif err := o.setAside(); err != nil {\n", "\tif err := error(nil); err != nil {\n", "TestAReturnToTheEarlierReleaseAndBack"),
    ("a-division-has-the-assignments", STEPS, "\t\t\t_, _, err = held.Assign(ctx, revision, assignments, \"\")\n", "\t\t\t_, _ = revision, assignments\n", "TestADatabaseOfTheLastReleaseIsDividedWithNothingLost"),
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
