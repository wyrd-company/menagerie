#!/usr/bin/env python3
"""Prove the guards of approving, replacing and removing hosts with compiling Go mutants.

Run from any directory:
  python3 scripts/prove-host-guards.py --report report.json
Each mutant breaks one promise that the package documentation of controller,
agentsession or agentstore makes about a key, a host or who speaks for it, as
scripts/prove-agent-session-guards.py describes. The sources are not changed.
"""
import importlib.util
from pathlib import Path
import sys

SESSION = "backend/internal/agentsession"
AGENT = "backend/internal/agent"
HELD = "backend/internal/agentstore"
CONTROLLER = "backend/internal/controller"
STORE = "backend/internal/store"
API = "backend/internal/api"
REGISTRY = "backend/internal/registry"
START = "backend/internal/firststart"
SSH = SESSION + "/ssh.go"
DIALS = SESSION + "/agent.go"
KEY = SESSION + "/key.go"
LOOKS = AGENT + "/looks.go"
FOLDERS = HELD + "/folders.go"
ENROLL = CONTROLLER + "/enrollment.go"
SESSIONS = CONTROLLER + "/controller.go"
REPORTS = CONTROLLER + "/reports.go"
ASSIGNER = CONTROLLER + "/assigner.go"
REQUESTS = CONTROLLER + "/hostrequests.go"
COMMANDS = CONTROLLER + "/jobs.go"
LIFE = CONTROLLER + "/life.go"
JOB = CONTROLLER + "/job.go"
POLICIES = CONTROLLER + "/policies.go"
HOSTS = STORE + "/enrollment.go"

# The cases made from the tables in the package documentation of controller.
KEYS = "TestWhatHappensToAKey"
JOBS = "TestWhatHappensToAJob"
REMOVED = "TestARemovedHostTakesItsUnfinishedJobsWithIt"
SAID = "TestWhatAnAgentSaysCountsOnlyWhileItsKeyIsTheHosts"
WORD = "TestNothingIsStoredOnTheWordOfARetiredAgent"
FIRST = "TestTheFirstAssignmentsSayWhatAnAgentHasToHave"
COMES = "TestTheFirstAssignmentsComeWhileTheRootIsDecidedOn"
HEARD = "TestAHostWhoseSessionsEndedIsHeardOfForTheFirstTime"
VERSION = "TestAnotherVersionOfTheProtocolIsShown"
SHOWN = "TestTheHostsAreShownAsTheyLastAnswered"

