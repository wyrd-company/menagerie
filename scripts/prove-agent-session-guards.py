#!/usr/bin/env python3
"""Prove the agent protocol's and sessions' guards with compiling Go mutants.

Run from any directory:
  python3 scripts/prove-agent-session-guards.py --report report.json
Each mutant breaks one guard in an overlay, so the source stays unchanged, and
has to fail the test that names what the guard is for by one of that test's own
assertions, as scripts/prove-template-version-guards.py reads them. A run that
panics, times out or does not compile proves nothing. The report starts failed
and passes only after the baseline passed and every mutant failed its test.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parent.parent
PROTOCOL = "backend/internal/agentprotocol"
SESSION = "backend/internal/agentsession"
CODEC = PROTOCOL + "/codec.go"
MESSAGES = PROTOCOL + "/messages.go"
LINK = SESSION + "/link.go"
RUNNING = SESSION + "/session.go"
CONTROLLER = SESSION + "/controller.go"
AGENT = SESSION + "/agent.go"
SSH = SESSION + "/ssh.go"
KEY = SESSION + "/key.go"

# name, file, the text it replaces (once), its replacement, the test it fails.
MUTANTS = [
    ("unknown-member", CODEC, "json.Unmarshal(raw, &v, json.RejectUnknownMembers(true))",
     "json.Unmarshal(raw, &v, json.RejectUnknownMembers(false))", "TestDecodeRefusesWhatTheProtocolDoesNotHave"),
    ("schema-check-of-received", CODEC,
     'if err := check(definitionOf(head.Type, head.Method, head.Error != nil), line); err != nil {',
     'if err := check(definitionOf(head.Type, head.Method, head.Error != nil), line); false && err != nil {',
     "TestDecodeAgreesWithTheSchema"),
    ("schema-check-of-sent", CODEC,
     "if err := check(definitionOf(m.messageType(), methodName, failed), raw); err != nil {",
     "if err := check(definitionOf(m.messageType(), methodName, failed), raw); false && err != nil {",
     "TestEncodeRefusesWhatTheOtherSideWould"),
    ("sender-of-a-type", CODEC, "if only, ok := senders[head.Type]; ok && only != from {",
     "if only, ok := senders[head.Type]; false && ok && only != from {", "TestExamples"),
    ("sender-of-a-request", CODEC, "\t\tif known.from != from {", "\t\tif false && known.from != from {", "TestExamples"),
    ("sender-of-a-reply", CODEC, "\tif known.from == from {", "\tif false && known.from == from {", "TestExamples"),
    ("limit-of-sent", CODEC, "if len(raw) > MaxLine {", "if len(raw) > MaxLine+1 {", "TestALargerMessageIsNotSent"),
    ("limit-of-received", CODEC, "if len(line)+len(part) > MaxLine {", "if len(line)+len(part) > 2*MaxLine {", "TestReadLine"),
    ("member-left-out-of-a-type", MESSAGES, '\tMoveID string `json:"moveId,omitzero"`\n', "", "TestTypesHaveTheSchemasMembers"),
    ("nullable-member", MESSAGES, 'Takeover *string `json:"takeover"`', 'Takeover string `json:"takeover"`',
     "TestTypesHaveTheSchemasMembers"),
    ("version-before-the-rest", CONTROLLER, "if version != agentprotocol.Version {", "if false {", "TestAnotherVersionIsRefused"),
    ("version-is-told", CONTROLLER, "\t\tl.leave(goodbye)\n", "\t\t_ = goodbye\n", "TestAnotherVersionIsRefused"),
    ("first-message-is-a-hello", CODEC, 'if head.Type != "hello" {', 'if head.Type != "hello" && head.Protocol == nil {',
     "TestHelloVersion"),
    ("nothing-before-the-welcome", AGENT,
     'return none, &agentprotocol.InvalidError{Path: "/type", Problem: "a message before the welcome"}',
     "return none, nil", "TestNothingComesBeforeTheWelcome"),
    ("no-second-hello", RUNNING,
     'return &agentprotocol.InvalidError{Path: "/type", Problem: "a first message in a running session"}',
     "return nil", "TestAWrongLineEndsTheSession"),
    ("reply-to-no-request", RUNNING, "if !ok || request.method != reply.Method {", "if !ok {\n\t\treturn nil\n\t}\n\tif false {",
     "TestAWrongLineEndsTheSession"),
    ("silence", LINK, "\t\tl.silent.Store(true)\n\t\tl.shut()\n", "\t\tl.silent.Store(true)\n", "TestASilentSessionEnds"),
    ("silence-is-no-byte", LINK, "\tif n > 0 {\n", "\tif n > 0 && p[n-1] == '\\n' {\n", "TestASlowMessageIsNotSilence"),
    ("pings", RUNNING, "\t\tcase <-pings.C:\n\t\t\tline = ping\n", "\t\tcase <-pings.C:\n\t\t\t_ = ping\n\t\t\tcontinue\n",
     "TestADeadNetworkIsNoticed"),
    ("reader-never-waits", RUNNING,
     "\t\tcase s.pong <- struct{}{}:\n\t\tdefault:\n\t\t}\n\tcase agentprotocol.Pong:",
     "\t\tcase s.pong <- struct{}{}:\n\t\tcase <-s.ctx.Done():\n\t\t}\n\tcase agentprotocol.Pong:",
     "TestASideThatWritesStillReads"),
    ("wait-doubles", AGENT, "wait = min(2*wait, lastWait)", "wait = min(wait, lastWait)", "TestTheAgentDialsAgain"),
    ("wait-has-an-end", AGENT, "wait = min(2*wait, lastWait)", "wait = 2 * wait", "TestTheAgentDialsAgain"),
    ("wait-starts-again", AGENT, 'wait, said = firstWait, ""\n\t\t}', 'said = ""\n\t\t}', "TestTheAgentDialsAgain"),
    ("setup-before-the-rest", RUNNING,
     "\tif starts {\n\t\ts.starting(welcome)\n\t}\n\t// One that ended still writes its goodbye.\n"
     "\tloops.Go(s.read)\n\tloops.Go(s.write)\n",
     "\tloops.Go(s.read)\n\tloops.Go(s.write)\n\tif starts {\n\t\ts.starting(welcome)\n\t}\n",
     "TestNothingIsHandledBeforeStartingReturned"),
    ("nothing-carried-before-the-start", RUNNING, "if !s.isOpen() && s.ctx.Err() == nil {", "if false {",
     "TestASessionCarriesNothingBeforeItStarted"),
    ("answers-beside-started", RUNNING,
     "\tloops.Go(s.read)\n\tloops.Go(s.write)\n\tif !starts {\n\t\treturn\n\t}\n"
     "\tif s.handler.Started != nil && s.isOpen() {\n\t\ts.handler.Started(s.ctx, s)\n\t}\n",
     "\tif starts && s.handler.Started != nil {\n\t\ts.handler.Started(s.ctx, s)\n\t}\n"
     "\tloops.Go(s.read)\n\tloops.Go(s.write)\n\tif !starts {\n\t\treturn\n\t}\n",
     "TestBothSidesCanAskInStarted"),
    ("stop-before-the-start", RUNNING, "\tif s.parent.Err() != nil {", "\tif false {", "TestAStopComesBeforeTheStart"),
    ("approval-before-the-replacement", CONTROLLER, "\tif ok, err := approved(); err != nil {",
     "\tif s := c.sessions[s.host]; s != nil {\n\t\ts.end(&GoodbyeError{agentprotocol.Replaced})\n\t}\n"
     "\tif ok, err := approved(); err != nil {", "TestAFailedLookupLeavesTheHostConnected"),
    ("end-finds-a-candidate", CONTROLLER, "\t\tif s.host == host {", "\t\tif false {",
     "TestARemovalDuringTheLookupIsSeen"),
    ("replaces", CONTROLLER, "\t\tbefore.end(&GoodbyeError{agentprotocol.Replaced})\n\t\t<-before.finished\n", "",
     "TestANewSessionReplacesTheOneBefore"),
    ("replaces-in-order", CONTROLLER, "\t\t<-before.finished\n", "", "TestANewSessionReplacesTheOneBefore"),
    ("goodbye-arrives", RUNNING, "\ttime.AfterFunc(goodbyeLimit, s.link.close)\n", "\ts.link.close()\n",
     "TestTheControllerSaysGoodbye"),
    ("goodbye-has-a-limit", RUNNING, "\ttime.AfterFunc(goodbyeLimit, s.link.close)\n", "", "TestTheControllerSaysGoodbye"),
    ("unknown-outcome", RUNNING, 'return fmt.Errorf("%w: %w", ErrEnded, context.Cause(s.ctx))', "return context.Cause(s.ctx)",
     "TestTheEndOfASessionLeavesARequestUnknown"),
    ("late-reply-is-known", RUNNING, "\t\t// The request stays in waiting, so that its late reply is known.\n",
     "\t\ts.mu.Lock()\n\t\tdelete(s.waiting, request.ID)\n\t\ts.mu.Unlock()\n", "TestARequestCanBeGivenUp"),
    ("host-key", SSH, "got != d.HostKey {", 'got == "" {', "TestAnotherHostKeyIsRefused"),
    ("not-approved", SSH, "\t\tif !approved {\n\t\t\t_ = channel", "\t\tif false {\n\t\t\t_ = channel",
     "TestAnUnknownAgentStartsNoSession"),
    ("lookup-failed", SSH, "\tif err != nil {\n\t\treturn peer, nil, err\n\t}\n\tfor channel", "\tfor channel",
     "TestAFailedLookupStartsNoSession"),
    ("approved-still", CONTROLLER, "\t} else if !ok {\n", "\t} else if !ok && s == nil {\n", "TestAHostRemovedMeanwhileStartsNoSession"),
    ("name-of-a-host", SSH, "if !agentprotocol.ValidName(conn.User()) {", "if false {", "TestOnlyANameOfAHostGetsIn"),
    ("subsystem", SSH, "subsystem.Name == agentprotocol.Subsystem\n", "true\n", "TestTheAgentsPortDoesNothingElse"),
    ("one-session-a-connection", SSH, "\t\tgo refuseChannels(channels)\n\t\treturn peer",
     "\t\tgo func() {\n\t\t\tfor c := range channels {\n\t\t\t\t_, _, _ = c.Accept()\n\t\t\t}\n\t\t}()\n\t\treturn peer",
     "TestTheAgentsPortDoesNothingElse"),
    ("key-is-kept", KEY, "if errors.Is(err, fs.ErrNotExist) {", "if err == nil || errors.Is(err, fs.ErrNotExist) {", "TestAKeyIsKept"),
]


def load_reader():
    """The assertion reader whose self-test runs in task test:scripts."""
    path = ROOT / "scripts/prove-template-version-guards.py"
    spec = importlib.util.spec_from_file_location("version_guards", path)
    module = importlib.util.module_from_spec(spec)
    sys.dont_write_bytecode = True
    spec.loader.exec_module(module)
    return module


READER = load_reader()


def test(package, name, overlay=None):
    command = ["nice", "-n", "15", "go", "test", "-json", "-count=1", "-timeout=60s", "-run", f"^{name}$"]
    if overlay:
        command.append(f"-overlay={overlay}")
    command.append("./" + package)
    env = dict(os.environ, GOFLAGS="-p=2", GOMAXPROCS="4")
    result = subprocess.run(command, cwd=ROOT, env=env, text=True,
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, check=False)
    events = READER.go_events(result.stdout)
    output = "".join(e.get("Output", "") for e in events) or result.stdout
    return result.returncode, events, output


def mutate(scratch, mutant):
    name, file, before, after, guard = mutant
    source = (ROOT / file).read_text()
    if source.count(before) != 1:
        raise SystemExit(f"The text mutant {name} replaces occurs {source.count(before)} times in {file}")
    changed = Path(scratch) / (name + ".go")
    changed.write_text(source.replace(before, after))
    overlay = Path(scratch) / (name + ".json")
    overlay.write_text(json.dumps({"Replace": {str(ROOT / file): str(changed)}}))
    code, events, output = test(str(Path(file).parent), guard, overlay)
    assertion = READER.go_assertion(guard, events)
    if code == 0:
        verdict = "survived"
    elif assertion is not None:
        verdict = "killed"
    elif "test timed out" in output:
        verdict = "timed out"
    else:
        verdict = "failed without an assertion of its test"
    return {"name": name, "test": guard, "verdict": verdict, "assertion": assertion,
            "exitCode": code, "output": output[-4000:]}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--report", type=Path, required=True)
    args = parser.parse_args()
    report = {"outcome": "failed", "baseline": [], "mutants": []}

    def save():
        args.report.write_text(json.dumps(report, indent=2) + "\n")

    save()
    for package in (PROTOCOL, SESSION):
        guards = sorted({m[4] for m in MUTANTS if str(Path(m[1]).parent) == package})
        code, events, output = test(package, "(" + "|".join(guards) + ")")
        report["baseline"].append({"package": package, "tests": guards, "exitCode": code, "output": output[-4000:]})
        save()
        passed = {e.get("Test") for e in events if e.get("Action") == "pass"}
        if code != 0 or not passed.issuperset(guards):
            raise SystemExit("The baseline failed: " + output)
    with tempfile.TemporaryDirectory(prefix="menagerie-agent-session-guards-") as scratch:
        with ThreadPoolExecutor(max_workers=4) as pool:
            for result in pool.map(lambda m: mutate(scratch, m), MUTANTS):
                report["mutants"].append(result)
                save()
    unproved = [m for m in report["mutants"] if m["verdict"] != "killed"]
    for m in unproved:
        print(f"{m['name']}, {m['test']}: {m['verdict']}\n{m['output']}")
    if unproved:
        raise SystemExit(f"{len(unproved)} of {len(MUTANTS)} guards are unproved")
    report["outcome"] = "passed"
    save()
    print(f"AGENT_SESSION_GUARDS_PASSED: {len(MUTANTS)} compiling mutants rejected")


if __name__ == "__main__":
    main()
