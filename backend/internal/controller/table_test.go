package controller_test

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// These tests make their cases from the table in the package documentation. A
// case brings a job into the state of its row with an agent that says only what
// the test has it say, makes the one thing happen, and compares the row with what
// can be seen from outside: by whoever waits, in the API, in the database, at the
// agent and by the webhook. Each row is run by itself, while the database is busy
// and while it is slow, and before each row that can follow it.

// row is a row of the table.
type row struct{ happens, in, then, gets, name, own, queue, alert string }

// asks says that a manager asks something of the job, and gets the outcome.
func (r row) asks() bool { return strings.HasPrefix(r.happens, "is to be ") }

var columns = regexp.MustCompile(`\s{2,}`)

func table(t *testing.T) []row {
	t.Helper()
	source, err := os.ReadFile("doc.go")
	if err != nil {
		t.Fatal(err)
	}
	_, text, ok := strings.Cut(string(source), "//\tWhat happens ")
	text, _, _ = strings.Cut(text, "\n//\n")
	if !ok {
		t.Fatal("the package documentation has no table of what happens")
	}
	var rows []row
	for _, line := range strings.Split(text, "\n")[1:] {
		c := columns.Split(strings.TrimPrefix(line, "//\t"), -1)
		if len(c) != 8 {
			t.Fatalf("the row %q has %d columns", line, len(c))
		}
		rows = append(rows, row{c[0], c[1], c[2], c[3], c[4], c[5], c[6], c[7]})
	}
	return rows
}

// states are those of the documentation.
var states = []string{"gone", "chosen", "sent", "told", "told-ended", "shown", "cancelling", "cancelled", "unanswered", "ended"}

// only gives a reason to each state but those named.
func only(reason string, but ...string) map[string]string {
	out := map[string]string{}
	for _, state := range states {
		if !slices.Contains(but, state) {
			out[state] = reason
		}
	}
	return out
}

// also gives a state another reason.
func also(reasons map[string]string, state, reason string) map[string]string {
	reasons[state] = reason
	return reasons
}

// impossible says why something cannot happen to a job in a state.
var impossible = map[string]map[string]string{
	"is asked for":            only("each command has a new ID", "gone"),
	"is asked for, host away": only("each command has a new ID", "gone"),
	"cannot be prepared":      only("each command has a new ID", "gone"),
	"cannot be carried":       only("nobody made a command, or it was carried", "chosen"),
	"is sent":                 only("nobody made a command, or it was sent", "chosen"),
	"refused":                 only("nobody sent a command, or it was decided", "sent"),
	"refused for now":         only("nobody sent a command, or it was decided", "sent"),
	"outdated":                only("nobody sent a command, or it was decided", "sent"),
	"started":                 only("nobody sent a command", "sent", "shown", "cancelling", "cancelled", "unanswered", "ended"),
	"cut":                     only("there is no such job", states[1:]...),
	"returns with it":         only("there is no such job, or one that ended stays so", "sent", "told", "shown", "cancelling", "cancelled"),
	"returns with its end":    also(only("a hello that names a new job is that of a controller that starts", states[1:]...), "chosen", "it went with the session before"),
	"returns without it":      also(only("a process names each of its jobs", "sent"), "chosen", "it went with the session before"),
	"restarts":                only("there is no such job", states[1:]...),
	"its host is removed":     only("there is no such job", states[1:]...),
	"its first event":         also(only("it had its first", "gone", "sent", "told", "told-ended"), "chosen", "no agent has the job"),
	"its next event":          only("its first is another row, and nothing follows its result", "shown", "cancelling", "cancelled"),
	"its end":                 only("a job's first event is its state, and it has one result", "shown", "cancelling", "cancelled"),
	"its success":             only("a job's first event is its state, and it has one result", "shown", "cancelling", "cancelled"),
	"its failure":             only("a job's first event is its state, and it has one result", "shown", "cancelling", "cancelled"),
	"another event":           {},
	"runs too long":           only("nobody knows that it runs, or it does not", "shown", "cancelling"),

	"is to be answered":             {},
	"is to be answered, host away":  {"chosen": "it went with the session"},
	"is to be cancelled":            {},
	"is to be cancelled, host away": {"chosen": "it went with the session"},

	"cancelled":               only("nobody asked, or the agent has said so", "cancelling", "unanswered", "ended"),
	"not cancelled":           only("nobody asked, or the agent has said that it was", "cancelling", "unanswered", "ended"),
	"who waits leaves":        only("nobody waits", "chosen", "sent", "told", "told-ended", "cancelling", "cancelled", "unanswered"),
	"the controller stops":    only("there is no such job", states[1:]...),
	"starts, told of it":      only("a controller starts with no job", "gone"),
	"starts, told of its end": only("a controller starts with no job", "gone"),
}

// TestTheTableSaysWhatHappensInEachState holds the table to every pair of what can
// happen and a state.
func TestTheTableSaysWhatHappensInEachState(t *testing.T) {
	rows := map[string]map[string]int{}
	for _, r := range table(t) {
		if rows[r.happens] == nil {
			rows[r.happens] = map[string]int{}
		}
		rows[r.happens][r.in]++
		if !slices.Contains(states, r.in) || !slices.Contains(states, r.then) {
			t.Errorf("%s: no state %q or %q", r.happens, r.in, r.then)
		}
		if happenings[r.happens] == nil {
			t.Errorf("no test makes happen: %s", r.happens)
		}
	}
	for happens := range impossible {
		if rows[happens] == nil {
			t.Errorf("no row says what happens when: %s", happens)
		}
	}
	for happens, in := range rows {
		if impossible[happens] == nil {
			t.Errorf("nothing says when it is impossible: %s", happens)
		}
		for _, state := range states {
			reason := impossible[happens][state]
			if (in[state] == 1) == (reason != "") || in[state] > 1 {
				t.Errorf("%s, %s: %d rows, and impossible because %q", happens, state, in[state], reason)
			}
		}
	}
}

const mine = "other"

// scene is a job in a state, and who waits for it.
type scene struct {
	// dropped says that the workspace's queued policies went with it.
	dropped bool
	*peer
	id string
	// events are the job's so far.
	events int64
	// command, cancel and answering are requests about the job that wait for the
	// agent, nil for none.
	command, cancel, answering *asking
	// waits gets what whoever waits got, and leave makes them go. It is nil when
	// nobody does. asker is of who asked last, and answers of who gave an answer
	// that the agent has not taken.
	waits, asker, answers chan answer
	leave, going          context.CancelFunc
	// away says that the connection is cut, and process whether the job's still
	// lives.
	away    bool
	process string
	stopped bool
	// removed says that the job went with its host.
	removed bool
	// started says that the controller of a row that starts one has been.
	started bool
	// thaws has what ends that a command is kept from being sent, nil when none is.
	// occupies says that the database is in use so long.
	thaws    chan func()
	occupies bool
}

type answer struct {
	job *controller.Job
	err error
}

