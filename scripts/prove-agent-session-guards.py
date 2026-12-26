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
LIFE = SESSION + "/life.go"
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
    ("limit-of-received", CODEC, "if len(line)+len(part) > MaxLine {", "if len(line)+len(part) > MaxLine+1 {",
     "TestTheLargestMessageIsRead"),
    ("limit-is-the-designs", CODEC, "const MaxLine = 64 << 20", "const MaxLine = 32 << 20", "TestTheLargestMessageIsSent"),
    ("limit-stops-an-endless-line", CODEC, "if len(line)+len(part) > MaxLine {", "if whole && len(line)+len(part) > MaxLine {",
     "TestReadLine"),
    ("no-value-in-an-error-of-the-schema", CODEC,
     "\tfor len(invalid.Causes) > 0 {", "\tif invalid != nil {\n\t\treturn err\n\t}\n\tfor len(invalid.Causes) > 0 {",
     "TestErrorsHoldNoValue"),
    ("member-left-out-of-a-type", MESSAGES, '\tMoveID string `json:"moveId,omitzero"`\n', "", "TestTypesHaveTheSchemasMembers"),
    ("nullable-member", MESSAGES, 'Takeover *string `json:"takeover"`', 'Takeover string `json:"takeover"`',
     "TestTypesHaveTheSchemasMembers"),
    ("version-before-the-rest", CONTROLLER, "\tif err != nil || version != agentprotocol.Version {", "\tif err != nil {",
     "TestAnotherVersionIsRefused"),
    ("version-is-told", CONTROLLER, "version, agentprotocol.Version, &GoodbyeError{agentprotocol.ProtocolDiffers})",
     "version, agentprotocol.Version, context.Canceled)", "TestAnotherVersionIsRefused"),
    ("version-of-an-approved-key-only", CONTROLLER, "\t\tif err == nil && !ok {", "\t\tif err == nil && !ok && version == agentprotocol.Version {",
     "TestARetiredKeysVersionIsNotReported"),
    ("first-message-is-a-hello", CODEC, 'if head.Type != "hello" {', 'if head.Type != "hello" && head.Protocol == nil {',
     "TestHelloVersion"),
    ("nothing-before-the-welcome", AGENT,
     'return none, &agentprotocol.InvalidError{Path: "/type", Problem: "a message before the welcome"}',
     "return none, nil", "TestNothingComesBeforeTheWelcome"),
    ("no-second-hello", RUNNING,
     'return &agentprotocol.InvalidError{Path: "/type", Problem: "a first message in a running session"}',
     "return nil", "TestAWrongLineEndsTheSession"),
    ("reply-to-no-request", RUNNING, "if !ok || request.method != reply.Method {", "if !ok {\n\t\treturn nil\n\t}\n\tif request.method != reply.Method {",
     "TestAWrongLineEndsTheSession"),
    ("reply-has-its-requests-method", RUNNING, "if !ok || request.method != reply.Method {", "if !ok {", "TestAReplyHasItsRequestsMethod"),
    ("reply-before-the-end", RUNNING, "\tcase <-s.ctx.Done():\n\t}\n\tselect {\n\tcase r := <-reply:\n\t\treturn r, nil\n\tdefault:\n\t\treturn agentprotocol.Reply{}, s.over()\n\t}\n",
     "\tcase <-s.ctx.Done():\n\t\treturn agentprotocol.Reply{}, s.over()\n\t}\n", "TestAReplyBeforeTheEndCounts"),
    ("silence-is-the-designs", LINK, "silenceLimit = 45 * time.Second", "silenceLimit = 60 * time.Second", "TestASilentSessionEnds"),
    ("silence-is-no-byte", LINK, "\tif n > 0 {\n", "\tif n > 0 && p[n-1] == '\\n' {\n", "TestASlowMessageIsNotSilence"),
    ("silence-before-a-session", SSH, "\ttimer := time.AfterFunc(silenceLimit,", "\ttimer := time.AfterFunc(2*silenceLimit,",
     "TestASilentConnectionIsClosed"),
    ("stop-before-a-session", SSH, "\tstop := context.AfterFunc(ctx, func() { _ = conn.Close() })\n", "\tstop := func() bool { return ctx != nil }\n",
     "TestASilentConnectionIsClosed"),
    ("silence", LINK, "\t\tl.silent.Store(true)\n\t\tl.shut()\n", "\t\tl.silent.Store(true)\n", "TestASilentSessionEnds"),
    ("pings", RUNNING, "\t\tcase <-pings.C:\n\t\t\tline = ping\n", "\t\tcase <-pings.C:\n\t\t\t_ = ping\n\t\t\tcontinue\n",
     "TestADeadNetworkIsNoticed"),
    ("reader-never-waits", RUNNING,
     "\t\tcase s.pong <- struct{}{}:\n\t\tdefault:\n\t\t}\n\tcase agentprotocol.Pong:",
     "\t\tcase s.pong <- struct{}{}:\n\t\tcase <-s.ctx.Done():\n\t\t}\n\tcase agentprotocol.Pong:",
     "TestASideThatWritesStillReads"),
    ("wait-doubles", AGENT, "wait = min(2*wait, lastWait)", "wait = min(wait, lastWait)", "TestTheAgentDialsAgain"),
    ("wait-has-an-end", AGENT, "wait = min(2*wait, lastWait)", "wait = 2 * wait", "TestTheAgentDialsAgain"),
    ("wait-starts-again", AGENT, 'wait, said = firstWait, ""\n\t\t}', 'said = ""\n\t\t}', "TestTheAgentDialsAgain"),
    ("one-place-decides", LIFE, "\tif l.ctx.Err() != nil {\n", "\tif false {\n", "TestTheEndAtEachStepOfTheController"),
    ("one-place-decides-for-the-agent", LIFE, "\tif l.ctx.Err() != nil {\n", "\tif false {\n", "TestTheEndAtEachStepOfTheAgent"),
    ("declined-for-a-reason", LIFE, "\t\treturn l.cause()\n", "\t\treturn nil\n", "TestTheEndAtEachStepOfTheController"),
    ("each-step-is-decided", CONTROLLER, "\t\treturn s.take(stepVersion, func() error {", "\t\treturn func(_ step, do func() error) error { return do() }(stepVersion, func() error {",
     "TestTheEndAtEachStepOfTheController"),
    ("each-step-has-a-case", RUNNING, "\ts.goesOn(stepStarted, func() error {\n",
     "\ts.goesOn(\"prepares\", func() error { return nil })\n\ts.goesOn(stepStarted, func() error {\n",
     "TestTheEndAtEachStepOfTheController"),
    ("ended-is-not-shown", RUNNING, "\treturn s.open && s.ctx.Err() == nil\n", "\treturn s.open\n", "TestTheEndAtEachStepOfTheController"),
    ("one-truth-of-the-end", LIFE, "\tl.ctx, l.cancel = context.WithCancelCause(side)\n",
     "\tl.ctx, l.cancel = context.WithCancelCause(context.Background())\n\tcontext.AfterFunc(side, func() { l.end(stopped) })\n",
     "TestTheEndAtEachStepOfTheController"),
    ("one-truth-for-the-agent", LIFE, "\tl.ctx, l.cancel = context.WithCancelCause(side)\n",
     "\tl.ctx, l.cancel = context.WithCancelCause(context.Background())\n\tcontext.AfterFunc(side, func() { l.end(stopped) })\n",
     "TestTheEndAtEachStepOfTheAgent"),
    ("ended-waits-for-answers", RUNNING, "\ts.answers.Wait()\n", "", "TestTheEndAtEachStepOfTheController"),
    ("ended-follows-starting", RUNNING, "\tif setUp {", "\tif setUp || s != nil {", "TestTheEndAtEachStepOfTheController"),
    ("end-finds-each-connection", CONTROLLER, "\tc.connections[l] = host\n", "\t_ = host\n", "TestTheEndAtEachStepOfTheController"),
    ("end-ends-only-its-host", CONTROLLER, "\t\tif of == host {", "\t\tif of != \"\" {", "TestEachHostHasASession"),
    ("hosts-are-in-order", CONTROLLER, "\tslices.Sort(out)\n", "\t_ = slices.Sort[[]string]\n", "TestEachHostHasASession"),
    ("leaves-only-its-own-place", CONTROLLER, "if s := c.current[host]; s != nil && s.life == l {", "if s := c.current[host]; s != nil {",
     "TestANewSessionReplacesTheOneBefore"),
    ("replaces", CONTROLLER, "\t\tbefore.end(&GoodbyeError{agentprotocol.Replaced})\n\t\t<-before.finished\n", "",
     "TestTheEndAtEachStepOfTheController"),
    ("replaces-in-order", CONTROLLER, "\t\t<-before.finished\n", "", "TestTheEndAtEachStepOfTheController"),
    ("replaced-while-it-waits", CONTROLLER, "\t\t<-before.finished\n", "\t\tselect {\n\t\tcase <-before.finished:\n\t\tcase <-s.ctx.Done():\n\t\t}\n",
     "TestTheEndAtEachStepOfTheController"),
    ("approval-before-the-replacement", CONTROLLER, "\t\tok, err := approved(s.ctx, peer)\n",
     "\t\tc.mu.Lock()\n\t\tif before := c.current[s.host]; before != nil {\n\t\t\tbefore.end(&GoodbyeError{agentprotocol.Replaced})\n\t\t}\n"
     "\t\tc.mu.Unlock()\n\t\tok, err := approved(s.ctx, peer)\n", "TestAFailedLookupLeavesTheHostConnected"),
    ("wait-waits", CONTROLLER, "\tc.serving.Wait()\n", "", "TestTheControllerSaysGoodbye"),
    ("goodbye-arrives", RUNNING, "\ttime.AfterFunc(goodbyeLimit, s.link.close)\n", "\ts.link.close()\n", "TestTheControllerSaysGoodbye"),
    ("goodbye-has-a-limit", RUNNING, "\ttime.AfterFunc(goodbyeLimit, s.link.close)\n", "", "TestTheControllerSaysGoodbye"),
    ("setup-before-the-rest", RUNNING, "\t\t\ts.handler.Starting(s)\n", "\t\t\tgo s.handler.Starting(s)\n",
     "TestNothingIsHandledBeforeStartingReturned"),
    ("nothing-carried-before-the-start", RUNNING, "if !s.isOpen() && s.ctx.Err() == nil {", "if false {",
     "TestASessionCarriesNothingBeforeItStarted"),
    ("reports-after-started", RUNNING, "\t\t\ts.handler.Started(s.ctx, s)\n", "\t\t\tgo s.handler.Started(s.ctx, s)\n",
     "TestReportsArriveInOrder"),
    ("unknown-outcome", RUNNING, 'return fmt.Errorf("%w: %w", ErrEnded, s.cause())', "return s.cause()",
     "TestTheEndOfASessionLeavesARequestUnknown"),
    ("late-reply-is-known", RUNNING, "\t\t// The request stays in waiting, so that its late reply is known.\n",
     "\t\ts.mu.Lock()\n\t\tdelete(s.waiting, request.ID)\n\t\ts.mu.Unlock()\n", "TestARequestCanBeGivenUp"),
    ("host-key", SSH, "got != d.HostKey {", 'got == "" {', "TestAnotherHostKeyIsRefused"),
    ("not-approved", SSH, "\t\tif err == nil && !ok {\n", "\t\tif false && !ok {\n", "TestAnUnknownAgentStartsNoSession"),
    ("lookup-failed", SSH, "\t\tif err == nil && !ok {\n", "\t\terr = nil\n\t\tif !ok {\n", "TestAFailedLookupStartsNoSession"),
    ("approved-still", CONTROLLER, "\t\tif err == nil && !ok {", "\t\tif false && !ok {", "TestAHostRemovedMeanwhileStartsNoSession"),
    ("key-is-told-once-proved", SSH, "\tconfig := serverConfig(c.opts.HostKey)\n",
     "\tconfig := serverConfig(c.opts.HostKey)\n\tprove := config.PublicKeyCallback\n"
     "\tconfig.PublicKeyCallback = func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {\n"
     "\t\t_, _ = c.opts.Approved(c.ctx, Peer{Name: conn.User(), Fingerprint: ssh.FingerprintSHA256(key)})\n"
     "\t\treturn prove(conn, key)\n\t}\n", "TestAKeyIsToldOnlyOnceProved"),
    ("kind-of-a-key", SSH, "if key.Type() != ssh.KeyAlgoED25519 {", "if false {", "TestOnlyAnEd25519KeyGetsIn"),
    ("subsystem-by-name", SSH, "subsystem.Name == agentprotocol.Subsystem\n", "true\n", "TestTheAgentsPortDoesNothingElse"),
    ("subsystem-by-type", SSH, 'ok := request.Type == "subsystem" && ', "ok := ", "TestTheAgentsPortDoesNothingElse"),
    ("name-of-a-host", SSH, "if !agentprotocol.ValidName(conn.User()) {", "if false {", "TestOnlyANameOfAHostGetsIn"),
    ("one-session-a-connection", SSH, "\t\tgo refuseChannels(channels)\n\t\treturn lines",
     "\t\tgo func() {\n\t\t\tfor c := range channels {\n\t\t\t\t_, _, _ = c.Accept()\n\t\t\t}\n\t\t}()\n\t\treturn lines",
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
    parser.add_argument("--only", help="run only the mutants whose name holds this text; the report then stays failed")
    args = parser.parse_args()
    mutants = [m for m in MUTANTS if not args.only or args.only in m[0]]
    report = {"outcome": "failed", "baseline": [], "mutants": []}

    def save():
        args.report.write_text(json.dumps(report, indent=2) + "\n")

    save()
    for package in (PROTOCOL, SESSION):
        guards = sorted({m[4] for m in mutants if str(Path(m[1]).parent) == package})
        if not guards:
            continue
        code, events, output = test(package, "(" + "|".join(guards) + ")")
        report["baseline"].append({"package": package, "tests": guards, "exitCode": code, "output": output[-4000:]})
        save()
        passed = {e.get("Test") for e in events if e.get("Action") == "pass"}
        if code != 0 or not passed.issuperset(guards):
            raise SystemExit("The baseline failed: " + output)
    with tempfile.TemporaryDirectory(prefix="menagerie-agent-session-guards-") as scratch:
        with ThreadPoolExecutor(max_workers=4) as pool:
            for result in pool.map(lambda m: mutate(scratch, m), mutants):
                report["mutants"].append(result)
                save()
    unproved = [m for m in report["mutants"] if m["verdict"] != "killed"]
    for m in unproved:
        print(f"{m['name']}, {m['test']}: {m['verdict']}\n{m['output']}")
    if unproved:
        raise SystemExit(f"{len(unproved)} of {len(mutants)} guards are unproved")
    if len(mutants) != len(MUTANTS):
        print(f"{len(mutants)} of {len(MUTANTS)} mutants ran and were rejected")
        return
    report["outcome"] = "passed"
    save()
    print(f"AGENT_SESSION_GUARDS_PASSED: {len(MUTANTS)} compiling mutants rejected")


if __name__ == "__main__":
    main()
