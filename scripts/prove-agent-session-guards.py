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

CONTROLLER_CASES = "TestTheEndAtEachStepOfTheController"
AGENT_CASES = "TestTheEndAtEachStepOfTheAgent"
BEHIND_REPORTS = "TestAReplyIsHandedOverAfterTheReportsBeforeIt"

# name, file, the text it replaces (once), its replacement, the test it fails.

# What the package documentation of agentsession promises, in its order. Each
# promise is broken in the code that keeps it, and a case made from its table of
# steps has to see it, or the test named for the promise.
PROMISES = [
    # A stop is an end as soon as it is made.
    ('one-truth-of-the-end', LIFE,
     '\tl.ctx, l.cancel = context.WithCancelCause(side)\n',
     '\tl.ctx, l.cancel = context.WithCancelCause(context.Background())\n\tcontext.AfterFunc(side, func() { l.end(stopped) })\n', CONTROLLER_CASES),
    ('one-truth-for-the-agent', LIFE,
     '\tl.ctx, l.cancel = context.WithCancelCause(side)\n',
     '\tl.ctx, l.cancel = context.WithCancelCause(context.Background())\n\tcontext.AfterFunc(side, func() { l.end(stopped) })\n', AGENT_CASES),
    # A removal is an end, from the key on.
    ('end-finds-each-connection', CONTROLLER,
     '\tc.connections[l] = host\n',
     '\t_ = host\n', CONTROLLER_CASES),
    # A replacement ends the connection that came there before, and the last to come stays.
    ('replaces', CONTROLLER,
     '\t\tbefore.end(&GoodbyeError{agentprotocol.Replaced})\n\t\t<-before.finished\n',
     '', CONTROLLER_CASES),
    ('the-last-to-come-stays', CONTROLLER,
     '\tc.current[s.host] = s\n',
     '\tif before == nil {\n\t\tc.current[s.host] = s\n\t}\n', CONTROLLER_CASES),
    # A goodbye is an end on the agent's side.
    ('a-goodbye-ends', RUNNING,
     '\t\treturn &GoodbyeError{m.Reason}\n',
     '\t\treturn nil\n', AGENT_CASES),
    # A lost connection is an end: it closed, broke the protocol or was silent for 45 seconds.
    ('a-closed-connection-ends', RUNNING,
     '\t\tif err != nil {\n\t\t\ts.end(err)\n\t\t}\n\t}\n\ts.link.drain()\n',
     '\t\tif err != nil {\n\t\t\ttime.AfterFunc(time.Minute, func() { s.end(err) })\n\t\t\treturn\n\t\t}\n\t}\n\ts.link.drain()\n', CONTROLLER_CASES),
    ('a-broken-line-ends', RUNNING,
     '\tif err != nil {\n\t\treturn err\n\t}\n\tswitch m := message.(type) {',
     '\tif err != nil {\n\t\treturn nil\n\t}\n\tswitch m := message.(type) {', AGENT_CASES),
    ('silence-ends', LINK,
     'silenceLimit = 45 * time.Second',
     'silenceLimit = 60 * time.Second', CONTROLLER_CASES),
    # A step that failed is an end.
    ('a-failed-dial-ends', AGENT,
     'conn, err = opts.Dial(l.ctx); return err }',
     'conn, err = opts.Dial(l.ctx)\n\t\tif conn == nil {\n\t\t\tr, _ := io.Pipe()\n\t\t\tconn, err = struct {\n\t\t\t\tio.Reader\n\t\t\t\tio.Writer\n\t\t\t\tio.Closer\n\t\t\t}{r, io.Discard, r}, nil\n\t\t}\n\t\treturn err\n\t}', AGENT_CASES),
    ('a-failed-key-lookup-ends', SSH,
     '\tok, err := c.opts.Approved(l.ctx, peer)\n\tif err != nil {\n\t\treturn nil, err\n\t}\n',
     '\tok, _ := c.opts.Approved(l.ctx, peer)\n', CONTROLLER_CASES),
    ('a-refused-key-ends', SSH,
     '\tif !ok {\n\t\t// The agent learns',
     '\tif false && !ok {\n\t\t// The agent learns', CONTROLLER_CASES),
    ('a-failed-approval-ends', CONTROLLER,
     '\t\tok, err := approved(s.ctx, peer)\n',
     '\t\tok, err := approved(s.ctx, peer)\n\t\terr = nil\n', CONTROLLER_CASES),
    ('a-refused-approval-ends', CONTROLLER,
     '\t\tif err == nil && !ok {',
     '\t\tif false && !ok {', CONTROLLER_CASES),
    ('a-failed-welcome-ends', RUNNING,
     'func() error { return s.link.write(welcome) }',
     'func() error { _ = s.link.write(welcome); return nil }', CONTROLLER_CASES),
    # The steps come in their order.
    ('welcome-after-the-setup', RUNNING,
     '\tsetUp := s.goesOn(stepStarting',
     '\tif s.side == agentprotocol.Controller {\n\t\ts.goesOn(stepWelcome, func() error { return s.link.write(welcome) })\n\t}\n\tsetUp := s.goesOn(stepStarting', CONTROLLER_CASES),
    # A step begins only if the end has not come, and is decided once.
    ('one-place-decides', LIFE,
     '\tif l.ctx.Err() != nil {\n',
     '\tif false {\n', CONTROLLER_CASES),
    ('one-place-decides-for-the-agent', LIFE,
     '\tif l.ctx.Err() != nil {\n',
     '\tif false {\n', AGENT_CASES),
    ('declined-for-a-reason', LIFE,
     '\t\treturn l.cause()\n',
     '\t\tif at == stepKey {\n\t\t\treturn l.cause()\n\t\t}\n\t\treturn nil\n', CONTROLLER_CASES),
    ('each-step-is-decided', CONTROLLER,
     '\t\treturn s.take(stepVersion, func() error {',
     '\t\treturn func(_ step, do func() error) error { return do() }(stepVersion, func() error {', CONTROLLER_CASES),
    ('each-step-has-a-case', RUNNING,
     '\ts.goesOn(stepStarted, func() error {\n',
     '\ts.goesOn("prepares", func() error { return nil })\n\ts.goesOn(stepStarted, func() error {\n', CONTROLLER_CASES),
    # Version is the last step of a connection that speaks another one.
    ('version-is-the-last-step', CONTROLLER,
     '\t\t\treturn fmt.Errorf("its agent speaks version %d of the protocol and this controller %d: %w", version, agentprotocol.Version, &GoodbyeError{agentprotocol.ProtocolDiffers})\n',
     '\t\t\treturn nil\n', CONTROLLER_CASES),
    # The replacement waits until the last call of the session before returned, also when its own end comes.
    ('replaces-in-order', CONTROLLER,
     '\t\t<-before.finished\n',
     '', CONTROLLER_CASES),
    ('replaced-while-it-waits', CONTROLLER,
     '\t\t<-before.finished\n',
     '\t\tselect {\n\t\tcase <-before.finished:\n\t\tcase <-s.ctx.Done():\n\t\t}\n', CONTROLLER_CASES),
    # The agent gets the goodbye, and the connection closes.
    ('a-goodbye-is-told', RUNNING,
     '\t\t\t\t_ = s.link.write(goodbye)\n',
     '\t\t\t\t_ = goodbye\n', CONTROLLER_CASES),
    ('closes-after-a-goodbye', RUNNING,
     '\ttime.AfterFunc(goodbyeLimit, s.link.close)\n',
     '', CONTROLLER_CASES),
    ('closes-without-a-goodbye', RUNNING,
     '\tif s.goodbye() == nil {\n\t\ts.link.close()\n\t\treturn\n',
     '\tif s.goodbye() == nil {\n\t\treturn\n', AGENT_CASES),
    # Ended is called exactly once when Starting was, as the last call, and never otherwise.
    ('ended-follows-each-starting', RUNNING,
     '\t\t\tif s.handler.Ended != nil {\n\t\t\t\ts.handler.Ended(s, s.cause())\n\t\t\t}\n',
     '\t\t\tif s.handler.Ended != nil && (s.side == agentprotocol.Controller || !errors.Is(s.cause(), context.Canceled)) {\n\t\t\t\ts.handler.Ended(s, s.cause())\n\t\t\t}\n', AGENT_CASES),
    ('ended-once', RUNNING,
     '\t\t\tif s.handler.Ended != nil {\n\t\t\t\ts.handler.Ended(s, s.cause())\n\t\t\t}\n',
     '\t\t\tif s.handler.Ended != nil {\n\t\t\t\ts.handler.Ended(s, s.cause())\n\t\t\t}\n\t\t\tif s.handler.Ended != nil {\n\t\t\t\ts.handler.Ended(s, s.cause())\n\t\t\t}\n', CONTROLLER_CASES),
    ('ended-only-after-starting', RUNNING,
     '\tif setUp {',
     '\tif setUp || s != nil {', CONTROLLER_CASES),
    ('ended-waits-for-answers', RUNNING,
     '\ts.answers.Wait()\n',
     '', CONTROLLER_CASES),
    # The context of each call ends with the session.
    ('context-of-dial', AGENT,
     'opts.Dial(l.ctx)',
     'opts.Dial(context.WithoutCancel(l.ctx))', AGENT_CASES),
    ('context-of-the-key-lookup', SSH,
     'c.opts.Approved(l.ctx, peer)',
     'c.opts.Approved(context.WithoutCancel(l.ctx), peer)', CONTROLLER_CASES),
    ('context-of-the-approval', CONTROLLER,
     'approved(s.ctx, peer)',
     'approved(context.WithoutCancel(s.ctx), peer)', CONTROLLER_CASES),
    ('context-of-the-version', CONTROLLER,
     'c.opts.ProtocolDiffers(s.ctx,',
     'c.opts.ProtocolDiffers(context.WithoutCancel(s.ctx),', CONTROLLER_CASES),
    ('context-of-started', RUNNING,
     's.handler.Started(s.ctx, s)',
     's.handler.Started(context.WithoutCancel(s.ctx), s)', CONTROLLER_CASES),
    ('context-of-received', RUNNING,
     's.handler.Received(s.ctx, s, report)',
     's.handler.Received(context.WithoutCancel(s.ctx), s, report)', CONTROLLER_CASES),
    ('context-of-answer', RUNNING,
     's.handler.Answer(s.ctx, s, params)',
     's.handler.Answer(context.WithoutCancel(s.ctx), s, params)', AGENT_CASES),
    # From the end on Session and Hosts do not show it, and Call and Send fail with ErrEnded.
    ('session-hides-the-ended', CONTROLLER,
     '\tif s == nil || !s.isOpen() {',
     '\tif s == nil || !s.open {', CONTROLLER_CASES),
    ('hosts-hides-the-ended', CONTROLLER,
     '\t\tif s.isOpen() {\n',
     '\t\tif s.open {\n', CONTROLLER_CASES),
    ('call-fails-after-the-end', RUNNING,
     '\tif err := s.carries(); err != nil {\n\t\tif sends != nil && errors.Is(err, ErrEnded) {\n\t\t\terr = notSent(s.cause())\n\t\t}\n\t\treturn agentprotocol.Reply{}, err\n',
     '\tif err := s.carries(); err != nil {\n\t\tif sends != nil && errors.Is(err, ErrEnded) {\n\t\t\terr = notSent(s.cause())\n\t\t}\n\t\treturn agentprotocol.Reply{}, nil\n', CONTROLLER_CASES),
    ('send-fails-after-the-end', RUNNING,
     '\tif err := s.carries(); err != nil {\n\t\treturn err\n',
     '\tif err := s.carries(); err != nil {\n\t\treturn nil\n', AGENT_CASES),
    ('the-end-is-named', RUNNING,
     'return fmt.Errorf("%w: %w", ErrEnded, s.cause())',
     'return s.cause()', CONTROLLER_CASES),
    # Nothing happens until Starting returned, and it is not shown and carries nothing.
    ('setup-before-the-rest', RUNNING,
     '\t\t\ts.handler.Starting(s)\n',
     '\t\t\tgo s.handler.Starting(s)\n', AGENT_CASES),
    ('not-shown-before-the-setup', RUNNING,
     '\tsetUp := s.goesOn(stepStarting',
     '\ts.open = true\n\tsetUp := s.goesOn(stepStarting', CONTROLLER_CASES),
    ('carries-nothing-before-the-start', RUNNING,
     '\t\treturn ErrNotStarted\n',
     '\t\treturn nil\n', AGENT_CASES),
    ('session-shows-nothing-before-the-setup', CONTROLLER,
     '\tif s == nil || !s.isOpen() {',
     '\tif s == nil || s.open && !s.isOpen() {', CONTROLLER_CASES),
    ('hosts-shows-nothing-before-the-setup', CONTROLLER,
     '\t\tif s.isOpen() {\n',
     '\t\tif !s.open || s.isOpen() {\n', CONTROLLER_CASES),
    ('call-waits-for-the-start', RUNNING,
     '\tif err := s.carries(); err != nil {\n\t\tif sends != nil && errors.Is(err, ErrEnded) {\n\t\t\terr = notSent(s.cause())\n\t\t}\n',
     '\tif err := s.carries(); err != nil && !errors.Is(err, ErrNotStarted) {\n\t\tif sends != nil && errors.Is(err, ErrEnded) {\n\t\t\terr = notSent(s.cause())\n\t\t}\n', AGENT_CASES),
    ('send-waits-for-the-start', RUNNING,
     '\tif err := s.carries(); err != nil {\n\t\treturn err\n',
     '\tif err := s.carries(); err != nil && !errors.Is(err, ErrNotStarted) {\n\t\treturn err\n', AGENT_CASES),
    # The other side hears nothing until Starting returned, no ping either.
    ('silent-until-the-setup', RUNNING,
     '\tdefer close(s.finished)\n\tsetUp := s.goesOn(stepStarting',
     '\tdefer close(s.finished)\n\tloops.Go(s.write)\n\tsetUp := s.goesOn(stepStarting', "TestNothingIsSentUntilStartingReturned"),
    # Started can make requests and send reports.
    ('started-can-ask', RUNNING,
     '\tloops.Go(s.read)\n\tloops.Go(s.write)\n\t// Started waits for replies, and those for the reports before them.\n\tvar started sync.WaitGroup\n\tbegun := make(chan struct{})\n',
     '\tvar started sync.WaitGroup\n\tbegun := make(chan struct{})\n\tloops.Go(func() { <-begun; started.Wait(); s.read() })\n\tloops.Go(func() { <-begun; started.Wait(); s.write() })\n', AGENT_CASES),
    ('started-can-report', RUNNING,
     '\treturn s.put(ctx, outgoing{line: line})\n}\n\n// Call makes',
     '\t_ = line\n\treturn nil\n}\n\n// Call makes', AGENT_CASES),
    # Answer is called at most once for each request, also while Started runs.
    ('answered-once', RUNNING,
     '\t\ts.answer(m)\n',
     '\t\ts.answer(m)\n\t\ts.answer(m)\n', CONTROLLER_CASES),
    ('answered-beside-started', RUNNING,
     '\t\ts.goesOn(stepAnswer, func() error {\n',
     '\t\ttime.Sleep(1500 * time.Millisecond)\n\t\ts.goesOn(stepAnswer, func() error {\n', CONTROLLER_CASES),
    # And Answer runs beside itself.
    ('answered-beside-itself', RUNNING,
     '\t\ts.answer(m)\n',
     '\t\ts.answer(m)\n\t\ts.answers.Wait()\n', CONTROLLER_CASES),
    # And beside Received.
    ('answered-beside-received', RUNNING,
     '\t\ts.mu.Lock()\n\t\ts.arrives(arrival{report: m})\n\t\ts.mu.Unlock()\n',
     '\t\tif s.handler.Received != nil {\n\t\t\ts.handler.Received(s.ctx, s, m)\n\t\t}\n', "TestAnswerRunsBesideEachOtherCall"),
    ('received-beside-answer', RUNNING,
     '\t\ts.goesOn(stepReceived, func() error {\n',
     '\t\ts.answers.Wait()\n\t\ts.goesOn(stepReceived, func() error {\n', "TestReceivedRunsBesideAnswer"),
    ('received-before-the-next-request', RUNNING,
     '\t\ts.answer(m)\n\tcase agentprotocol.Report:\n\t\ts.mu.Lock()\n\t\ts.arrives(arrival{report: m})\n\t\ts.mu.Unlock()\n',
     '\t\tselect {\n\t\tcase s.arrived <- struct{}{}:\n\t\tdefault:\n\t\t}\n\t\ts.answer(m)\n\tcase agentprotocol.Report:\n\t\ts.mu.Lock()\n\t\ts.inbox = append(s.inbox, arrival{report: m})\n\t\ts.mu.Unlock()\n', "TestAnswerRunsBesideEachOtherCall"),
    # Two sides can wait for each other's replies in Started.
    ('both-sides-can-ask', RUNNING,
     '\t\ts.goesOn(stepAnswer, func() error {\n',
     '\t\tfor n := 1; n > 0 && s.ctx.Err() == nil; time.Sleep(time.Second) {\n\t\t\ts.mu.Lock()\n\t\t\tn = len(s.waiting)\n\t\t\ts.mu.Unlock()\n\t\t}\n\t\ts.goesOn(stepAnswer, func() error {\n', "TestBothSidesCanAskInStarted"),
    # A request that arrives with the end is dropped.
    ('dropped-with-the-end', RUNNING,
     '\t\ts.goesOn(stepAnswer, func() error {\n',
     '\t\ts.watch(s.life, stepAnswer, false)\n\t\ts.watch(s.life, stepAnswer, true)\n\t\tfunc(_ step, do func() error) { _ = do() }(stepAnswer, func() error {\n', CONTROLLER_CASES),
    # Received is called with one report at a time, in their order.
    ('one-report-at-a-time', RUNNING,
     '\t\t\t\ts.handler.Received(s.ctx, s, report)\n',
     '\t\t\t\tgo s.handler.Received(s.ctx, s, report)\n', CONTROLLER_CASES),
    ('reports-in-order', RUNNING,
     '\t\t\tnext := s.inbox[0]\n\t\t\ts.inbox[0] = arrival{}\n\t\t\ts.inbox = s.inbox[1:]\n',
     '\t\t\tnext := s.inbox[len(s.inbox)-1]\n\t\t\ts.inbox = s.inbox[:len(s.inbox)-1]\n', CONTROLLER_CASES),
    # A reply is handed over once the reports before it were taken.
    ('a-reply-waits-for-the-reports-before-it', RUNNING,
     '\tif len(s.inbox) == 0 && !s.handing {\n',
     '\tif true {\n', BEHIND_REPORTS),
    ('and-for-the-one-that-is-being-taken', RUNNING,
     '\tif len(s.inbox) == 0 && !s.handing {\n',
     '\tif len(s.inbox) == 0 {\n', BEHIND_REPORTS),
    ('not-for-those-after-it', RUNNING,
     '\ts.inbox = append(s.inbox, a)\n',
     '\tat := len(s.inbox)\n\tfor a.report != nil && at > 0 && s.inbox[at-1].report == nil {\n\t\tat--\n\t}\n\ts.inbox = append(s.inbox[:at:at], append([]arrival{a}, s.inbox[at:]...)...)\n', BEHIND_REPORTS),
    # Started waits for a reply behind a report, so the report is taken meanwhile.
    ('reports-beside-started', RUNNING,
     '\t<-begun\n\tfor report := s.next()',
     '\t<-begun\n\tstarted.Wait()\n\tfor report := s.next()', BEHIND_REPORTS),
    ('ended-after-started', RUNNING,
     '\t\t\t\ts.handler.Started(s.ctx, s)\n',
     '\t\t\t\tgo s.handler.Started(s.ctx, s)\n', CONTROLLER_CASES),
    # A connection that does not come as far as the replacement leaves the running session as it is.
    ('approval-before-the-replacement', CONTROLLER,
     '\t\tok, err := approved(s.ctx, peer)\n',
     '\t\tc.mu.Lock()\n\t\tif before := c.current[s.host]; before != nil {\n\t\t\tbefore.end(&GoodbyeError{agentprotocol.Replaced})\n\t\t}\n\t\tc.mu.Unlock()\n\t\tok, err := approved(s.ctx, peer)\n', CONTROLLER_CASES),
    ('leaves-only-its-own-place', CONTROLLER,
     'if s := c.current[host]; s != nil && s.life == l {',
     'if s := c.current[host]; s != nil {', CONTROLLER_CASES),
    # Wait and Run return after the last call.
    ('wait-waits', CONTROLLER,
     '\tc.serving.Wait()\n',
     '', CONTROLLER_CASES),
    ('run-waits', AGENT,
     '\ts.run(nil, "connected to the controller, Menagerie "+welcome.ControllerVersion)\n',
     '\tgo s.run(nil, "connected to the controller, Menagerie "+welcome.ControllerVersion)\n\t<-s.ctx.Done()\n', AGENT_CASES),
    # Run dials again when a session ends.
    ('dials-again', AGENT,
     '\t\tif welcomed {\n',
     '\t\tif welcomed {\n\t\t\t<-ctx.Done()\n\t\t\treturn\n\t\t}\n\t\tif false {\n', AGENT_CASES),
    # The session sends nothing again by itself.
    ('asks-once', RUNNING,
     '\tif err := s.put(ctx, outgoing{line, ctx, sends, make(chan error, 1)}); err != nil {\n',
     '\t_ = s.put(ctx, outgoing{line, ctx, sends, make(chan error, 1)})\n\tif err := s.put(ctx, outgoing{line, ctx, sends, make(chan error, 1)}); err != nil {\n', AGENT_CASES),
    ('reports-once', RUNNING,
     '\treturn s.put(ctx, outgoing{line: line})\n}\n\n// Call makes',
     '\t_ = s.put(ctx, outgoing{line: line})\n\treturn s.put(ctx, outgoing{line: line})\n}\n\n// Call makes', AGENT_CASES),
    # A request that can be kept back: its sender decides, and knows when nothing was sent.
    ('kept-back-by-its-sender', RUNNING,
     '\tout.decided <- err\n\treturn err == nil\n',
     '\tout.decided <- err\n\treturn true\n', "TestARequestIsWrittenOnceItsSenderSaysSo"),
    ('decided-before-it-is-written', RUNNING,
     '\t\t\tif out.sends != nil && !s.accepts(out) {\n\t\t\t\tcontinue\n\t\t\t}\n',
     '\t\t\tif out.sends != nil {\n\t\t\t\tif err := s.link.write(out.line); err != nil {\n\t\t\t\t\ts.end(err)\n\t\t\t\t}\n\t\t\t\ts.accepts(out)\n\t\t\t\tcontinue\n\t\t\t}\n', "TestARequestIsWrittenOnceItsSenderSaysSo"),
    ('not-decided-after-the-end', RUNNING,
     '\tcase s.ctx.Err() != nil:\n\t\terr = notSent(s.cause())\n',
     '', "TestARequestIsNotSentAfterTheEnd"),
    ('not-decided-for-who-has-given-up', RUNNING,
     '\tcase out.ctx.Err() != nil:\n\t\t// The writer can take a line of a caller who has given up.\n\t\terr = notSent(out.ctx.Err())\n',
     '', "TestARequestIsNotSentForACallerWhoHasGivenUp"),
    ('not-sent-is-a-kind-of-its-own', RUNNING,
     'fmt.Errorf("%w: %w", ErrNotSent, cause)',
     'fmt.Errorf("%w: %w", ErrEnded, cause)', "TestARequestIsNotSentAfterTheEnd"),
    ('not-sent-when-the-end-comes-first', RUNNING,
     '\t\treturn notSent(s.cause())\n',
     '\t\treturn s.over()\n', "TestARequestIsNotSentAfterTheEnd"),
    ('not-sent-when-it-is-given-up-first', RUNNING,
     '\t\treturn notSent(ctx.Err())\n',
     '\t\treturn ctx.Err()\n', "TestARequestIsNotSentAfterTheEnd"),
    ('not-sent-in-a-session-that-has-ended', RUNNING,
     '\t\tif sends != nil && errors.Is(err, ErrEnded) {\n\t\t\terr = notSent(s.cause())\n\t\t}\n',
     '', "TestARequestIsNotSentAfterTheEnd"),
    ('unknown-once-it-was-decided', RUNNING,
     '\tdefault:\n\t\treturn agentprotocol.Reply{}, s.over()\n',
     '\tdefault:\n\t\treturn agentprotocol.Reply{}, notSent(s.cause())\n', "TestARequestThatMayHaveArrivedIsUnknown"),
]

