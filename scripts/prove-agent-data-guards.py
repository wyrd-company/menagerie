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
ASSIGNED = CONTROLLER + "/assignment.go"
STORED = AGENT_STORE + "/assignments.go"
FOLDERS = AGENT_STORE + "/folders.go"
DELETE = "backend/internal/provisioning/delete.go"
POLICIES = "backend/internal/provisioning/policies.go"
PROVISIONING = "backend/internal/provisioning/steps.go"
WORKFLOWS = "backend/internal/workflows"
INTERVIEW = WORKFLOWS + "/interview.go"
WORKFLOW = WORKFLOWS + "/workflows.go"
PLACE = AGENT_STORE + "/place.go"
BACKUP = "backend/internal/backup/backup.go"
STAGE = "backend/internal/backup/stage.go"
FOLDER_FS = "backend/internal/backup/folder_fs.go"
RUNTIME = "backend/internal/devcontainer/runtime.go"
BIND_SOURCES = "backend/internal/devcontainer/bindsources.go"
HOOKS = "backend/internal/throwaway/hooks.go"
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
HAND_MADE = "TestAFolderThatSomeoneMakesIsNotTheOneOfTheCreate"
OLD_FILE = "TestAnOperatorAcceptsAnotherRoot"
STARTED = "TestAStartThatEndsWithoutItsRootLeavesNothingRunning"
REMOVED = "TestNoMoreContainersAreRemovedOnceTheRootHasGone"
STAYS_OPEN = "TestNothingOfAFolderStaysOpen"
UNREAD = "TestAFolderThatCannotBeReadKeepsWhatADeleteBegan"