// someone waits for what ask comes to.
func (s *scene) someone(ask func(ctx context.Context) answer) {
	ctx, leave := context.WithCancel(s.Context())
	s.asker, s.going = make(chan answer, 1), leave
	asker := s.asker
	go func() { asker <- ask(ctx) }()
	s.look()
}

// look takes what the agent is asked now.
func (s *scene) look() {
	synctest.Wait()
	for len(s.asked) > 0 {
		a := <-s.asked
		switch params := a.params.(type) {
		case agentprotocol.StartJob:
			if s.command = a; params.Operation == agentprotocol.OperationCreate {
				s.id = params.JobID
			}
		case agentprotocol.CancelJob:
			s.cancel = a
		case agentprotocol.AnswerJob:
			s.answering = a
		}
	}
}

func (s *scene) starts(operation string) {
	s.Helper()
	s.someone(func(ctx context.Context) answer {
		job, err := s.hosts.Start(ctx, s.rig.command(operation, mine))
		return answer{job, err}
	})
	s.waits, s.leave, s.asker = s.asker, s.going, nil
}

// startsUnsent has a manager ask for a create whose assignment cannot be read, because
// the database is in use again from the moment the command was prepared.
func (s *scene) startsUnsent() {
	s.Helper()
	thaws := make(chan func(), 1)
	s.thaws, s.occupies, s.prepares = thaws, true, func(job string) {
		s.id = job
		go func() { thaws <- s.occupied() }()
		// It waits for its turn by then, and is the only one.
		time.Sleep(moment)
	}
	s.starts("create")
	s.settles()
}

// startsBehind has a manager ask for a create whose command waits in the session behind
// other lines.
func (s *scene) startsBehind() {
	s.Helper()
	s.thaws, s.prepares = make(chan func(), 1), func(job string) { s.id = job }
	s.thaws <- s.slowly()
	s.starts("create")
}

// moment is long enough for a command to be prepared, and short beside each pause of
// the controller.
const moment = time.Millisecond

func (s *scene) settles() {
	time.Sleep(2 * moment)
	s.look()
}

// thaw lets a command that is kept so be sent.
func (s *scene) thaw() {
	if s.thaws == nil {
		return
	}
	select {
	case over := <-s.thaws:
		over()
	default:
	}
	s.thaws, s.occupies, s.prepares = nil, false, nil
	s.look()
}

// outdated has the agent refuse the command as out of date twice: after the first it is
// sent again at once, and after the second in a while.
func (s *scene) outdated() bool {
	refusal := &agentprotocol.Error{Kind: agentprotocol.KindAssignmentOutdated, Message: "outdated"}
	if !s.decides(nil, refusal) {
		return false
	}
	s.look()
	s.decides(nil, refusal)
	return true
}

func (s *scene) cancels() {
	s.Helper()
	s.someone(func(ctx context.Context) answer { return answer{nil, s.hosts.Cancel(ctx, s.id)} })
}

// event sends the job's event with this number.
func (s *scene) event(id int64, kind, data string) {
	s.Helper()
	s.tells(s.id, mine, "create", id, kind, data)
	s.events = max(s.events, id)
}

func (s *scene) named(over bool) agentprotocol.Job {
	return agentprotocol.Job{JobID: s.id, Workspace: mine, Operation: "create", LastEventID: cmp.Or(s.events, 3), Ended: over}
}

// back connects the agent again, which names these jobs.
func (s *scene) back(jobs ...agentprotocol.Job) {
	s.gone()
	s.returns(jobs...)
	s.away = false
	s.look()
}

// gone ends the connection, and with it what the agent was asked.
func (s *scene) gone() {
	s.cut()
	s.away, s.command, s.cancel, s.answering = true, nil, nil, nil
}

// refusedFor has a manager's command refused because of the job, who then waits
// for it.
func (s *scene) refusedFor() {
	s.Helper()
	if !s.exists(mine) {
		s.has(mine)
	}
	if s.starts("rebuild"); s.command == nil {
		s.Fatal("the agent is not asked to start a job")
	}
	s.command.with(nil, &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: s.id})
	s.command = nil
}

// commanded brings a job that a manager asked for to its first event.
func (s *scene) commanded() {
	s.starts("create")
	s.event(1, "state", waiting)
	<-s.waits
	s.waits = nil
}

func (s *scene) cancelling() {
	s.commanded()
	s.cancels()
	s.waits, s.leave, s.asker = s.asker, s.going, nil
}

// origins are the ways into each state. The pairs begin with the first.
var origins = map[string][]struct {
	name  string
	bring func(s *scene)
}{
	"gone": {{"unknown", func(*scene) {}}},
	"chosen": {
		{"again", func(s *scene) {
			if s.starts("create"); !s.outdated() {
				s.Fatal("the agent is not asked to start the job")
			}
		}},
		{"by a command", func(s *scene) { s.startsUnsent() }},
		{"behind other lines", func(s *scene) { s.startsBehind() }},
	},
	"sent": {{"by a command", func(s *scene) { s.starts("create") }}},
	"told": {
		{"by a hello", func(s *scene) { s.back(s.named(false)); s.refusedFor() }},
		{"by a refusal", func(s *scene) { s.refusedFor() }},
	},
	"told-ended": {{"by a hello", func(s *scene) { s.back(s.named(true)); s.refusedFor() }}},
	"shown": {
		{"from a command", func(s *scene) { s.commanded() }},
		{"from an event", func(s *scene) { s.event(1, "state", waiting) }},
	},
	"cancelling": {{"from a command", func(s *scene) { s.cancelling() }}},
	"cancelled": {{"from a command", func(s *scene) {
		s.cancelling()
		if !s.answersCancel(agentprotocol.CancelJobResult{}, nil) {
			s.Fatal("the agent is not asked to cancel the job")
		}
	}}},
	"unanswered": {{"from a command", func(s *scene) {
		s.cancelling()
		s.event(2, "result", result("ended", ""))
	}}},
	"ended": {
		{"with its cancellation unanswered, from a command", func(s *scene) {
			s.cancelling()
			s.event(2, "result", result("succeeded", ""))
			<-s.waits
			s.waits = nil
		}},
		{"from a command", func(s *scene) {
			s.commanded()
			s.event(2, "result", result("ended", ""))
		}},
	},
}

