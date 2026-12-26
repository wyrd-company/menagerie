#!/usr/bin/env python3
"""Prove the agent protocol's and sessions' guards with compiling Go mutants.

Run from any directory:
  python3 scripts/prove-agent-session-guards.py --report report.json
Each mutant breaks one guard in an overlay, so the source stays unchanged, and
has to fail the test that names what the guard is for. The report starts failed
and passes only after the baseline passed and every mutant failed its test.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import re
import subprocess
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


def test(package, name, overlay=None):
    command = ["nice", "-n", "15", "go", "test", "-count=1", "-timeout=60s", "-run", f"^{name}$"]
    if overlay:
        command.append(f"-overlay={overlay}")
    command.append("./" + package)
    env = dict(os.environ, GOFLAGS="-p=2", GOMAXPROCS="4")
    result = subprocess.run(command, cwd=ROOT, env=env, text=True,
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, check=False)
    return result.returncode, result.stdout


def mutate(scratch, mutant):
    name, file, before, after, guard = mutant
    source = (ROOT / file).read_text()
    if source.count(before) != 1:
        raise SystemExit(f"The text mutant {name} replaces occurs {source.count(before)} times in {file}")
    changed = Path(scratch) / (name + ".go")
    changed.write_text(source.replace(before, after))
    overlay = Path(scratch) / (name + ".json")
    overlay.write_text(json.dumps({"Replace": {str(ROOT / file): str(changed)}}))
    code, output = test(str(Path(file).parent), guard, overlay)
    killed = code != 0 and "[build failed]" not in output and (
        re.search(rf"--- FAIL: {guard}\b", output) is not None or "panic: test timed out" in output)
    return {"name": name, "test": guard, "killed": killed, "exitCode": code, "output": output[-4000:]}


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
        code, output = test(package, "(" + "|".join(guards) + ")")
        report["baseline"].append({"package": package, "tests": guards, "exitCode": code, "output": output})
        save()
        if code != 0 or "no tests to run" in output:
            raise SystemExit("The baseline failed: " + output)
    with tempfile.TemporaryDirectory(prefix="menagerie-agent-session-guards-") as scratch:
        with ThreadPoolExecutor(max_workers=4) as pool:
            for result in pool.map(lambda m: mutate(scratch, m), MUTANTS):
                report["mutants"].append(result)
                save()
    survived = [m for m in report["mutants"] if not m["killed"]]
    for m in survived:
        print(f"{m['name']} survived {m['test']} or did not compile:\n{m['output']}")
    if survived:
        raise SystemExit(f"{len(survived)} of {len(MUTANTS)} mutants survived")
    report["outcome"] = "passed"
    save()
    print(f"AGENT_SESSION_GUARDS_PASSED: {len(MUTANTS)} compiling mutants rejected")


if __name__ == "__main__":
    main()
