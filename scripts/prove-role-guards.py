#!/usr/bin/env python3
"""Prove the guards of the roles of a process with compiling Go mutants.

Run from any directory:
  python3 scripts/prove-role-guards.py --report report.json
Each mutant breaks one promise about what a process is by its configuration,
what becomes of the data of a role that it lost or got, or which host a create
is for, as scripts/prove-agent-session-guards.py describes. The sources are not
changed.
"""
import importlib.util
from pathlib import Path
import sys

CONFIG = "backend/internal/config"
START = "backend/internal/firststart"
CONTROLLER = "backend/internal/controller"
API = "backend/internal/api"
SERVICE = "backend/cmd/menagerie"
ROLES = CONFIG + "/roles.go"
STARTS = START + "/roles.go"
ENROLL = CONTROLLER + "/enrollment.go"
REQUESTS = API + "/requests.go"
SELECTION = API + "/selection.go"
STORED = "backend/internal/store/enrollment.go"
NAMES = SERVICE + "/roles.go"

BY_KEY = "TestAKeyWithoutAValueKeepsItsRole"
OTHER = "TestAKeyOfTheOtherRoleIsRefusedByName"
WRONG = "TestControllerErrors"
LEFT = "TestARoleAloneStartsByWhatTheOtherLeft"
DIVISION = "TestAnAgentAloneTakesTheDatabaseThatADivisionLeft"
AGAIN = "TestBothRolesStopOnceTheHostHasItsOwnAgent"
APPROVED = "TestBothRolesStopForAHostThatIsAnApprovedOne"
LATE = "TestAControllerThatGetsAnAgentTakesNothingOver"
WYRWOOD = "TestAHostsOwnWyrwoodDecidesForIt"
OWN = "TestAHostLeftFromBothRolesIsAnyOther"
CREATE = "TestACreateIsForTheHostThatItNames"
ALONE = "TestAnAgentAloneIsNamed"