// happenings make each thing happen. They are false when it cannot, because of what
// happened before.
var happenings = map[string]func(s *scene) bool{
	"is asked for": func(s *scene) bool { s.startsUnsent(); return true },
	"cannot be carried": func(s *scene) bool {
		// No message has what is not UTF-8.
		*s.commit = "\xff"
		// The sender looks at the data before it makes the message. This look, which is
		// given up at once, has it see the change.
		given, up := context.WithCancel(s.Context())
		up()
		_, _ = s.data.Exists(given, mine)
		s.thaw()
		time.Sleep(10 * time.Second)
		s.look()
		return true
	},
	"is sent": func(s *scene) bool {
		s.thaw()
		time.Sleep(10 * time.Second)
		s.look()
		return true
	},
	"is asked for, host away": func(s *scene) bool { s.starts("create"); return true },
	// Another create has the name.
	"cannot be prepared": func(s *scene) bool { s.starts("create"); return true },
	"refused": func(s *scene) bool {
		return s.decides(nil, &agentprotocol.Error{Kind: "invalid-branch", Message: "refused"})
	},
	"refused for now": func(s *scene) bool {
		return s.decides(nil, &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: agentprotocol.NewID()})
	},
	"outdated":             func(s *scene) bool { return s.outdated() },
	"started":              func(s *scene) bool { return s.decides(agentprotocol.StartJobResult{JobID: s.id}, nil) },
	"cut":                  func(s *scene) bool { s.gone(); return true },
	"returns with it":      func(s *scene) bool { s.back(s.named(false)); return true },
	"returns with its end": func(s *scene) bool { s.back(s.named(true)); return true },
	"returns without it":   func(s *scene) bool { s.back(); return true },
	"restarts":             func(s *scene) bool { s.renewed(); return true },
	"its host is removed": func(s *scene) bool {
		// Somebody deleted the folder, so the host has no workspace any more.
		if err := errors.Join(s.data.Update(s.Context(), func(tx *store.Tx) error { return tx.RemoveWorkspace(mine) }), s.hosts.RemoveHost(s.Context(), otherHost)); err != nil {
			s.Fatal(err)
		}
		s.removed = s.seen() == ""
		s.gone()
		return true
	},
	"its first event": func(s *scene) bool { s.event(1, "state", running); return true },
	"its next event":  func(s *scene) bool { s.event(s.events+1, "log", line); return true },
	"its end":         func(s *scene) bool { s.event(s.events+1, "result", result("ended", "")); return true },
	"its success":     func(s *scene) bool { s.event(s.events+1, "result", result("succeeded", "")); return true },
	"its failure":     func(s *scene) bool { s.event(s.events+1, "result", result("failed", "k")); return true },
	"another event": func(s *scene) bool {
		before := s.events
		for id := int64(1); id <= before; id++ {
			s.event(id, "result", result("failed", "k"))
		}
		s.event(before+2, "result", result("failed", "k"))
		s.events = before
		return true
	},
	"runs too long": func(s *scene) bool {
		// A hello may have named events that the controller lacks.
		for s.events < 3 {
			s.event(s.events+1, "log", line)
		}
		s.event(s.events+1, "state", running)
		time.Sleep(tooLong)
		return true
	},
	"is to be answered": func(s *scene) bool {
		s.someone(func(ctx context.Context) answer {
			reply, err := s.hosts.Answer(ctx, s.id, json.RawMessage(`{}`), json.RawMessage(`1`))
			if err == nil && string(reply) != `{"next":1}` {
				err = fmt.Errorf("the reply is %s", reply)
			}
			return answer{nil, err}
		})
		return true
	},
	"is to be cancelled": func(s *scene) bool { s.cancels(); return true },
	"cancelled": func(s *scene) bool {
		return s.answersCancel(agentprotocol.CancelJobResult{}, nil)
	},
	"not cancelled": func(s *scene) bool {
		return s.answersCancel(nil, &agentprotocol.Error{Kind: "job-not-waiting", Message: "refused"})
	},
	"who waits leaves": func(s *scene) bool {
		if s.waits == nil {
			return false
		}
		s.leave()
		if a := <-s.waits; !errors.Is(a.err, context.Canceled) {
			s.Errorf("who left got %v", a)
		}
		s.waits = nil
		return true
	},
	"the controller stops": func(s *scene) bool { s.stopController(); s.stopped = true; s.gone(); return true },
	"starts, told of it": func(s *scene) bool {
		s.startsOnce()
		s.back(s.named(false))
		return true
	},
	"starts, told of its end": func(s *scene) bool {
		s.startsOnce()
		s.back(s.named(true))
		return true
	},
}

func init() {
	happenings["is to be answered, host away"] = happenings["is to be answered"]
	happenings["is to be cancelled, host away"] = happenings["is to be cancelled"]
}

// tooLong is how long a job of a scene runs before someone hears of it.
const tooLong = 10 * time.Minute

// decides answers the job's command.
func (s *scene) decides(result agentprotocol.Result, err error) bool {
	a := s.command
	if a == nil || a.params.(agentprotocol.StartJob).JobID != s.id {
		return false
	}
	s.command = nil
	a.with(result, err)
	return true
}

func (s *scene) answersCancel(result agentprotocol.Result, err error) bool {
	a := s.cancel
	if a == nil {
		return false
	}
	s.cancel = nil
	a.with(result, err)
	return true
}

// renewed has another process of the agent connect.
func (s *scene) renewed() {
	s.gone()
	s.restarts()
	s.away = false
	s.look()
}

// startsOnce starts the controller again, unless the test has: one that cannot read
// its data does not start.
func (s *scene) startsOnce() {
	if !s.started {
		s.starting()
	}
	s.started = false
}

// starting starts the controller again.
func (s *scene) starting() {
	s.stopController()
	s.startController()
	s.stopped = true
	s.network.Reach(s.hosts)
}

// outcome names what someone got, by its name in the table, "-" for one who waits.
func (s *scene) outcome(of chan answer) string {
	s.Helper()
	synctest.Wait()
	if len(of) == 0 {
		return "-"
	}
	a := <-of
	var refused *agentprotocol.Error
	var invalid *agentprotocol.InvalidError
	switch {
	case errors.As(a.err, &invalid):
		return "the refusal"
	case errors.Is(a.err, controller.ErrOffline):
		return "offline"
	case errors.Is(a.err, controller.ErrNotWaiting):
		return "not waiting"
	case errors.Is(a.err, controller.ErrNoJob):
		return "no job"
	case errors.Is(a.err, store.ErrExists), a.err != nil && strings.Contains(a.err.Error(), "SQLITE_BUSY"):
		return "the error"
	case errors.As(a.err, &refused) && refused.Message == "refused":
		return "the refusal"
	case errors.As(a.err, &refused) && refused.Kind == "workspace-busy" && refused.ActiveJobID == "":
		return "no ID"
	case errors.As(a.err, &refused) && refused.ActiveJobID == s.id:
		if _, ok := s.hosts.Get(s.id); !ok {
			return "the ID of a job that is not shown"
		}
		return "the job's ID"
	case errors.As(a.err, &refused) && refused.Kind == "workspace-busy":
		return "another job's ID"
	case a.err != nil:
		return a.err.Error()
	case a.job == nil:
		return "done"
	case a.job.Snapshot().FinishedAt != nil:
		if e := a.job.Snapshot().Error; e == nil || e.Kind != "agent-restarted" {
			return "a job that ended"
		}
		return "the failed job"
	}
	return "the job"
}

// seen is the state in which the API shows the job, "" when it does not.
func (s *scene) seen() jobs.State {
	synctest.Wait()
	if job, ok := s.hosts.Get(s.id); ok {
		return job.Snapshot().State
	}
	return ""
}