MUTANTS = PROMISES + [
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
    ("silence-is-no-byte", LINK, "\tif n > 0 {\n", "\tif n > 0 && p[n-1] == '\\n' {\n", "TestASlowMessageIsNotSilence"),
    ("silence-before-a-session", SSH, "\ttimer := time.AfterFunc(silenceLimit,", "\ttimer := time.AfterFunc(2*silenceLimit,",
     "TestASilentConnectionIsClosed"),
    ("stop-before-a-session", SSH, "\tstop := context.AfterFunc(ctx, func() { _ = conn.Close() })\n", "\tstop := func() bool { return ctx != nil }\n",
     "TestASilentConnectionIsClosed"),
    ("pings", RUNNING, "\t\tcase <-pings.C:\n\t\t\tline = ping\n", "\t\tcase <-pings.C:\n\t\t\t_ = ping\n\t\t\tcontinue\n",
     "TestADeadNetworkIsNoticed"),
    ("reader-never-waits", RUNNING,
     "\t\tcase s.pong <- struct{}{}:\n\t\tdefault:\n\t\t}\n\tcase agentprotocol.Pong:",
     "\t\tcase s.pong <- struct{}{}:\n\t\tcase <-s.ctx.Done():\n\t\t}\n\tcase agentprotocol.Pong:",
     "TestASideThatWritesStillReads"),
    ("wait-doubles", AGENT, "wait = min(2*wait, lastWait)", "wait = min(wait, lastWait)", "TestTheAgentDialsAgain"),
    ("wait-has-an-end", AGENT, "wait = min(2*wait, lastWait)", "wait = 2 * wait", "TestTheAgentDialsAgain"),
    ("wait-starts-again", AGENT, 'wait, said = firstWait, ""\n\t\t}', 'said = ""\n\t\t}', "TestTheAgentDialsAgain"),
    ("end-ends-only-its-host", CONTROLLER, "\t\tif of == host {", "\t\tif of != \"\" {", "TestEachHostHasASession"),
    ("hosts-are-in-order", CONTROLLER, "\tslices.Sort(out)\n", "\t_ = slices.Sort[[]string]\n", "TestEachHostHasASession"),
    ("late-reply-is-known", RUNNING, "\t\t// The request stays in waiting, so that its late reply is known.\n",
     "\t\ts.mu.Lock()\n\t\tdelete(s.waiting, request.ID)\n\t\ts.mu.Unlock()\n", "TestARequestCanBeGivenUp"),
    ("host-key", SSH, "got != d.HostKey {", 'got == "" {', "TestAnotherHostKeyIsRefused"),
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


def package_of(mutant):
    return mutant[5] if len(mutant) > 5 else str(Path(mutant[1]).parent)


def mutate(scratch, mutant):
    name, file, before, after, guard = mutant[:5]
    source = (ROOT / file).read_text()
    if source.count(before) != 1:
        raise SystemExit(f"The text mutant {name} replaces occurs {source.count(before)} times in {file}")
    changed = Path(scratch) / (name + ".go")
    changed.write_text(source.replace(before, after))
    overlay = Path(scratch) / (name + ".json")
    overlay.write_text(json.dumps({"Replace": {str(ROOT / file): str(changed)}}))
    code, events, output = test(package_of(mutant), guard, overlay)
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


def main(every=MUTANTS, name="AGENT_SESSION", about=__doc__):
    """Runs the mutants, whose tests are those of the package of the file they change unless a sixth member names another."""
    parser = argparse.ArgumentParser(description=about)
    parser.add_argument("--report", type=Path, required=True)
    parser.add_argument("--only", help="run only the mutants whose name holds this text; the report then stays failed")
    args = parser.parse_args()
    mutants = [m for m in every if not args.only or args.only in m[0]]
    report = {"outcome": "failed", "baseline": [], "mutants": []}

    def save():
        args.report.write_text(json.dumps(report, indent=2) + "\n")

    save()
    for package in sorted({package_of(m) for m in mutants}):
        guards = sorted({m[4] for m in mutants if package_of(m) == package})
        code, events, output = test(package, "(" + "|".join(guards) + ")")
        report["baseline"].append({"package": package, "tests": guards, "exitCode": code, "output": output[-4000:]})
        save()
        passed = {e.get("Test") for e in events if e.get("Action") == "pass"}
        if code != 0 or not passed.issuperset(guards):
            raise SystemExit("The baseline failed: " + output)
    with tempfile.TemporaryDirectory(prefix="menagerie-agent-guards-") as scratch:
        with ThreadPoolExecutor(max_workers=4) as pool:
            for result in pool.map(lambda m: mutate(scratch, m), mutants):
                report["mutants"].append(result)
                save()
    unproved = [m for m in report["mutants"] if m["verdict"] != "killed"]
    for m in unproved:
        print(f"{m['name']}, {m['test']}: {m['verdict']}\n{m['output']}")
    if unproved:
        raise SystemExit(f"{len(unproved)} of {len(mutants)} guards are unproved")
    if len(mutants) != len(every):
        print(f"{len(mutants)} of {len(every)} mutants ran and were rejected")
        return
    report["outcome"] = "passed"
    save()
    print(f"{name}_GUARDS_PASSED: {len(every)} compiling mutants rejected")


if __name__ == "__main__":
    main()