# name, file, the text it replaces (once), its replacement, the test it fails,
# and that test's package when it is not the file's.
MUTANTS = [
    # What the configuration makes of a process.
    ("a-key-without-a-value-has-its-role", ROLES, "_, ok := given[key]; return ok }", 'n, ok := given[key]; return ok && n.ShortTag() != "!!null" }', BY_KEY),
    ("a-document-without-a-role-is-refused", ROLES, "\tif !r.controller && !r.agent {\n", "\tif !r.controller && !r.agent {\n\t\treturn r, nil\n\t}\n\tif false {\n", "TestADocumentWithoutARoleIsRefused"),
    ("a-controllers-key-needs-the-role", ROLES, "\tif !r.controller {\n", "\tif false && !r.controller {\n", OTHER),
    ("an-agents-key-needs-the-role", ROLES, "\tif !r.agent {\n", "\tif false && !r.agent {\n", OTHER),
    ("a-controller-has-no-controller", ROLES, '\tif r.controller && has("controller") {\n', '\tif false && r.controller && has("controller") {\n', OTHER),
    ("an-agent-alone-has-one", ROLES, "\tif c == nil {\n", "\tif c == nil {\n\t\treturn nil\n\t}\n\tif c == nil {\n", WRONG),
    ("a-host-key-has-its-form", ROLES, "err := wyrwood.ValidHostKey(c.HostKey); err != nil {", "err := wyrwood.ValidHostKey(c.HostKey); false && err != nil {", WRONG),
    ("the-port-is-22", ROLES, '"22")', '"8022")', "TestParseController"),
    # The data of a role that a process does not have.
    ("a-controller-alone-divides-nothing", STARTS, "\tcase stage == store.NotDivided:\n", "\tcase false && stage == store.NotDivided:\n", LEFT),
    ("an-agent-alone-drops-no-registrations", STARTS, "\tif stage == store.Missing {\n", "\tif stage != store.NotDivided {\n", LEFT),
    ("nor-those-of-an-earlier-release", STARTS, "\tif stage == store.Missing {\n", "\tif stage != store.IsDivided {\n", LEFT),
    ("what-a-division-left-is-put-in-place", STARTS, "\tif whole {\n", "\tif false && whole {\n", DIVISION),
    ("unless-it-cannot-be-read", STARTS, "\twhole, err := agentstore.Whole(unfinished)\n\tif err != nil {\n", "\twhole, err := agentstore.Whole(unfinished)\n\tif false && err != nil {\n", DIVISION),
    ("an-agent-alone-is-told-nothing", STARTS, "return OpenAgent(ctx, o, nil)", "return OpenAgent(ctx, o, []string{})", DIVISION),
    # Both roles again.
    ("a-host-with-its-own-agent-stops-both", STARTS, "return h.Name == name }) {\n", "return false && h.Name == name }) {\n", APPROVED),
    ("the-one-that-was-its-own-does-by-the-data", STARTS, "return h.WasOwn }); i >= 0 {", "return h.WasOwn }); false && i >= 0 {", AGAIN),
    ("which-keep-that-it-was", STORED, "SET own = 0, was_own = 1 WHERE", "SET own = 0 WHERE", AGAIN, START),
    ("a-controllers-new-data-have-no-import-open", STARTS, "store.Open(o.Controller, backuprepos.ImportID)", "store.Open(o.Controller, backuprepos.ImportID+100)", LATE),
    ("docker-names-it-without-the-agents-data", STARTS, '\tif name == "" {\n', '\tif false && name == "" {\n', APPROVED),
    ("a-host-without-a-name-is-not-another", STARTS, "o.Runtime.HostName(asked); err != nil {", "o.Runtime.HostName(asked); false && err != nil {", APPROVED),
    ("an-own-host-that-stayed-goes-on", STARTS, "|| slices.ContainsFunc(hosts, func(h store.Host) bool { return h.Own }) {", "|| false {", "TestBothRolesAgainAreAsBefore"),
    ("the-data-keep-the-hosts-name", NAMES, "\t\terr = held.SetName(ctx, has)\n", "\t\terr = held.SetName(ctx, called)\n", "TestAHostIsNamedAsDockerNamesIt"),
    ("a-host-left-behind-is-any-other", ENROLL, "\t\tcase host.Own && !c.opts.Alone:\n", "\t\tcase host.Own:\n", OWN),
    ("the-host-of-this-process-is-not", ENROLL, "\t\tcase host.Own && !c.opts.Alone:\n", "\t\tcase false && host.Own && !c.opts.Alone:\n", "TestWhatHappensToAKey"),
    ("a-key-ends-its-mark", ENROLL, "\t\t\tif c.opts.Alone {\n", "\t\t\tif false && c.opts.Alone {\n", OWN),
    # The name of an agent alone.
    ("the-configurations-name-comes-first", NAMES, "\tname := configured\n\tif name == \"\" {\n", "\tname := configured\n\tif true || name == \"\" {\n", ALONE),
    ("the-last-name-stays", NAMES, "\t\t\tname = before\n", "\t\t\tname = store.LocalHost\n", ALONE),
    ("without-a-name-it-does-not-dial", NAMES, '\t\tcase before == "":\n', '\t\tcase false && before == "":\n', ALONE),
    # A start that fails.
    ("what-was-started-is-closed", SERVICE + "/main.go", "\t\tif err != nil {\n\t\t\town.close()\n", "\t\tif false && err != nil {\n\t\t\town.close()\n", "TestAPartThatDoesNotStartClosesThoseBefore"),
    # The host of a create.
    ("one-of-several-has-to-be-named", REQUESTS, "\tcase len(hosts) > 1:\n", "\tcase false && len(hosts) > 1:\n", CREATE),
    ("only-an-approved-one", REQUESTS, '\tcase name != "":\n', '\tcase false && name != "":\n', CREATE),
    ("without-any-there-is-nowhere", REQUESTS, "\tcase len(hosts) == 0:\n", '\tcase len(hosts) == 0:\n\t\treturn "", nil\n\tcase false:\n', "TestACreateNeedsAnApprovedHost"),
    ("its-agent-is-asked", REQUESTS, "Operation: req.Operation, Host: req.Host,", 'Operation: req.Operation, Host: "local",', CREATE),
    ("its-wyrwood-decides-the-name", SELECTION, "provisions := granted || ", "provisions := false && granted || ", WYRWOOD),
    ("also-while-that-is-silent", SELECTION, 'refused.Kind == "wyrwood-unavailable"; provisions', 'false && refused.Kind == "wyrwood-unavailable"; provisions', "TestCreatePolicyRefusalsHappenBeforeAJob"),
    ("a-manager-is-told-on-which-host", SELECTION, 'is.Name; is.Own {', 'is.Name; is.Own || true {', WYRWOOD),
    ("no-other-operation-takes-one", API + "/api.go", '\tif req.Host != "" && req.Operation != agentprotocol.OperationCreate &&', '\tif false && req.Host != "" && req.Operation != agentprotocol.OperationCreate &&', CREATE),
]


def load_prover():
    path = Path(__file__).resolve().parent / "prove-agent-session-guards.py"
    spec = importlib.util.spec_from_file_location("session_guards", path)
    module = importlib.util.module_from_spec(spec)
    sys.dont_write_bytecode = True
    spec.loader.exec_module(module)
    return module


if __name__ == "__main__":
    load_prover().main(MUTANTS, "ROLE", __doc__)