// state tells the state of the job, by what a restart of its agent makes of it.
// When nobody waits, some states cannot be told from one another. What can come
// next tells them apart, in the pairs.
func (s *scene) state() []string {
	s.Helper()
	before, waited := s.seen(), s.waits != nil
	s.renewed()
	s.thaw()
	after, got := s.seen(), "-"
	if waited {
		got = s.outcome(s.waits)
	}
	switch {
	case before.Terminal() && !waited:
		return []string{"ended", "unanswered"}
	case before.Terminal() && got == "not waiting":
		return []string{"unanswered"}
	case before != "" && after == jobs.Failed && !waited:
		return []string{"shown", "cancelling"}
	case before != "" && after == jobs.Failed && got == "not waiting":
		return []string{"cancelling"}
	case before != "" && after == jobs.Ended && (!waited || got == "done"):
		return []string{"cancelled"}
	case after == jobs.Failed && !waited:
		return []string{"sent", "told"}
	case after == jobs.Failed && got == "the failed job":
		return []string{"sent"}
	case after == "" && got == "offline":
		return []string{"chosen"}
	case after == jobs.Failed && got == "the job's ID":
		return []string{"told"}
	case after == "" && (!waited || got == "another job's ID"):
		return []string{"told-ended", "gone", "chosen"}
	case after == "" && got == "no ID":
		return []string{"told-ended"}
	}
	return []string{fmt.Sprintf("%q, then %q, and who waited got %q", before, after, got)}
}

// expected is what the rows so far have said.
type expected struct {
	waiter, asker string
	// answers says that who asked gave an answer.
	answers  bool
	released bool
	tried    bool
	alerts   []string
	state    string
	// unsent says that the job is gone and that its command never was sent.
	unsent bool
}

// happens makes the row's one thing happen, and adds what the row says to what is
// expected. It is false when it cannot happen after what did.
func (s *scene) happens(row row, want *expected) bool {
	s.Helper()
	waited := s.waits != nil
	if !happenings[row.happens](s) {
		return false
	}
	switch {
	case row.asks():
		want.asker, want.answers = row.gets, strings.HasPrefix(row.happens, "is to be answered")
	case waited && row.gets != "-":
		want.waiter = row.gets
	case row.in == "gone":
		want.waiter = row.gets
	}
	want.released = want.released || row.name == "released" || row.name == "-"
	want.tried = want.tried || row.queue == "tried"
	if row.alert != "-" && !slices.Contains(want.alerts, row.alert) {
		want.alerts = append(want.alerts, row.alert)
	}
	want.state = row.then
	want.unsent = want.unsent || row.in == "chosen" && row.then == "gone"
	return true
}

// holds compares what can be seen with what is expected.
func (s *scene) holds(want *expected, owner bool) {
	s.Helper()
	if want.state != "chosen" {
		s.thaw()
	}
	s.look()
	if (want.state == "chosen" || want.unsent) && s.command != nil {
		s.Error("the command is sent")
	}
	if want.waiter == "" {
		want.waiter = "-"
	}
	if s.waits != nil {
		got := s.outcome(s.waits)
		if got != want.waiter {
			s.Errorf("who waits got %q, not %q", got, want.waiter)
		}
		if got != "-" {
			s.waits = nil
		}
	} else if want.waiter != "-" {
		s.Errorf("nobody waits who could get %q", want.waiter)
	}
	want.waiter = ""
	if s.asker != nil {
		got := s.outcome(s.asker)
		if got != want.asker {
			s.Errorf("who asked got %q, not %q", got, want.asker)
		}
		switch {
		case got != "-":
		case want.answers:
			s.answers = s.asker
		default:
			s.waits, s.leave = s.asker, s.going
		}
		s.asker = nil
	}
	exists, err := s.reserved()
	if err != nil {
		s.Fatal(err)
	}
	if still := !want.released || !owner; exists != still {
		s.Errorf("the name is reserved: %v, not %v", exists, still)
	}
	// Another controller does not know what was queued, and a host that is away is
	// asked when it is back. Policies of a workspace that no host has any more are done with
	// when they are tried.
	want.tried = want.tried && !s.stopped && !s.away
	s.dropped = s.dropped || want.tried && !exists
	want.tried = want.tried && !s.dropped
	if got := s.tried.Swap(0) > 0; got != want.tried {
		s.Errorf("the policies are tried: %v, not %v", got, want.tried)
	}
	want.tried = false
	var kinds []string
	for _, alert := range s.alerts() {
		kind, _, _ := strings.Cut(alert, " ")
		kinds = append(kinds, kind)
	}
	if !slices.Equal(kinds, want.alerts) {
		s.Errorf("the alerts are %q, not %q", s.alerts(), want.alerts)
	}
}

// reserved says whether the data has the workspace, also while it is in use.
func (s *scene) reserved() (exists bool, err error) {
	db, err := sql.Open("sqlite", "file:"+s.data.Path())
	if err != nil {
		return false, err
	}
	defer db.Close()
	return exists, db.QueryRow(`SELECT EXISTS (SELECT 1 FROM workspaces WHERE name = ?)`, mine).Scan(&exists)
}

// ends compares the state at last, and what an answer comes to that the agent has
// not taken.
func (s *scene) ends(want *expected) {
	s.Helper()
	if s.answers != nil {
		reply := "done"
		switch {
		case s.stopped, s.removed:
			reply = "offline"
		case s.hello.ProcessID != s.process:
			reply = "not waiting"
		default:
			if s.away {
				s.back(s.named(want.state == "ended" || want.state == "unanswered"))
			}
			if s.look(); s.answering == nil {
				s.Error("the answer is not given again")
				return
			}
			s.answering.with(agentprotocol.AnswerJobResult{Reply: json.RawMessage(`{"next":1}`)}, nil)
		}
		if got := s.outcome(s.answers); got != reply {
			s.Errorf("who answered got %q, not %q", got, reply)
		}
	}
	if s.controllerOff {
		// What it knew is gone with it.
		s.thaw()
		s.starting()
		s.back()
	}
	if got := s.state(); !slices.Contains(got, want.state) {
		s.Errorf("the job is %q then, not %q", got, want.state)
	}
}