# name, file, the text it replaces (once), its replacement, the test it fails,
# and that test's package when it is not the file's.
MUTANTS = [
    # Whose a name is.
    ("a-folder-docker-says-nothing-of-is-not-found", NAMES, "\tcase r.Silent:\n\t\treturn unsaid\n", "", TABLE),
    ("a-later-process-settles-a-create", NAMES, "(h == createIsOver || h == isReportedLater)", "h == createIsOver", TABLE),
    ("the-process-of-a-create-does-not", NAMES, "create.Workspace != \"\" && create.Process != x.process", "create.Workspace != \"\"", TABLE),
    ("another-host-settles-nothing", NAMES, "\tcase x.host != on:\n\t\treturn isElsewhere\n", "", TABLE),
    ("only-the-folder-that-it-made-is-the-creates", NAMES, "\t\tif there == itself {\n", "\t\tif there == itself || there == something {\n", TABLE),
    ("nor-one-of-which-the-host-cannot-say", NAMES, "\t\tif there == itself {\n", "\t\tif there == itself || there == unsaid {\n", TABLE),
    ("the-folder-that-it-made-is", NAMES, "\tcase id != \"\" && r.WorkspaceID == id:\n\t\treturn itself\n", "", TABLE),
    ("also-while-docker-is-away", NAMES, "\tcase id != \"\" && r.WorkspaceID == id:\n", "\tcase id != \"\" && r.WorkspaceID == id && !r.Silent:\n", "TestACreateKeepsTheFolderThatItMade"),
    ("a-folder-that-someone-made-says-nothing-of-a-create", NAMES, "(from == held || from == creating && has(report, found, id) == itself) && x.host == on", "from != free && x.host == on", "TestWhatAFolderMadeByHandHasIsNotTheCreates"),
    ("but-the-one-that-it-made-does", NAMES, "(from == held || from == creating && has(report, found, id) == itself) && x.host == on", "from == held && x.host == on", "TestWhatAFolderMadeByHandHasIsNotTheCreates"),
    ("the-log-says-where-a-dropped-workspace-backed-up", CONTROLLER + "/reports.go", 'case s.backups != "":', "case false:", "TestTheLogSaysWhereADroppedWorkspaceBackedUp"),
    ("and-says-nothing-of-a-folder-that-is-gone", NAMES, "\t\t\tif from == held && there == another {\n", "\t\t\tif from == held {\n", "TestTheLogSaysWhereADroppedWorkspaceBackedUp"),
    ("the-host-is-told-that-it-is-being-created", ASSIGNED, "\t\tout.Role = agentprotocol.RoleCreating\n", "", "TestAFolderMadeByHandIsNotTheCreates"),
    ("a-create-nobody-can-send-is-stranded", SESSIONS, "\tc.strand(hello, host)\n", "", TABLE),
    ("a-create-of-another-process-is-not", REPORTS, " || create.Process != hello.ProcessID", "", TABLE),
    ("a-create-whose-job-is-named-is-not", REPORTS, " || named[create.Job]", "", TABLE),
    ("an-inventory-says-what-is-gone", NAMES, "\tfor _, r := range before {\n\t\tmissing[r.Workspace] = true\n\t}\n", "\t_ = before\n", "TestAFolderThatAnInventoryLeavesOutIsNotFound"),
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
    ("a-root-with-a-known-workspace-is-the-hosts", SIGHT, " || slices.ContainsFunc(k.Folders, o.holdsRepository)\n", " || false && slices.ContainsFunc(k.Folders, o.holdsRepository)\n", "TestAbsenceCountsOnlyInTheHostsRoot", AGENT),
    ("a-folder-that-docker-made-proves-nothing", SIGHT, "filepath.Join(name, \".git\", \"HEAD\"))\n\treturn err == nil && info.Mode().IsRegular()\n", "filepath.Join(name, \".git\", \"HEAD\"))\n\t_ = info\n\t_, err = o.root.Lstat(name)\n\treturn err == nil\n", "TestAbsenceCountsOnlyInTheHostsRoot", AGENT),
    ("nor-does-a-folder-named-head", SIGHT, "filepath.Join(name, \".git\", \"HEAD\"))\n\treturn err == nil && info.Mode().IsRegular()\n", "filepath.Join(name, \".git\", \"HEAD\"))\n\treturn err == nil && info != nil\n", "TestTheRootIsTheOneWithTheHostsWorkspaces", AGENT_STORE),
    ("only-a-file-accepts-a-root", SIGHT, "\tif !info.Mode().IsRegular() {\n\t\treturn mark, nil\n\t}\n\tinode", "\tinode", "TestAnOperatorAcceptsAnotherRoot", AGENT_STORE),
    ("what-cannot-be-read-is-not-absent", SIGHT, "\tcase errors.Is(err, fs.ErrNotExist):\n\t\treturn mark, nil\n", "\tcase err != nil:\n\t\treturn mark, nil\n", OLD_FILE, AGENT_STORE),
    ("and-accepts-no-root", FOLDERS, "\tcase unread != nil:\n\t\treturn unread\n", "\tcase false && unread != nil:\n\t\treturn unread\n", OLD_FILE),
    ("but-stops-nothing-in-the-hosts-own", FOLDERS, "\tswitch {\n\tcase known.Is(opened):\n\t\t// What", "\tswitch {\n\tcase unread != nil:\n\t\treturn unread\n\tcase known.Is(opened):\n\t\t// What", OLD_FILE),
    ("nor-is-something-else-of-the-name-absence", FOLDERS, "s.refused.root == is && !mark.There {", "s.refused.root == is {", OLD_FILE),
    ("not-one-from-before-the-root-was-seen", SIGHT, "\treturn mark.File != \"\" && !mark.at.Add(coarse).Before(k.Seen)\n", "\treturn mark.File != \"\"\n", OLD_FILE, AGENT_STORE),
    ("by-the-time-that-nobody-sets", SIGHT, "\tif stat, ok := info.Sys().(*syscall.Stat_t); ok {\n\t\t// Its", "\tif stat, ok := info.Sys().(*syscall.Stat_t); false && ok {\n\t\t// Its", OLD_FILE, AGENT_STORE),
    ("a-look-stores-when-it-saw-the-root", FOLDERS, "accepting_root = NULL, root_seen_at = ?`, is, time.Now().UnixMilli())", "accepting_root = NULL WHERE ? > 0`, is, time.Now().UnixMilli())", OLD_FILE),
    ("every-minute", LOOKS, "!seen.Marked && fresh {", "!seen.Marked && (true || fresh) {", "TestTheFileIsRemovedFromTheHostsOwnRoot"),
    ("and-at-once-when-it-is-back", FOLDERS, "\t\tif err != nil {\n\t\t\t// The next good look is stored at once, so that no file from until then counts.\n\t\t\ts.good.Store(false)\n\t\t}\n", "", OLD_FILE),
    ("a-new-file-counts-whatever-the-clocks-say", FOLDERS, ", mark.File != \"\" && s.refused.root == is && s.refused.file != mark.File:\n", ":\n", OLD_FILE),
    ("but-not-the-one-that-was-refused", FOLDERS, "s.refused.root == is && s.refused.file != mark.File:\n", "s.refused.root == is:\n", OLD_FILE),
    ("nor-one-once-the-hosts-root-was-there-again", FOLDERS, "\ts.refused.root, s.refused.file = \"\", \"\"\n", "", OLD_FILE),
    ("another-file-in-its-place-is-new", SIGHT, "\tmark.File = fmt.Sprintf(\"%d %d\", inode, mark.at.UnixNano())\n", "\t_ = inode\n\tmark.File = \"there\"\n", OLD_FILE, AGENT_STORE),
    ("one-caller-accepts-at-a-time", FOLDERS, "\tselect {\n\tcase s.deciding <- struct{}{}:\n\t\tdefer func() { <-s.deciding }()\n", "\tselect {\n\tdefault:\n", OLD_FILE),
    ("a-look-takes-no-way-past-the-file", LOOKS, "&& !seen.Marked && fresh {", "&& fresh {", "TestTheFileIsRemovedFromTheHostsOwnRoot"),
    ("nor-does-the-store", FOLDERS, " && !marked && ", " && (true || !marked) && ", "TestAnOperatorAcceptsAnotherRoot"),
    ("nor-a-look-at-one-folder", LOOKS, "\t\t\tif in.Marked {\n\t\t\t\t_, _ = l.see(ctx) // It removes the file, which says nothing of this folder.\n\t\t\t}\n", "", "TestTheFileIsRemovedFromTheHostsOwnRoot"),
    ("and-counts-once", FOLDERS, "\t\tif err := opened.Accept(); err != nil {\n", "\t\tif err := error(nil); err != nil {\n", "TestAnOperatorAcceptsAnotherRoot"),
    ("one-that-stays-accepts-nothing", FOLDERS, "`UPDATE host SET accepting_root = NULL`", "`UPDATE host SET accepting_root = accepting_root`", "TestAnOperatorAcceptsAnotherRoot"),
    ("a-stop-loses-no-acceptance", FOLDERS, "\tcase accepting == is:\n", "\tcase false && accepting == is:\n", "TestAnOperatorAcceptsAnotherRoot"),
    ("nor-gives-it-to-another-root", FOLDERS, "\tcase accepting == is:\n", "\tcase accepting != \"\":\n", "TestAnOperatorAcceptsAnotherRoot"),
    ("the-earlier-root-ends-it", FOLDERS, " && accepting == \"\" && !marked", " && accepting == accepting && !marked", "TestAnOperatorAcceptsAnotherRoot"),
    ("the-hosts-root-keeps-no-such-file", FOLDERS, "\t\t\t_ = opened.Accept()\n", "\t\t\t_ = opened\n", "TestAnOperatorAcceptsAnotherRoot"),
    ("what-was-found-elsewhere-is-not-recorded", FOLDERS, "\t\tif recorded, err = t.hosts(in); err != nil || !recorded {\n\t\t\treturn err\n\t\t}\n\t\tif err := t.HasFolder(name)", "\t\trecorded = true\n\t\tif err := t.HasFolder(name)", "TestNothingIsRecordedFromAnotherRoot"),
    ("nor-what-was-not", FOLDERS, "\t\tif recorded, err = t.hosts(in); err != nil || !recorded {\n\t\t\treturn err\n\t\t}\n\t\tnow, err := t.Folder(name)", "\t\trecorded = true\n\t\tnow, err := t.Folder(name)", "TestNothingIsRecordedFromAnotherRoot"),
    ("nor-what-was-made-there", FOLDERS, "\t\tif recorded, err = t.hosts(in); err != nil || !recorded {\n\t\t\treturn err\n\t\t}\n\t\tbefore, err := t.Folder(name)", "\t\trecorded = true\n\t\tbefore, err := t.Folder(name)", "TestNothingIsRecordedFromAnotherRoot"),
    ("the-hosts-root-is-remembered", FOLDERS, "`UPDATE host SET root_identity = ?, accepting_root = NULL, root_seen_at = ?`", "`UPDATE host SET accepting_root = NULL, root_seen_at = ?2 WHERE ?1 != ''`", "TestTheRootIsTheOneWithTheHostsWorkspaces"),
    ("a-folder-is-looked-for-in-the-root-that-was-seen", LOOKS, "\t\tif err == nil && in.Identity == is {\n", "\t\tif err == nil {\n", "TestAbsenceCountsOnlyInTheHostsRoot"),
    ("no-job-begins-without-the-root", AGENT_JOBS, "\tif err := a.usable(ctx); err != nil {\n\t\treturn err\n\t}\n", "", "TestAbsenceCountsOnlyInTheHostsRoot"),
    ("nor-does-a-commit", SERVICE, "\t\tif _, err := held.See(ctx, root); err != nil {\n", "\t\tif _, err := held.See(ctx, root); false && err != nil {\n", "TestCommitsAreBackedUpWithoutTheController"),
    ("a-workspace-keeps-its-socket-without-the-root", SERVICE, "\tnames = slices.Concat(names, known)\n", "\t_ = known\n", "TestWorkspaceSocketsReachTheRuntime"),
    ("the-controller-is-told-of-the-root", LOOKS, "\t\tl.a.opts.Logf(\"menagerie: the workspace root can be used again\")\n\t}\n\tl.tell()\n", "\t\tl.a.opts.Logf(\"menagerie: the workspace root can be used again\")\n\t}\n", "TestAbsenceCountsOnlyInTheHostsRoot"),
    ("an-inventory-without-the-root-leaves-out-nothing", NAMES, "\tif problem.Message != \"\" {\n\t\treturn out, nil\n\t}\n", "", "TestAHostWithoutItsRootSaysNothingOfWhatItLeavesOut"),
    ("a-create-that-made-the-folder-since-is-not-gone", FOLDERS, "\t\tif recorded = now == was; !recorded {\n", "\t\tif recorded = true; !recorded {\n", "TestAFolderThatWasMadeSinceIsNotGone"),
    ("a-folder-that-came-and-went-is-reported", LOOKS, "\t\tl.listed = seen.Names\n\t\tfor name := range there {\n\t\t\tif last, found := l.latest[name]; !found || last.State == agentprotocol.StateNoFolder {\n\t\t\t\tchanged = append(changed, name)\n\t\t\t}\n\t\t}\n\t\tfor name, last := range l.latest {\n\t\t\tif !there[name]", "\t\tbefore := l.listed\n\t\tl.listed = seen.Names\n\t\tfor name := range there {\n\t\t\tif last, found := l.latest[name]; !found || last.State == agentprotocol.StateNoFolder {\n\t\t\t\tchanged = append(changed, name)\n\t\t\t}\n\t\t}\n\t\tfor name, last := range l.latest {\n\t\t\tif slices.Contains(before, name) && !there[name]", "TestAFolderIsReportedGoneWhateverReportedIt"),
    # Where a job works, when its root can go while it waits.
    ("a-job-begins-in-the-hosts-root-only", PLACE, "\topened, err := s.Open(ctx, root)\n", "\topened, err := root.Open()\n", "TestAJobIsWhereItBegan"),
    ("a-check-compares-the-root", PLACE, "\tif err := p.root.AtItsPath(); err != nil {\n", "\tif err := p.root.AtItsPath(); false && err != nil {\n", "TestAJobIsWhereItBegan"),
    ("and-remembers-what-it-found", PLACE, "\t\tdefer p.mu.Unlock()\n\t\tp.loses(err)\n\t\treturn err\n", "\t\tdefer p.mu.Unlock()\n\t\treturn err\n", "TestAJobThatWasToldThatItsRootWentStaysTold"),
    ("and-the-workspaces-folder", PLACE, "\tcase folder == was, ", "\tcase true, folder == was, ", "TestAJobIsWhereItBegan"),
    ("a-root-that-was-away-has-gone", PLACE, "\tif lost != nil {\n\t\treturn lost\n\t}\n", "\t_ = lost\n", "TestAJobKnowsThatItsRootWasAway"),
    ("but-not-while-nobody-works", PLACE, "\t\tif !p.resting {\n", "\t\tif true {\n", "TestAJobKnowsThatItsRootWasAway"),
    ("a-create-asks-before-it-makes", PLACE, "\tif err := p.Here(); err != nil {\n\t\treturn err\n\t}\n\tfolder, err := p.root.Make", "\tfolder, err := p.root.Make", "TestACreateMakesTheFolderInTheHostsRootOnly"),
    ("a-folder-nobody-knows-is-taken-back", PLACE, "removed := p.root.Unmake(p.name)", "removed := error(nil)", "TestACreateMakesTheFolderInTheHostsRootOnly"),
    ("its-own-work-is-in-the-folder-it-holds", SIGHT, "return filepath.Join(o.own(), name) }", "return o.Path(name) }", "TestAJobWorksInTheFolderThatItBeganIn", AGENT_STORE),
    ("also-that-of-git", FOLDER_FS, "\treturn git.Open(filesystem.NewStorage(dot, cache.NewObjectLRUDefault()), worktree)\n", "\tif _, err := git.Open(filesystem.NewStorage(dot, cache.NewObjectLRUDefault()), worktree); err != nil {\n\t\treturn nil, err\n\t}\n\treturn git.PlainOpen(o.base)\n", "TestARepositoryStaysTheOneThatWasOpened"),
    ("which-is-closed-again", FOLDER_FS, "{ _ = o.root.Close() }", "{}", STAYS_OPEN),
    ("also-without-a-repository", BACKUP, "\t\topened.close()\n\t\treturn nil, \"\", nil, fmt", "\t\treturn nil, \"\", nil, fmt", STAYS_OPEN),
    ("also-when-its-status-cannot-be-read", BACKUP, "\t\tif err != nil {\n\t\t\tdone()\n\t\t}\n", "", STAYS_OPEN),
    ("ignore-files-of-another-folder-say-nothing", STAGE, "\tif err := opened.same(); err != nil {\n", "\tif err := opened.same(); false && err != nil {\n", "TestIgnoreRulesOfAnotherFolderAreNotRead"),
    ("no-step-begins-elsewhere", RUN, "\tif err := r.Here(); err != nil {\n\t\treturn err\n\t}\n\tr.job.setState(", "\tr.job.setState(", "TestWhatAJobComesToWithoutItsPlace"),
    ("a-job-that-ends-elsewhere-has-failed", RUN, "\t\there := r.Here()\n", "\t\there := error(nil)\n", "TestWhatAJobComesToWithoutItsPlace"),
    ("but-its-final-step-stands", RUN, "} else if !errors.Is(err, ErrEnded) && !final {", "} else if _ = final; !errors.Is(err, ErrEnded) {", "TestWhatAJobComesToWithoutItsPlace"),
    ("what-is-left-elsewhere-is-named", RUN, "elsewhere != \"\" {", "false && elsewhere != \"\" {", "TestWhatAJobComesToWithoutItsPlace"),
    ("nobody-works-while-a-person-answers", RUN, "\t\tr.place.Rest()\n", "\t\t_ = r.place\n", "TestAJobWorksInItsPlace"),
    ("the-last-line-has-the-usual-path", ENGINE, "\trun.flush()\n\terr = run.leave(err)\n", "\terr = run.leave(err)\n\trun.flush()\n", "TestAJobWorksInItsPlace"),
    ("docker-is-asked-for-the-workspace-too", RUNTIME, "\tcase !found:\n", "\tcase false && !found:\n", "TestAStartEndsWhenDockerDoesNotHaveTheWorkspace"),
    ("no-command-runs-on-another-folder", RUNTIME, "\tif err := p.Here(); err != nil {\n\t\treturn err\n\t}\n\tfmt.Fprintf(p.Log(\"\"), \"running initializeCommand", "\tfmt.Fprintf(p.Log(\"\"), \"running initializeCommand", "TestABuildEndsWhenTheWorkspaceRootGoes"),
    ("every-way-out-of-a-start-looks", RUNTIME, "\tdefer func() { err = b.settled(ctx, ran, err) }()\n", "\t_ = ran\n", STARTED),
    ("also-of-one-that-is-cancelled", RUNTIME, "context.WithoutCancel(ctx), withdrawLimit", "ctx, withdrawLimit", STARTED),
    ("what-ran-before-stays", RUNTIME, "bool { return ran[id] == since })", "bool { return false && ran[id] == since })", STARTED),
    ("what-cannot-be-listed-does-not", RUNTIME, "\tif listed != nil || len(runs) > 0 {\n", "\tif listed != nil && false || len(runs) > 0 {\n", STARTED),
    ("nor-is-another-service-of-a-project-stopped", RUNTIME, "\t\tif listed != nil {\n\t\t\t// Which", "\t\tif true {\n\t\t\t// Which", "TestAStartWithoutItsRootStopsOnlyWhatItStarted"),
    ("one-that-is-gone-has-stopped", RUNTIME, "StopByID(stopping, id); !dockerclient.IsErrNotFound(err) {", "StopByID(stopping, id); true {", "TestAStartWithoutItsRootStopsOnlyWhatItStarted"),
    ("nothing-is-started-once-the-root-has-gone", RUNTIME, "\tif err := b.p.Here(); err != nil {\n\t\treturn err\n\t}\n\tdefer func() { err = b.settled", "\tdefer func() { err = b.settled", STARTED),
    ("what-had-failed-is-named", RUNTIME, "\tif err != nil && !errors.As(err, new(*workspace.Unusable)) {\n", "\tif false {\n", STARTED),
    ("no-more-containers-of-a-project-are-removed", RUNTIME, "\t\tfor _, c := range project.Containers {\n\t\t\tif err := p.Here(); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n", "\t\tfor _, c := range project.Containers {\n", REMOVED),
    ("nor-others-that-mount-it", RUNTIME, "\t\tif err := p.Here(); err != nil {\n\t\t\treturn err\n\t\t}\n\t\tfmt.Fprintf(p.Log(\"\"), \"removing container", "\t\tfmt.Fprintf(p.Log(\"\"), \"removing container", REMOVED),
    ("no-bind-source-is-made-in-one", BIND_SOURCES, "\tif err := p.Here(); err != nil {\n\t\treturn err\n\t}\n\tfor _, rel", "\tfor _, rel", "TestNoBindSourceIsMadeInAnotherRoot"),
    ("no-other-folder-is-emptied", RUNTIME, "\tif err := p.Here(); err != nil {\n\t\treturn err\n\t}\n\tout := p.Log(\"remove-folder: \")\n", "\tout := p.Log(\"remove-folder: \")\n", "TestARemovalEndsWhenTheWorkspaceRootGoes"),
    ("nor-taken-for-the-one-that-was", RUNTIME, "\tif err := p.Here(); err != nil {\n\t\treturn err\n\t}\n\tif err := emptied()", "\tif err := emptied()", "TestARemovalEndsWhenTheWorkspaceRootGoes"),
    ("no-hook-runs-in-one", HOOKS, "\tif g.job.Here != nil {\n", "\tif false && g.job.Here != nil {\n", "TestNoHookRunsInAnotherFolderThanTheJobs"),
    ("no-binding-changes-then", POLICIES, "\t\tif e = p.Here(); e != nil {\n", "\t\tif e = p.Here(); false && e != nil {\n", "TestNoBindingChangesOnceTheRootHasGone"),
    ("nor-is-a-definition-blamed", POLICIES, "\t\t\tif gone := p.Here(); gone != nil {\n\t\t\t\treturn gone\n\t\t\t}\n", "", "TestAMissingBindingWithoutTheRootBlamesNoDefinition"),
    ("no-key-is-revoked-then", PROVISIONING, "\tfor _, key := range keys {\n\t\tif err := p.Here(); err != nil {\n\t\t\treturn err\n\t\t}\n", "\tfor _, key := range keys {\n", "TestNothingMoreIsReleasedOnceTheRootHasGone"),
    ("no-name-is-unbound-then", PROVISIONING, "\tfor _, name := range names {\n\t\tif err := p.Here(); err != nil {\n\t\t\treturn err\n\t\t}\n", "\tfor _, name := range names {\n", "TestNothingMoreIsReleasedOnceTheRootHasGone"),
    ("an-answer-says-why-it-is-refused", INTERVIEW, "\tif errors.As(err, &unusable) {\n", "\tif false && errors.As(err, &unusable) {\n", "TestACreateWhoseRootWentWhileItWaitedEnds"),
    ("an-unread-definition-does-not-declare-nothing", PROVISIONING, "\tif unread != nil || def.Block == nil {\n\t\treturn nil, unread, nil\n", "\tif unread != nil || def.Block == nil {\n\t\treturn nil, nil, nil\n", "TestADefinitionThatCannotBeReadDeclaresNothing"),
    ("an-unread-mark-of-a-create-is-not-none", BACKUP, "\treturn false, fmt.Errorf(\"read the unfinished create: %w\", err)\n", "\treturn false, nil\n", "TestAMarkerThatCannotBeReadIsNotTakenForNone"),
    ("a-delete-looks-in-the-hosts-root", DELETE, "\treturn s.opts.Data.SeeFolder(ctx, root, filepath.Base(folder))\n", "\tthere, _, err := root.SeeFolder(filepath.Base(folder))\n\treturn there, err\n", "TestADeleteTakesNoFolderForGoneWhileItsRootIsAway"),
    ("an-unread-folder-is-no-other", DELETE, "\t\treturn \"\", fmt.Errorf(\"read the workspace folder: %w\", err)\n", "\t\treturn \"\", nil\n", UNREAD),
    ("nor-is-an-unread-repository-there", DELETE, "\t\treturn false, fmt.Errorf(\"read the workspace's repository: %w\", err)\n", "\t\treturn false, nil\n", UNREAD),
    ("a-folder-that-cannot-be-looked-for-does-not-exist-yet", WORKFLOW, "); err == nil {\n\t\treturn nil, &agentprotocol.Error{Kind: KindWorkspaceExists", "); !errors.Is(err, os.ErrNotExist) {\n\t\treturn nil, &agentprotocol.Error{Kind: KindWorkspaceExists", "TestACreateWhoseFolderCannotBeLookedForDoesNotSayThatItExists"),
    ("again-once-the-workspace-is-saved", DELETE, "; err != nil || !still {\n", "; false && (err != nil || !still) {\n", "TestADeleteTakesNoFolderForGoneWhileItsRootIsAway"),
    ("and-before-its-data-go", DELETE, "; err != nil || left {\n", "; false && (err != nil || left) {\n", "TestADeleteTakesNoFolderForGoneWhileItsRootIsAway"),
    ("a-hidden-binding-is-there", POLICIES, "\t\tif err != nil && !errors.Is(err, operator.ErrNotFound) {\n\t\t\treturn agentprotocol.Binding{}, err\n", "\t\tif false && err != nil {\n\t\t\treturn agentprotocol.Binding{}, err\n", "TestABindingIsReadForTheController"),
    ("the-only-hosts-root-fails-the-list", API, "\t\t\tif err := rootUsable(tx, hosts[0].Name); err != nil {\n", "\t\t\tif err := rootUsable(tx, hosts[0].Name); false && err != nil {\n", "TestAWorkspaceRootThatCannotBeUsedIsAnError"),
    ("one-of-several-does-not", API, "\tif report.Silent && singleConnected {\n", "\tif report.Silent {\n", "TestTheRootOfOneHostFailsNoListOfTheOthers"),
    # Which workspace a folder is.
    ("a-folder-that-went-ends-its-workspace", FOLDERS, "\tfor _, id := range []string{folder.ID, assigned} {\n", "\t_ = assigned\n\tfor _, id := range []string{} {\n", "TestAnAssignmentIsNotOfALaterFolder", AGENT),
    ("an-ended-workspace-is-no-later-folder", FOLDERS, "\tif ended, err := t.Ended(id); err != nil || ended {\n", "\tif ended, err := t.Ended(id); err != nil || false && ended {\n", "TestAnAssignmentIsNotOfALaterFolder", AGENT),
    ("an-assignment-is-for-its-own-folder", STORED, "\tif !found || folder.ID == \"\" || folder.ID != id {\n", "\tif _ = folder; !found {\n", "TestAnAssignmentIsNotOfALaterFolder", AGENT),
    ("a-command-too", ASSIGNMENT, "\tif another {\n\t\tpart = \"folder\"\n\t}\n", "", "TestAnAssignmentIsNotOfALaterFolder"),
    ("an-id-that-is-not-known-is-taken", ASSIGNMENT, "\t_, err = tx.Take(given.Workspace, given.WorkspaceID, given.Role)\n", "", "TestAnAssignmentThatIsNotKnownIsTaken"),
    ("not-while-it-is-being-created", FOLDERS, " || role == agentprotocol.RoleCreating {\n\t\treturn false, err\n", " {\n\t\treturn false, err\n", "TestAFolderMadeByHandIsNotTheCreates", CONTROLLER),
    ("nor-by-a-command", ASSIGNMENT, "\tif given.Role == agentprotocol.RoleCreating {\n\t\treturn folder.ID != given.WorkspaceID, nil\n\t}\n", "", HAND_MADE),
    ("which-is-told-that-there-is-none", ASSIGNMENT, "\t\t\t\t\tabsent = given.Role == agentprotocol.RoleCreating\n", "", HAND_MADE),
    ("a-folder-that-goes-ends-no-create", FOLDERS, "\tif role == agentprotocol.RoleCreating {\n\t\tassigned = \"\"\n\t}\n", "\t_ = role\n", "TestACreateRecordsItsBackupRepository", WORKFLOWS),
    ("a-create-ends-the-folder-before-its-own", FOLDERS, "\t\tif before.There {\n", "\t\tif false && before.There {\n", "TestAFolderIsOneWorkspace"),
    ("a-create-says-which-workspace-it-made", PLACE, "\trecorded, err := p.data.made(ctx, p.name, id, p.root.Identity())\n", "\trecorded, err := true, error(nil)\n", "TestACreateRecordsItsBackupRepository", WORKFLOWS),
    ("also-when-it-is-cancelled", RUN, "r.place.Make(context.WithoutCancel(ctx), id)", "r.place.Make(ctx, id)", "TestACreateCancelledAsItMakesItsFolderKeepsItsData", WORKFLOWS),
    ("a-later-folder-is-another-workspace", NAMES, "\tcase id != \"\" && r.Ended == id && r.HasFolder():\n\t\treturn another\n", "", TABLE),
    ("a-command-is-for-the-workspace-it-was-asked-for", COMMANDS, "\t\tif err == nil && job.of != \"\" && job.of", "\t\tif false && job.of", "TestACommandIsForTheWorkspaceThatItWasAskedFor"),
    ("one-that-outlives-its-session-says-that-the-host-was-away", COMMANDS, "errors.Is(err, workspace.ErrNotFound) && now != on {", "errors.Is(err, workspace.ErrNotFound) && false && now != on {", "TestACreateWhoseSessionEndsAsItIsPreparedReachesNobody"),
    ("a-command-on-which-they-do-not-agree-ends", LIFE, "const outdatedAgain = 2\n", "const outdatedAgain = 1 << 30\n", DISAGREE),
    ("and-is-made-anew-after-the-reports", LIFE, "\t\t\tbefore := c.reports.before(job.host)\n", "\t\t\tvar before <-chan struct{}\n", DISAGREE),
    # A move of the backups.
    ("answered-once-the-host-knows", REPORTS, "\treturn none, c.assign(ctx, s)\n", "\tgo func() { _ = c.assign(ctx, s) }()\n\treturn none, nil\n", MOVED),
    ("recorded-once", ASSIGNER, "\tif asked {\n", "\tif asked && before.Refusal != \"\" {\n", MOVED),
    ("a-refusal-is-kept", ASSIGNER, "\t\tvar refusal agentprotocol.Error\n\t\treturn &refusal, json.Unmarshal([]byte(before.Refusal), &refusal)\n", "\t\treturn setRepository(tx, host, p)\n", "TestARefusalOfARecordIsKept"),
    ("a-record-is-of-its-own-host", ASSIGNER, "\tif on != host || id", "\tif false && on != host || id", "TestARecordIsOfAWorkspaceOfItsHost"),
    ("and-of-the-workspace-that-was-moved", ASSIGNER, " || id != p.WorkspaceID {", " || false && id != p.WorkspaceID {", "TestARecordIsOfTheWorkspaceThatWasMoved"),
    ("a-recorded-job-has-succeeded", LIFE, "\tif recorded {\n", "\tif false {\n", RESTARTED),
    ("also-when-it-says-that-it-failed", LIFE, "\tif x.h == getsResult && recorded {\n", "\tif false {\n", "TestAJobThatIsRecordedHasSucceeded"),
    ("also-at-the-next-controller", SESSIONS, "\t\t\tc.recorded[jobOf{r.Host, r.Job}] = true\n", "", "TestAJobThatIsRecordedHasSucceeded"),
    ("a-refused-one-has-not", SESSIONS, "\t\tif r.Refusal == \"\" {\n", "\t\tif true {\n", "TestARefusedRecordStaysRefused"),
    ("stored-before-it-is-asked", RECORDS, "\t\treturn data.Recording(ctx, workspace, job, r.a.process)\n", "\t\treturn nil\n", RESTARTED, CONTROLLER),
    ("the-next-process-waits-to-be-told", STORED, "\t\t} else if undecided {\n", "\t\t} else if false && undecided {\n", RESTARTED, CONTROLLER),
    ("only-a-later-document-decides", STORED, " WHERE recording_process IS NOT ?`, process)", "`)", "TestAnUnansweredRecordKeepsTheRepositoryUnknown"),
    ("a-command-waits-to-be-told", ASSIGNMENT, '\tcase recording != "":\n', '\tcase false && recording != "":\n', "TestAProcessThatStopsWhileItWaitsLeavesTheRepositoryUnknown"),
    ("a-recording-job-holds-the-slot", ASSIGNMENT, 'recording != "" && ok && active.ID() == recording', 'false && recording != "" && ok && active.ID() == recording', "TestAWorkspaceIsBusyWhileItsMoveRecordsTheReply"),
    ("asked-again-in-the-next-session", RECORDS, "\t\tcase <-arrived:\n", "\t\tcase <-arrived:\n\t\t\treturn nil, nil\n", MOVED, CONTROLLER),
    ("no-limit-ends-a-wait-for-the-record", RUN, "\tj.final = true\n\tj.stopTimerLocked()\n", "", "TestAFinalStepThatWaitsOutlivesTheLimit"),
    ("nothing-is-committed-without-a-known-place", COMMITS, "\tif _, err := assigned(context.Background()); err != nil {\n\t\treturn nil, nil, err\n\t}\n", "\t_ = assigned\n", "TestAWorkspaceWithoutAKnownRepositoryIsNotCommitted"),
    ("nor-another-hosts-name", COMMITS, "\tif _, err := assigned(context.Background()); err != nil {\n\t\treturn nil, nil, err\n\t}\n", "\t_ = assigned\n", "TestCommitsAreBackedUpWithoutTheController", MENAGERIE),
    # What an agent reports.
    ("a-slot-is-given-back-after-the-report", ENGINE, "\t\tending(job.workspace)\n", "\t\tgo ending(job.workspace)\n", "TestTheEndOfAJobComesAfterWhatItLeft", AGENT),
    ("an-end-is-sent-after-the-report", EVENTS, "\t\t\t\tc.settle(snap.Workspace)\n", "", "TestTheEndOfAJobComesAfterWhatItLeft"),
    ("a-job-is-reported-in-its-slot", LOOKS, "\tl.settle(workspace)\n\tl.mu.Lock()\n\tawaited :=", "\tl.mu.Lock()\n\tawaited :=", "TestAJobIsReportedInItsSlotWhileTheInventoryWaits"),
    ("a-look-that-answered-is-not-taken-back", LOOKS, "\tif ok && !f.answered {\n", "\tif ok {\n", "TestALookThatAnswersAtTheLastMomentIsNotTakenBack"),
    ("a-docker-that-is-away-says-nothing", LOOKS, "\t\tout.State = agentprotocol.StateUnknown\n\t} else if", "\t\tout.State = agentprotocol.StateNoContainer\n\t} else if", "TestNothingIsConcludedWhileTheHostDoesNotAnswer"),
    ("a-root-that-is-away-says-nothing", LOOKS, "\t\t\tl.trouble(err)\n\t\t\treturn false, \"\", false\n", "\t\t\tl.trouble(err)\n\t\t\treturn false, is, true\n", "TestAbsenceCountsOnlyInTheHostsRoot"),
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
    ("no-import-without-the-root", STEPS, "\tcase !known.Accepts(mark):\n", "\tcase false && !known.Accepts(mark):\n", "TestAStartWithoutTheHostsRootConcludesNothing"),
    ("the-root-that-was-read-is-the-agents", STEPS, "\t\tseen.host = is\n", "\t\tseen.host = \"\"\n", "TestTheRootThatAStartReadsIsTheAgents"),
    ("an-import-compares-the-root-after-each-read", STEPS, "\t\tif now.Identity() != is {\n", "\t\tif false && now.Identity() != is {\n", "TestTheRootCanGoAtEachStepOfAnImport"),
    ("an-unread-definition-leaves-the-selection-to-the-binding", STEPS, "n.Current && (unread != nil || def.Block != nil && n.Name == def.ContainerName)", "n.Current && unread == nil && def.Block != nil && n.Name == def.ContainerName", "TestADeclaredSelectionIsTakenOrWaitsForTheBinding"),
    ("a-new-database-lacks-the-selections", STEPS, "\t\t\t\tif len(known[name].Held.Names) > 0 {\n", "\t\t\t\tif false && len(known[name].Held.Names) > 0 {\n", "TestALostControllerDatabaseTakesTheConfiguredRepository"),
    ("a-new-database-has-the-workspaces-of-the-agent", STEPS, "AddFoundWorkspace(name, own, known[name].Folder.ID)", "AddFoundWorkspace(name, own, \"\")", "TestARestoredDatabaseHasItsWorkspacesAgain", MENAGERIE),
    ("a-found-workspace-keeps-its-id", NAMES, "\tif known == gone {\n", "\tif true || known == gone {\n", "TestAFoundWorkspaceIsTheOneThatItsHostKnows"),
    ("but-not-that-of-the-one-that-went", NAMES, "\tif known == gone {\n", "\tif false && known == gone {\n", "TestAFoundWorkspaceIsTheOneThatItsHostKnows"),
    ("nor-that-of-another-one-here", WORKSPACES, "OR EXISTS (SELECT 1 FROM workspaces WHERE id = ?3) ", "", "TestAFoundWorkspaceIsTheOneThatItsHostKnows", CONTROLLER),
    # The name of the controller's own host.
    ("a-name-is-kept-while-docker-is-away", ROLES, "\t\terr = held.SetName(ctx, has)\n", "\t\terr = nil\n", "TestAHostIsNamedAsDockerNamesIt"),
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