# name, file, the text it replaces (once), its replacement, the test it fails,
# and that test's package when it is not the file's.
MUTANTS = [
    # Who reaches the port.
    ("strangers-are-limited", SSH, "\tif len(c.strangers) == strangersLimit {\n", "\tif false {\n", "TestStrangersKeepNoAgentOut"),
    ("the-first-stranger-goes", SSH, "\t\t_ = c.strangers[0].Close()\n", "\t\t_ = c.strangers[strangersLimit-1].Close()\n", "TestStrangersKeepNoAgentOut"),
    ("an-approved-agent-is-no-stranger", SSH, "\tmet()\n\tserve(l, peer,", "\tserve(l, peer,", "TestStrangersKeepNoAgentOut"),
    ("a-stranger-that-goes-leaves-its-place", SSH, "\tdefer met()\n", "", "TestAStrangerThatGoesLeavesItsPlace"),
    ("a-replaced-agent-waits-longer", DIALS, "if welcomed && !(errors.As(err, &told) && told.Reason == agentprotocol.Replaced) {", "if _ = errors.As(err, &told); welcomed {", "TestTwoAgentsWithOneKeyDoNotReplaceEachOtherAllTheTime"),
    ("another-end-starts-the-wait-again", DIALS, "told.Reason == agentprotocol.Replaced) {", "told != nil || err != nil) {", "TestAnAgentDialsAtOnceAfterAnotherEnd"),
    ("the-log-says-the-key", KEY, "ssh.FingerprintSHA256(key.PublicKey()), d.Name)", '"a key", d.Name)', "TestAnAgentSaysWhichKeyItHas"),
    ("a-key-that-cannot-be-read-is-kept", KEY, "if errors.Is(err, fs.ErrNotExist) {\n\t\tif _, there := os.Lstat(path); !errors.Is(there, fs.ErrNotExist) {", "if err != nil {\n\t\tif _, there := os.Lstat(path); false && !errors.Is(there, fs.ErrNotExist) {", "TestAKeyIsKept"),
    ("a-link-to-nothing-is-kept", KEY, "if _, there := os.Lstat(path); !errors.Is(there, fs.ErrNotExist) {", "if _, there := os.Lstat(path); false && !errors.Is(there, fs.ErrNotExist) {", "TestAKeyIsKept"),
    # The table of keys.
    ("a-dial-makes-a-key-pending", ENROLL, "\t\t\tdone.then.key = pending\n", "\t\t\t_ = pending\n", KEYS),
    ("only-a-pending-key-is-approved", ENROLL, "\t\tcase s.key == unknown:\n\t\t\treturn refused(ErrUnknownKey)\n", "", KEYS),
    ("the-own-host-is-not-replaced", ENROLL, "\t\tcase s.name == ownHost:\n\t\t\treturn refused(&HostInUseError{fmt.Sprintf(\"%s is the name", "\t\tcase false:\n\t\t\treturn refused(&HostInUseError{fmt.Sprintf(\"%s is the name", KEYS),
    ("an-approval-ends-the-session-before", ENROLL, "\t\t\tdone.ends = agentprotocol.Replaced\n", "\t\t\t_ = agentprotocol.Replaced\n", KEYS),
    ("an-approved-key-is-not-rejected", ENROLL, "\t\tif s.key == approved {\n\t\t\treturn refused(ErrUnknownKey)\n\t\t}\n", "", KEYS),
    ("a-rejected-key-is-unknown", ENROLL, "\t\tdone.then.key = unknown\n\tcase isRemoved:", "\tcase isRemoved:", KEYS),
    ("the-own-host-is-not-removed", ENROLL, "\t\tcase s.name == ownHost:\n\t\t\treturn refused(&HostInUseError{fmt.Sprintf(\"%s is the controller's", "\t\tcase false:\n\t\t\treturn refused(&HostInUseError{fmt.Sprintf(\"%s is the controller's", KEYS),
    ("a-host-with-a-workspace-stays", ENROLL, "\t\tcase len(workspaces) > 0:\n", "\t\tcase false:\n", KEYS),
    ("a-create-under-way-is-a-workspace", STORE + "/workspaces.go", "WHERE host = ? ORDER BY name`, host)", "WHERE host = ? AND creating = 0 ORDER BY name`, host)", "TestAHostWithACreateUnderWayStays", CONTROLLER),
    ("a-removal-ends-the-session", ENROLL, "\t\t\tdone.ends = agentprotocol.HostRemoved\n", "\t\t\t_ = agentprotocol.HostRemoved\n", KEYS),
    ("a-refusal-changes-nothing", ENROLL, "\t\tcase d.refusal != nil:\n\t\t\treturn d.refusal\n", "\t\tcase false:\n", KEYS),
    ("pending-keys-are-limited", ENROLL, "\t\tif len(e.pending) == pendingLimit {\n", "\t\tif false {\n", KEYS),
    ("the-key-that-dialed-longest-ago-goes", ENROLL, "\tif d.then.key == pending {\n", "\tif at >= 0 && d.then.key == pending {\n\t\te.pending = slices.Insert(e.pending, at, key)\n\t} else if d.then.key == pending {\n", "TestTheKeyThatDialedLongestAgoGoes"),
    ("one-decision-at-a-time", ENROLL, "\te := &c.enrollment\n\te.mu.Lock()\n\tdefer e.mu.Unlock()\n", "\te := &c.enrollment\n", "TestDecisionsAtOnceLeaveOneStanding"),
    ("a-session-needs-the-key", SESSIONS, "Approved: c.approved,", "Approved: func(ctx context.Context, peer agentsession.Peer) (bool, error) { _, err := c.approved(ctx, peer); return true, err },", KEYS),
    # What follows for the jobs.
    ("a-removed-host-takes-its-jobs", ENROLL, "\t\tc.leave(host)\n", "", REMOVED),
    ("only-once-it-is-removed", ENROLL, "\tat := e.find(key.Name, key.Fingerprint)\n", "\tif h == isRemoved {\n\t\tc.leave(key.Name)\n\t}\n\tat := e.find(key.Name, key.Fingerprint)\n", REMOVED),
    ("a-job-that-has-ended-stays", LIFE, "\t\tif s.over() {\n\t\t\treturn ended\n\t\t}\n\t\treturn gone\n", "\t\treturn gone\n", REMOVED),
    ("who-waits-for-the-job-hears", LIFE, "if from.unsent(x.h) || x.h == losesHost {", "if from.unsent(x.h) {", JOBS),
    ("who-cancels-the-job-hears", LIFE, "(to == shown || to == ended || to == gone)", "(to == shown || to == ended)", JOBS),
    ("who-watches-the-console-hears", LIFE, "\t\tclose(job.changed)\n", "", REMOVED),
    ("the-console-of-a-forgotten-job-is-over", JOB, "j.state.over() || j.forgotten, j.changed", "j.state.over(), j.changed", REMOVED),
    ("who-answers-hears", SESSIONS, "\t\tcase <-left:\n\t\tcase <-c.ctx.Done():", "\t\tcase <-c.ctx.Done():", "TestAnAnswerIsGivenUpWithItsHost"),
    ("no-job-comes-after-the-host", SESSIONS, "p.process != process || c.removed[host] {", "p.process != process {", "TestAJobThatComesAfterItsHostIsRemovedIsNotKept"),
    ("no-job-comes-with-the-session", SESSIONS, "\tif !s.Over() {\n", "\tif true {\n", "TestAHostThatIsRemovedAsItsSessionBeginsBringsNoJob"),
    ("a-host-that-is-back-has-jobs", SESSIONS, "\t\tdelete(c.removed, host)\n", "", REMOVED),
    # Who speaks for a host.
    ("a-report-needs-the-key", REPORTS, "\t\tif speaks, err = tx.Speaks(host, key); err != nil || !speaks {\n\t\t\treturn err\n\t\t}\n\t\treturn record(tx)\n", "\t\tspeaks = true\n\t\treturn record(tx)\n", SAID),
    ("a-record-needs-the-key", REPORTS, "\t\t\tif speaks, err = tx.Speaks(s.Host(), s.Key()); err != nil || !speaks {\n", "\t\t\tif speaks = true; false {\n", SAID),
    ("assignments-need-the-key", ASSIGNER, "\t\t\tif speaks, err = tx.Speaks(s.Host(), s.Key()); err != nil || !speaks {\n", "\t\t\tif speaks = true; false {\n", SAID),
    ("the-key-is-compared", HOSTS, "AND coalesce(key, '') = ?`, host, key)", "AND ? IS NOT NULL`, host, key)", SAID, CONTROLLER),
    ("a-create-needs-the-host", COMMANDS, "\t\t\t} else if !speaks {\n", "\t\t\t} else if false && !speaks {\n", "TestAHostWithACreateUnderWayStays"),
    ("a-grant-is-relied-on", SESSIONS, "\tstore.Rely(ctx, r.session.Host(), r.session.Key())\n", "", WORD, API),
    ("a-check-is-relied-on", REQUESTS, "\tstore.Rely(ctx, session.Host(), session.Key())\n", "", WORD, API),
    ("each-request-relies-on-what-it-asks", API + "/api.go", "\t\tr = r.WithContext(store.Relying(r.Context()))\n", "\t\t_ = store.Relying\n", WORD),
    ("a-scheduled-check-relies-on-its-host", REGISTRY + "/versions.go", "\tctx = store.Relying(ctx)\n", "", "TestACheckOfARetiredAgentIsNotRecorded"),
    ("a-change-asks-who-was-relied-on", STORE + "/store.go", "\tif changes != before {\n", "\tif false && changes != before {\n", "TestNothingIsStoredOnTheWordOfAnAgentThatIsRetired"),
    ("a-look-relies-on-nobody", STORE + "/store.go", "\tif changes != before {\n", "\tif changes >= before {\n", "TestNothingIsStoredOnTheWordOfAnAgentThatIsRetired"),
    ("an-alert-of-a-host-that-is-gone-is-not-recorded", STORE + "/alerts.go", "SELECT name, ?, ?, ? FROM hosts WHERE name = ? ON CONFLICT", "SELECT ?4, ?1, ?2, ?3 WHERE true ON CONFLICT", "TestAnAlertOfAHostThatIsGoneIsNotRecorded", CONTROLLER),
    # What managers see.
    ("another-version-is-recorded", ENROLL, "return tx.SetProtocol(peer.Name, version)", "return nil", VERSION),
    ("a-session-takes-it-back", HOSTS, "SET described = ?, protocol = NULL WHERE", "SET described = ? WHERE", VERSION, CONTROLLER),
    ("another-key-takes-it-back", HOSTS, "DO UPDATE SET key = excluded.key, protocol = NULL", "DO UPDATE SET key = excluded.key", VERSION, CONTROLLER),
    ("credentials-are-asked-for-as-a-session-opens", SESSIONS, "\tc.spawn(func() { _, _ = c.readCredentials(ctx, s) })\n", "", SHOWN),
    # What is forgotten of a host whose sessions have ended.
    ("credentials-go-with-the-sessions", ENROLL, "\tdelete(c.lastCredentials, host)\n", "", HEARD),
    ("a-late-answer-brings-none-back", REQUESTS, "\tif !s.Over() {\n", "\tif true {\n", HEARD),
    ("the-next-inventory-is-the-first", ENROLL, "\tc.reports.forget(host)\n", "", HEARD),
    ("a-late-inventory-is-not-the-first", REPORTS, "\tif s.Over() {\n", "\tif false {\n", HEARD),
    ("what-is-queued-goes-with-the-host", POLICIES, "\t\t} else if on == \"\" {\n", "\t\t} else if false && on == \"\" {\n", "TestWhatIsQueuedGoesWithTheHost"),
    ("what-another-host-has-queued-stays", POLICIES, "\t\t} else if on == \"\" {\n", "\t\t} else if true || on == \"\" {\n", "TestWhatIsQueuedGoesWithTheHost"),
    ("so-does-what-is-queued-since", POLICIES, "\tif !q.wanted && p.queued[name] == q {\n", "\tif !q.wanted {\n", "TestWhatIsQueuedSinceStays"),
    ("a-retired-agent-forgets-no-job", STORE + "/alerts.go", "err != nil || !speaks {\n", "err != nil || false && !speaks {\n", "TestOnlyWhoSpeaksForAHostForgetsItsJobs"),
    ("a-report-says-when", REPORTS, "\t\t\t\treturn tx.SetReportedAt(host, at)\n\t\t\t},\n\t\t\tthen: func() {\n\t\t\t\tr.c.followed(out)\n", "\t\t\t\treturn nil\n\t\t\t},\n\t\t\tthen: func() {\n\t\t\t\tr.c.followed(out)\n", SHOWN),
    ("a-new-agents-policies-are-applied", ENROLL, "\tc.reports.forget(host)\n", "", "TestThePoliciesOfAReplacedAgentAreAppliedAgain"),
    # An agent whose data are new.
    ("the-first-assignments-say-what-is-there", FOLDERS, "\tif len(names) > 0 {\n\t\tif _, err := t.exec(`DELETE FROM folders`)", "\tif false {\n\t\tif _, err := t.exec(`DELETE FROM folders`)", FIRST, AGENT),
    ("what-else-is-there-proves-nothing", FOLDERS, "`DELETE FROM folders`", "`DELETE FROM folders WHERE false`", COMES),
    ("a-workspace-being-created-has-no-folder", FOLDERS, "\t\tif a.Role != agentprotocol.RoleCreating {\n\t\t\tnames", "\t\tif true {\n\t\t\tnames", FIRST, AGENT),
    ("only-the-first-say-so", FOLDERS, "if told, err := t.told(); err != nil || told {", "if _, err := t.told(); err != nil {", FIRST, AGENT),
    ("no-inventory-before-them", LOOKS, "\tif !told || l.lists(ctx) != nil {\n", "\tif _ = told; l.lists(ctx) != nil {\n", FIRST),
    ("they-let-the-inventory-go", LOOKS, "\tif first {\n\t\tl.tell()\n", "\tif false && first {\n\t\tl.tell()\n", FIRST),
    ("nothing-is-gone-before-them", LOOKS, "\tif told {\n\t\tl.mu.Lock()\n", "\tif _ = told; true {\n\t\tl.mu.Lock()\n", "TestNothingIsGoneBeforeTheFirstAssignments"),
    ("the-root-from-before-them-is-forgotten", LOOKS, "\tif told {\n\t\tl.mu.Lock()\n", "\tif _ = told; true {\n\t\tl.mu.Lock()\n", "TestTheRootFromBeforeTheFirstAssignmentsIsForgotten"),
    ("a-listing-from-before-them-is-not-remembered", LOOKS, "\tif told {\n\t\tl.mu.Lock()\n", "\tl.mu.Lock()\n\ttold = l.told\n\tl.mu.Unlock()\n\tif told {\n\t\tl.mu.Lock()\n", "TestAListingFromBeforeTheFirstAssignmentsSaysNothingAfterThem"),
    ("nor-does-it-end-a-problem", LOOKS, "} else if l.told && l.good.IsZero() {", "} else if false && l.told && l.good.IsZero() {", "TestAListingFromBeforeTheFirstAssignmentsSaysNothingAfterThem"),
    ("no-job-begins-before-them", LOOKS, "\tif !told {\n\t\treturn &workspace.Unusable{", "\tif false && !told {\n\t\treturn &workspace.Unusable{", "TestNoJobRunsBeforeTheFirstAssignments"),
    ("the-root-is-stored-by-what-the-data-say-then", FOLDERS, "} else if taken != accepting || !reflect.DeepEqual(now, known) {", "} else if false && taken != accepting && !reflect.DeepEqual(now, known) {", COMES),
    ("a-root-is-not-stored-over-a-found-workspace", FOLDERS, "} else if taken != accepting || !reflect.DeepEqual(now, known) {", "} else if false && taken != accepting && !reflect.DeepEqual(now, known) {", "TestAWorkspaceIsFoundWhileAnotherRootIsDecidedOn"),
    ("it-is-decided-anew", FOLDERS, "\t\tif err := s.decideFrom(ctx, opened); !errors.Is(err, errDecidedAnew) {\n", "\t\tif err := s.decideFrom(ctx, opened); true {\n", COMES),
    ("a-file-from-before-them-gives-nothing-up", FOLDERS, "SET root_identity = NULL, accepting_root = NULL`", "SET root_identity = NULL`", COMES),
    ("nor-one-from-before-the-last-look", FOLDERS, "SET root_identity = NULL, accepting_root = NULL`", "SET root_identity = NULL, accepting_root = NULL, root_seen_at = NULL`", COMES),
    ("a-replacement-ends-no-workspace", LOOKS, "\tif !told || l.lists(ctx) != nil {\n", "\tif _ = told; l.lists(ctx) != nil {\n", "TestAReplacementWithoutItsWorkspacesEndsNone", CONTROLLER),
    ("a-start-beside-the-controller-knows", START + "/firststart.go", "OpenAgent(ctx, o, append([]string{}, folders...))", "OpenAgent(ctx, o, folders)", "TestAnAgentThatNobodyToldTakesNoRootForItsOwn"),
    ("a-start-alone-does-not", START + "/firststart.go", "\t\ttold := known.Folders != nil\n", "\t\ttold := true\n", "TestAnAgentThatNobodyToldTakesNoRootForItsOwn"),
]


def load_prover():
    path = Path(__file__).resolve().parent / "prove-agent-session-guards.py"
    spec = importlib.util.spec_from_file_location("session_guards", path)
    module = importlib.util.module_from_spec(spec)
    sys.dont_write_bytecode = True
    spec.loader.exec_module(module)
    return module


if __name__ == "__main__":
    load_prover().main(MUTANTS, "HOST", __doc__)