// begin brings a job into the state of a row. owner says that the name is reserved
// for it, and not for a later create.
func (r *rig) begin(first row, bring func(*scene), owner bool) *scene {
	r.Helper()
	s := &scene{peer: r.peerOn(otherHost), id: agentprotocol.NewID()}
	s.quiet, s.process, s.commit = true, s.hello.ProcessID, new(string)
	// The policies of the workspace are queued behind another job.
	queues := func() {
		r.Helper()
		soon, done := context.WithTimeout(r.Context(), time.Minute)
		defer done()
		if job, err := r.hosts.ApplyPolicies(soon, mine); job != nil || err != nil || s.tried.Load() == 0 {
			r.Fatalf("the policies are not queued: %v, %v", job, err)
		}
	}
	r.has(mine)
	queues()
	if err := r.data.Update(r.Context(), func(tx *store.Tx) error { return tx.RemoveWorkspace(mine) }); err != nil {
		r.Fatal(err)
	}
	synctest.Wait()
	if bring(s); s.occupies {
		// Its name is reserved, and nobody can change that now.
		r.hears()
		s.tried.Store(0)
		return s
	}
	// What the job reserved is as it left it, unless it was given back: then
	// nothing may give it back once more.
	of := store.Create{Workspace: mine, Host: otherHost, Job: s.id, Process: s.process}
	if !owner {
		of.Job, of.Process = agentprotocol.NewID(), agentprotocol.NewID()
	}
	if err := r.data.Update(r.Context(), func(tx *store.Tx) error {
		if now, creating, err := tx.Creating(mine); err != nil || creating && now == of {
			return err
		}
		err := tx.RemoveWorkspace(mine)
		if err != nil || first.happens == "is asked for" {
			return err
		}
		return tx.BeginCreate(of, "", "")
	}); err != nil {
		r.Fatal(err)
	}
	if synctest.Wait(); first.happens != "is asked for" && s.thaws == nil {
		// They went with the workspace that had the name while the job came here.
		queues()
	}
	if strings.HasSuffix(first.happens, ", host away") {
		s.gone()
	}
	r.hears()
	s.tried.Store(0)
	return s
}

// needsHost says that something happens only while the host is there, or only while
// it is away, or in either case.
func needs(happens string, away bool) bool {
	switch happens {
	case "returns with it", "returns with its end", "returns without it", "restarts", "its host is removed", "who waits leaves", "the controller stops", "starts, told of it", "starts, told of its end":
		return true
	}
	return strings.HasSuffix(happens, ", host away") == away
}

// comes says whether a row can happen to a job that came into its state this way.
func (r row) comes(origin string) bool {
	switch r.happens {
	case "started":
		return strings.Contains(origin, "command")
	case "its host is removed":
		// The data is in use while a command is kept from being sent so.
		return r.in != "chosen" || origin != "by a command"
	case "cannot be carried":
		// Behind others is what a message carries.
		return origin != "behind other lines"
	case "cancelled", "not cancelled":
		return r.in != "ended" || strings.Contains(origin, "unanswered")
	}
	return true
}

// databases are what the database is like while something happens. Each returns what
// ends it.
var databases = map[string]func(r *rig) (over func()){
	"":           func(*rig) func() { return func() {} },
	"while busy": (*rig).locked,
	"while slow": (*rig).occupied,
}

func TestWhatHappensToAJob(t *testing.T) {
	for _, row := range table(t) {
		for _, origin := range origins[row.in] {
			if !row.comes(origin.name) {
				continue
			}
			for name, owner := range map[string]bool{"its own name": true, "a name of a later create": false} {
				if row.happens == "is asked for" && !owner {
					continue // It reserves the name itself, which nobody else has then.
				}
				unsent := row.in == "chosen" && origin.name == "by a command"
				if (row.in == "chosen" || row.in == "sent") && !owner {
					continue // Its command is of one workspace, and is not sent to another.
				}
				removal := row.happens == "its host is removed"
				if removal && !owner {
					continue // Its host has no workspace.
				}
				for database, begins := range databases {
					if removal && database != "" {
						continue // It happens once that is in the data.
					}
					if unsent && database != "" {
						continue // It is in use already.
					}
					t.Run(strings.Join([]string{row.happens, row.in, origin.name, name, database}, "/"), func(t *testing.T) {
						amongPeersWith(t, tooLong, func(r *rig) {
							s := r.begin(row, origin.bring, owner)
							want := &expected{}
							if strings.HasPrefix(row.happens, "starts, ") {
								s.starting()
								s.started = true
							}
							over := begins(r)
							if strings.HasPrefix(row.happens, "starts, ") && database != "" {
								// The host is away until the data says whose its jobs are.
								over = later(time.Minute, over)
							}
							row := row
							if commanded := row.happens == "is asked for"; (commanded || row.happens == "is asked for, host away") && database == "while busy" {
								// The manager is told that it cannot be prepared, and nothing
								// is reserved.
								row = cannotBePrepared(t)
								want.released = commanded
							}
							if !s.happens(row, want) {
								r.Fatal("it did not happen")
							}
							if database != "" {
								s.unsettled(row)
							}
							over()
							s.settles()
							if database != "" && want.state == "chosen" && s.thaws == nil {
								// Nothing keeps it from being sent any more.
								want.state = "sent"
							}
							s.holds(want, owner)
							s.ends(want)
						})
					})
				}
			}
		}
	}
}

// later calls over after a while, beside the test. It returns what waits for that.
func later(after time.Duration, over func()) (wait func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(after)
		over()
	}()
	return func() { <-done }
}

// cannotBePrepared is the row of a command whose data cannot be stored, which happens
// to one that is asked for while the database is busy.
func cannotBePrepared(t *testing.T) row {
	for _, row := range table(t) {
		if row.happens == "cannot be prepared" {
			return row
		}
	}
	t.Fatal("the table has no such row")
	return row{}
}

// unsettled checks what can be seen while the data can be neither read nor changed:
// nothing that rests on a change that has not been made, or on what is not known.
func (s *scene) unsettled(row row) {
	s.Helper()
	time.Sleep(12 * time.Second)
	if s.look(); row.then == "chosen" && s.command != nil {
		s.Error("the command is sent before its assignment was read")
	}
	if row.name != "released" {
		return
	}
	if heard := s.alerts(); len(heard) > 0 {
		s.Errorf("the alerts are %q before the name is released", heard)
	}
	if seen := s.seen(); seen.Terminal() {
		s.Errorf("the job is %s before its name is released", seen)
	}
	if len(s.waits) > 0 {
		s.Errorf("who waits got %q before the name is released", s.outcome(s.waits))
	}
}

var (
	commands  = []string{"is asked for", "is asked for, host away", "cannot be prepared"}
	startSay  = []string{"refused", "refused for now", "outdated", "started"}
	cancelSay = []string{"cancelled", "not cancelled"}
	ends      = []string{"its end", "its success", "its failure"}
	events    = []string{"its first event", "another event"}
)

// neverInTurn are the pairs of rows whose second cannot happen after the first, though
// the state between them allows it, with the reason. No first or no in stands for any.
// It says nothing of what the controller does: when that keeps something from happening
// that is not here, the pair fails.
var neverInTurn = []struct {
	first  []string
	in     string
	second []string
	reason string
	// shows says that the test sees it when the second happens nevertheless.
	shows bool
}{
	{second: commands, reason: "each command has a new ID"},
	{first: []string{"is asked for"}, second: []string{"its host is removed"}, reason: "the data is in use while the command is kept from being sent, so nobody can remove the host"},
	{first: slices.Concat(commands[1:], startSay[:2], []string{"cannot be carried"}), second: events, reason: "no agent has the job"},
	{first: []string{"restarts"}, in: "told-ended", second: events, reason: "the process that had the job is gone"},
	{first: []string{"restarts"}, in: "chosen", second: events, reason: "no agent has the job"},
	{first: []string{"restarts"}, second: slices.Concat(startSay, cancelSay), reason: "the process that was asked is gone", shows: true},
	{first: []string{"started"}, second: startSay, reason: "the agent has answered the command", shows: true},
	{first: []string{"is sent"}, second: []string{"outdated"}, reason: "a command that was out of date twice is not sent again after the third time"},
	{first: []string{"its first event"}, in: "gone", second: startSay, reason: "nobody sent a command", shows: true},
	{first: []string{"its first event"}, in: "told", second: startSay, reason: "nobody sent a command", shows: true},
	{first: []string{"its first event"}, in: "told-ended", second: startSay, reason: "nobody sent a command", shows: true},
	{first: []string{"returns with its end"}, in: "ended", second: []string{"started"}, reason: "a job that has ended is not sent its command again", shows: true},
	{first: []string{"returns with its end"}, in: "unanswered", second: []string{"started"}, reason: "a job that has ended is not sent its command again", shows: true},
	{first: cancelSay, second: cancelSay, reason: "the agent has answered the request to cancel", shows: true},
	{first: ends, in: "shown", second: cancelSay, reason: "nobody asked to cancel it", shows: true},
	{first: ends, in: "cancelled", second: cancelSay, reason: "the agent has answered the request to cancel", shows: true},
	{first: []string{"who waits leaves"}, second: []string{"who waits leaves"}, reason: "nobody waits any more", shows: true},
	{first: []string{"starts, told of it", "starts, told of its end"}, second: []string{"who waits leaves"}, reason: "nobody waits at a controller that starts", shows: true},
}

// never says why a pair of rows is not one, "" for one that is, and which entry of
// neverInTurn says so, -1 for none.
func never(first, second row) (reason string, entry int) {
	stopped := first.happens == "the controller stops"
	away := first.happens == "cut" || first.happens == "its host is removed" || strings.HasSuffix(first.happens, ", host away")
	switch {
	case strings.HasPrefix(second.happens, "starts, ") != stopped:
		return "a controller that stopped starts again, and no other does", -1
	case !needs(second.happens, away):
		return "it needs the host there, or away", -1
	}
	for i, n := range neverInTurn {
		if (n.first == nil || slices.Contains(n.first, first.happens)) && (n.in == "" || n.in == first.in) && slices.Contains(n.second, second.happens) {
			return n.reason, i
		}
	}
	return "", -1
}

// TestWhatHappensToAJobInTurn makes each two things happen one after the other that
// can. The rows of both say what comes of it. Where the first releases a name, it is
// done once more with a database that is busy until both have happened.
func TestWhatHappensToAJobInTurn(t *testing.T) {
	rows := table(t)
	used := map[int]bool{}
	for _, first := range rows {
		for _, second := range rows {
			if second.in != first.then {
				continue
			}
			reason, entry := never(first, second)
			used[entry] = true
			if reason != "" && (entry < 0 || !neverInTurn[entry].shows) {
				continue
			}
			for database, begins := range databases {
				if database == "while slow" || database != "" && (first.name != "released" || reason != "" || second.happens == "its host is removed") {
					continue
				}
				origin := origins[first.in][0]
				t.Run(strings.Join([]string{first.happens, first.in, second.happens, database}, "/"), func(t *testing.T) {
					amongPeersWith(t, tooLong, func(r *rig) {
						s := r.begin(first, origin.bring, true)
						want := &expected{}
						over := begins(r)
						if !s.happens(first, want) {
							r.Fatal("the first did not happen")
						}
						if database == "" {
							s.holds(want, true)
						}
						if database != "" && second.happens == "the controller stops" {
							// It stops before the first has happened.
							want = &expected{waiter: "offline", alerts: want.alerts[:0]}
							if s.waits == nil {
								want.waiter = ""
							}
						}
						happened := s.happens(second, want)
						over()
						switch {
						case reason == "" && !happened:
							r.Fatal("the second did not happen")
						case reason != "" && happened:
							r.Fatalf("the second happened, although %s", reason)
						case reason != "":
							return
						}
						s.holds(want, true)
						s.ends(want)
					})
				})
			}
		}
	}
	for i, n := range neverInTurn {
		if !used[i] {
			t.Errorf("no pair is left out because %s: %v, %s, %v", n.reason, n.first, n.in, n.second)
		}
	}
}

// TestPoliciesAreOwnedUntilTheAgentDecides has the job that applies a workspace's
// policies go through each row of the table that says what becomes of them, while the
// manager waits and after they left.
func TestPoliciesAreOwnedUntilTheAgentDecides(t *testing.T) {
	busy := &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: agentprotocol.NewID()}
	apply := func(r *rig) (chan answer, context.CancelFunc) {
		ctx, leave := context.WithCancel(r.Context())
		manager := make(chan answer, 1)
		go func() { job, err := r.hosts.ApplyPolicies(ctx, mine); manager <- answer{job, err} }()
		synctest.Wait()
		return manager, leave
	}
	ask := func(r *rig, p *peer) (agentprotocol.StartJob, *asking, chan answer, context.CancelFunc) {
		manager, leave := apply(r)
		start, a := next[agentprotocol.StartJob](p)
		return start, a, manager, leave
	}
	// again says whether a job's end on the workspace makes the agent be asked.
	again := func(p *peer) bool {
		id := agentprotocol.NewID()
		p.tells(id, mine, "commit", 1, "state", running)
		p.tells(id, mine, "commit", 2, "result", result("succeeded", ""))
		synctest.Wait()
		if len(p.asked) == 0 {
			return false
		}
		<-p.asked
		return true
	}
	// Each decides a command, and returns what the manager gets.
	decide := map[string]func(p *peer, id string, a *asking) string{
		"refused": func(_ *peer, _ string, a *asking) string {
			a.with(nil, &agentprotocol.Error{Kind: "workspace-not-found", Message: "workspace not found: other"})
			return "a refusal"
		},
		"refused for now": func(_ *peer, _ string, a *asking) string { a.with(nil, busy); return "queued" },
		"without its root": func(_ *peer, _ string, a *asking) string {
			a.with(nil, &agentprotocol.Error{Kind: workspace.KindUnusable, Message: "the root is away"})
			return "queued"
		},
		"restarts": func(p *peer, _ string, _ *asking) string { p.restarts(); return "the job" },
		"its first event": func(p *peer, id string, a *asking) string {
			a.with(agentprotocol.StartJobResult{JobID: id}, nil)
			p.tells(id, mine, "apply-policies", 1, "state", running)
			return "the job"
		},
	}
	got := func(manager chan answer, id string) string {
		synctest.Wait()
		if len(manager) == 0 {
			return "nothing"
		}
		var refused *agentprotocol.Error
		switch a := <-manager; {
		case errors.Is(a.err, context.Canceled):
			return "left"
		case errors.As(a.err, &refused), a.err != nil:
			return "a refusal"
		case a.job != nil && a.job.ID() == id:
			return "the job"
		case a.job == nil && a.err == nil:
			return "queued"
		}
		return "something else"
	}
	rows := table(t)
	for _, row := range rows {
		if row.happens == "refused for now" {
			// It has two reasons.
			row.happens = "without its root"
			rows = append(rows, row)
		}
	}
	for _, row := range rows {
		if row.own == "-" {
			continue
		}
		for name, leaves := range map[string]bool{"its manager waits": false, "its manager left": true} {
			t.Run(row.happens+"/"+row.in+"/"+name, func(t *testing.T) {
				amongPeers(t, func(r *rig) {
					p := r.peerOn(otherHost)
					r.has(mine)
					if row.happens == "is asked for, host away" {
						p.cut()
						manager, _ := apply(r)
						if got := got(manager, ""); got != "queued" {
							r.Errorf("the manager got %s", got)
						}
						p.returns()
						if stays := len(p.asked) == 1; stays != (row.own == "stay") {
							r.Errorf("the policies stay queued: %v, not %q", stays, row.own)
						}
						return
					}
					if row.happens == "cannot be carried" {
						// No message has what is not UTF-8. They are done with: once they can be
						// carried nobody is asked for them.
						selects := func(policies ...string) error {
							return r.data.Update(r.Context(), func(tx *store.Tx) error {
								return tx.SetCreateSelection(mine, policies, policies)
							})
						}
						err := selects("\xff")
						manager, _ := apply(r)
						if got := got(manager, ""); got != "a refusal" {
							r.Errorf("the manager got %s", got)
						}
						if err = errors.Join(err, selects()); err != nil {
							r.Fatal(err)
						}
						if stays := again(p); stays != (row.own == "stay") {
							r.Errorf("the policies stay queued: %v, not %q", stays, row.own)
						}
						return
					}
					if row.happens == "its host is removed" {
						// They are done with: a workspace that gets the name later is another one.
						_, a, manager, leave := ask(r, p)
						for range map[string]int{"chosen": 2}[row.in] {
							// The second time it waits before it is sent once more.
							a.with(nil, &agentprotocol.Error{Kind: agentprotocol.KindAssignmentOutdated, Message: "outdated"})
							if len(p.asked) > 0 {
								_, a = next[agentprotocol.StartJob](p)
							}
						}
						want := "a refusal"
						if leaves {
							leave()
							want = "left"
						}
						r.removesHost(otherHost, mine)
						if got := got(manager, ""); got != want {
							r.Errorf("the manager got %s, not %s", got, want)
						}
						p.cut()
						r.has(mine)
						p.returns()
						if stays := len(p.asked) == 1; stays != (row.own == "stay") {
							r.Errorf("the policies stay queued: %v, not %q", stays, row.own)
						}
						return
					}
					if row.in == "chosen" {
						// The assignment cannot be read.
						var manager chan answer
						var leave context.CancelFunc
						over := r.unread(func() { manager, leave = apply(r) })
						p.idle()
						want := "queued"
						if leaves {
							leave()
							want = "left"
						}
						if row.happens == "restarts" {
							p.restarts()
						} else {
							p.cut()
						}
						if got := got(manager, ""); got != want {
							r.Errorf("the manager got %s, not %s", got, want)
						}
						over()
						if row.happens == "cut" {
							p.returns()
						}
						synctest.Wait()
						if stays := len(p.asked) == 1; stays != (row.own == "stay") {
							r.Errorf("the policies stay queued: %v, not %q", stays, row.own)
						}
						r.hears()
						return
					}
					start, a, manager, leave := ask(r, p)
					want := "left"
					if leaves {
						leave()
						synctest.Wait()
						decide[row.happens](p, start.JobID, a)
					} else {
						want = decide[row.happens](p, start.JobID, a)
					}
					if got := got(manager, start.JobID); got != want {
						r.Errorf("the manager got %s, not %s", got, want)
					}
					if stays := again(p); stays != (row.own == "stay") {
						r.Errorf("the policies stay queued: %v, not %q", stays, row.own)
					}
				})
			})
		}
	}
	t.Run("the slot is free before the refusal arrived", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			p := r.peerOn(otherHost)
			r.has(mine)
			_, a, _, _ := ask(r, p)
			if again(p) {
				r.Error("asked twice at once")
			}
			a.with(nil, busy)
			// Nothing else would try them.
			next[agentprotocol.StartJob](p)
		})
	})
	t.Run("the slot is free as the job starts", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			p := r.peerOn(otherHost)
			r.has(mine)
			start, a, _, _ := ask(r, p)
			again(p)
			a.with(agentprotocol.StartJobResult{JobID: start.JobID}, nil)
			p.tells(start.JobID, mine, "apply-policies", 1, "state", running)
			p.idle()
		})
	})
	t.Run("the selection changes as the job starts", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			p := r.peerOn(otherHost)
			r.has(mine)
			start, a, _, _ := ask(r, p)
			second := make(chan answer, 1)
			go func() { job, err := r.hosts.ApplyPolicies(r.Context(), mine); second <- answer{job, err} }()
			p.idle()
			a.with(agentprotocol.StartJobResult{JobID: start.JobID}, nil)
			p.tells(start.JobID, mine, "apply-policies", 1, "state", running)
			_, a = next[agentprotocol.StartJob](p)
			a.with(nil, busy)
			if s := <-second; s.job != nil || s.err != nil {
				r.Errorf("the second manager got %+v", s)
			}
			p.tells(start.JobID, mine, "apply-policies", 2, "result", result("succeeded", ""))
			next[agentprotocol.StartJob](p)
		})
	})
}

// TestAnAlertIsRecordedOnceItWasAttempted follows an alert from the end of its job
// to its record, with the controller stopped at each point.
func TestAnAlertIsRecordedOnceItWasAttempted(t *testing.T) {
	const failed = "failed rebuild other k"
	fail := func(r *rig) (*peer, string) {
		p := r.peerOn(otherHost)
		id := agentprotocol.NewID()
		p.tells(id, mine, "rebuild", 1, "state", running)
		p.tells(id, mine, "rebuild", 2, "result", result("failed", "k"))
		return p, id
	}
	replay := func(r *rig, p *peer, id string) {
		r.stopController()
		r.startController()
		p.network.Reach(r.hosts)
		p.returns(agentprotocol.Job{JobID: id, Workspace: mine, Operation: "rebuild", LastEventID: 2, Ended: true})
		_, a := next[agentprotocol.JobEvents](p)
		a.with(agentprotocol.JobEventsResult{LastEventID: 2}, nil)
		at := time.Now()
		p.tellsAt(at, id, mine, "rebuild", 1, "state", running)
		p.tellsAt(at, id, mine, "rebuild", 2, "result", result("failed", "k"))
		if job, ok := r.hosts.Get(id); !ok || job.Snapshot().State != jobs.Failed {
			r.Fatal("the job is not replayed")
		}
	}
	for name, c := range map[string]struct {
		// deaf drops it before any attempt. late stops the controller before it
		// hears of the attempt, which it does then or never.
		deaf, late, never bool
		want              []string
	}{
		"attempted and recorded":         {want: []string{failed}},
		"dropped":                        {deaf: true, want: []string{failed}},
		"attempted while it stops":       {late: true, want: []string{failed}},
		"stopped before it was recorded": {late: true, never: true, want: []string{failed, failed}},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				r.deaf, r.unrecorded = c.deaf, c.late
				p, id := fail(r)
				r.deaf, r.unrecorded = false, false
				if c.late {
					r.stopController()
				}
				for _, attempted := range r.attempts {
					if !c.never {
						attempted(r.Context())
					}
				}
				for range 2 {
					replay(r, p, id)
				}
				r.hears(c.want...)
			})
		})
	}
	t.Run("forgotten with the agent's process", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			p, id := fail(r)
			sent := func(want bool) {
				r.Helper()
				recorded, err := r.data.Alerts(r.Context())
				if got := slices.Contains(recorded, store.Alert{Host: otherHost, Job: id, Event: "job-failed"}); err != nil || got != want {
					r.Errorf("the alert is recorded: %v, %v", got, err)
				}
			}
			sent(true)
			p.returns(agentprotocol.Job{JobID: id, Workspace: mine, Operation: "rebuild", LastEventID: 2, Ended: true})
			sent(true)
			p.restarts()
			sent(false)
			r.hears(failed)
		})
	})
}

// TestTheTimeOfAnOpenIntervalIsOneClocks has the event that opens an interval
// come as it happens, and long after, from an agent whose clock is off.
func TestTheTimeOfAnOpenIntervalIsOneClocks(t *testing.T) {
	const warned = `long-running rebuild other in ""`
	for name, clock := range map[string]time.Duration{"right": 0, "behind": -time.Hour, "ahead": time.Hour} {
		t.Run(name, func(t *testing.T) {
			t.Run("replayed", func(t *testing.T) {
				amongPeersWith(t, 10*time.Minute, func(r *rig) {
					p := r.peerOn(otherHost)
					p.clock = clock
					id, began := agentprotocol.NewID(), time.Now().Add(clock)
					time.Sleep(4 * time.Minute)
					p.returns(agentprotocol.Job{JobID: id, Workspace: mine, Operation: "rebuild", LastEventID: 1})
					// The replay is slow.
					time.Sleep(time.Minute)
					_, a := next[agentprotocol.JobEvents](p)
					a.with(agentprotocol.JobEventsResult{LastEventID: 1}, nil)
					p.tellsAt(began, id, mine, "rebuild", 1, "state", running)
					if _, ok := r.hosts.Get(id); !ok {
						r.Fatal("the job is not shown")
					}
					left := 10*time.Minute - time.Since(began.Add(-clock))
					time.Sleep(left - time.Millisecond)
					r.hears()
					time.Sleep(time.Millisecond)
					r.hears(warned)
				})
			})
			t.Run("quiet across a cut", func(t *testing.T) {
				amongPeersWith(t, 10*time.Minute, func(r *rig) {
					p := r.peerOn(otherHost)
					p.clock = clock
					id := agentprotocol.NewID()
					p.tells(id, mine, "rebuild", 1, "state", running)
					time.Sleep(4 * time.Minute)
					p.cut()
					time.Sleep(5 * time.Minute)
					p.returns(agentprotocol.Job{JobID: id, Workspace: mine, Operation: "rebuild", LastEventID: 1})
					r.hears()
					time.Sleep(time.Minute)
					r.hears(warned)
				})
			})
			t.Run("lost with the agent", func(t *testing.T) {
				amongPeersWith(t, 10*time.Minute, func(r *rig) {
					p := r.peerOn(otherHost)
					p.clock = clock
					p.tells(agentprotocol.NewID(), mine, "rebuild", 1, "state", running)
					time.Sleep(time.Minute)
					p.restarts()
					r.hears("failed rebuild other agent-restarted")
				})
			})
			t.Run("over", func(t *testing.T) {
				amongPeersWith(t, 10*time.Minute, func(r *rig) {
					p := r.peerOn(otherHost)
					p.clock = clock
					id := agentprotocol.NewID()
					p.tells(id, mine, "rebuild", 1, "state", running)
					time.Sleep(6 * time.Minute)
					p.tells(id, mine, "rebuild", 2, "state", waiting)
					time.Sleep(time.Hour)
					r.hears()
					p.tells(id, mine, "rebuild", 3, "state", running)
					time.Sleep(4*time.Minute - time.Second)
					r.hears()
					time.Sleep(time.Second)
					r.hears(warned)
				})
			})
		})
	}
}

// TestAnAgentThatRestartsWhileItsCommandIsPreparedGetsNone has the agent's process
// change between the choice of the session and the command.
func TestAnAgentThatRestartsWhileItsCommandIsPreparedGetsNone(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		r.has(mine)
		command := r.command("rebuild", mine)
		prepare := command.Prepare
		preparing, restarted := make(chan struct{}), make(chan struct{})
		command.Prepare = func(tx *store.Tx, asked store.Create) (agentprotocol.Parameters, error) {
			close(preparing)
			<-restarted
			return prepare(tx, asked)
		}
		started := make(chan answer, 1)
		go func() { job, err := r.hosts.Start(r.Context(), command); started <- answer{job, err} }()
		<-preparing
		p.restarts()
		close(restarted)
		synctest.Wait()
		if len(started) == 0 {
			r.Fatal("the request still waits")
		}
		if s := <-started; !errors.Is(s.err, controller.ErrOffline) {
			r.Errorf("the request got %+v", s)
		}
		p.idle()
		if jobs := r.hosts.List(); len(jobs) > 0 {
			r.Errorf("it leaves %s", text(jobs))
		}
		r.hears()
	})
}

// TestTheNewestUnfinishedJobIsTheActiveOne has a workspace's next job come before
// the end of the one before it, as a replay can bring them.
func TestTheNewestUnfinishedJobIsTheActiveOne(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn(otherHost)
		at := time.Now()
		old, newer := agentprotocol.NewID(), agentprotocol.NewID()
		for range 8 {
			p.tellsAt(at.Add(time.Minute), newer, mine, "rebuild", 1, "state", running)
			p.tellsAt(at, old, mine, "commit", 1, "state", running)
			if active, ok := r.hosts.Active(otherHost, mine); !ok || active.JobID != newer {
				r.Fatalf("the workspace's job is %s", text(active))
			}
		}
		p.tells(newer, mine, "rebuild", 2, "result", result("succeeded", ""))
		if active, ok := r.hosts.Active(otherHost, mine); !ok || active.JobID != old {
			r.Errorf("the workspace's job is %s", text(active))
		}
	})
}
