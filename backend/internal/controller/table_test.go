package controller_test

import (
	"context"
	"errors"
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
)

// These tests make their cases from the table in the package documentation. A
// case brings a job into the state of its row with an agent that says only what
// the test has it say, makes the one thing happen, and compares the row with what
// can be seen from outside: by whoever waits, in the API, in the database, at the
// agent and by the webhook. The state a job is in is told by how it answers the
// agent's restart, which differs for each.

// row is a row of the table.
type row struct{ happens, in, then, gets, name, policies, alert string }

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
		if len(c) != 7 {
			t.Fatalf("the row %q has %d columns", line, len(c))
		}
		rows = append(rows, row{c[0], c[1], c[2], c[3], c[4], c[5], c[6]})
	}
	return rows
}

// states are those of the documentation.
var states = []string{"gone", "asked", "told", "told-ended", "shown", "cancelled", "ended"}

// impossible says why something cannot happen to a job in a state, or changes
// nothing that a row could say.
var impossible = map[string]map[string]string{
	"refused": {
		"gone": "there is no such job", "told": "nobody sent a command", "told-ended": "nobody sent a command",
		"shown": "an agent that started a job never refuses it", "cancelled": "as shown", "ended": "as shown",
	},
	"started": {
		"gone": "there is no such job", "told": "nobody sent a command", "told-ended": "nobody sent a command",
		"cancelled": "as shown",
	},
	"cut":             {"gone": "there is no such job"},
	"returns with it": {"gone": "a hello that names a new job is that of a controller that starts", "told-ended": "a job that ended stays so", "ended": "a job that ended stays so"},
	"returns with its end": {
		"gone": "a hello that names a new job is that of a controller that starts",
	},
	"returns without it": {
		"gone": "there is no such job", "told": "a process names each of its jobs", "told-ended": "a process names each of its jobs",
		"shown": "a process names each of its jobs", "cancelled": "a process names each of its jobs", "ended": "a process names each of its jobs",
	},
	"restarts":        {"gone": "there is no such job"},
	"its first event": {"shown": "it had its first", "cancelled": "it had its first", "ended": "it had its first"},
	"its next event": {
		"gone": "the first is another row", "asked": "the first is another row", "told": "the first is another row",
		"told-ended": "the first is another row", "ended": "nothing follows the result",
	},
	"its end": {
		"gone": "a job's first event is its state", "asked": "a job's first event is its state", "told": "a job's first event is its state",
		"told-ended": "a job's first event is its state", "ended": "a job has one result",
	},
	"its failure": {
		"gone": "a job's first event is its state", "asked": "a job's first event is its state", "told": "a job's first event is its state",
		"told-ended": "a job's first event is its state", "ended": "a job has one result",
	},
	"cancelled": {
		"gone": "only a job that is shown can be cancelled", "asked": "only a job that is shown can be cancelled",
		"told": "only a job that is shown can be cancelled", "told-ended": "only a job that is shown can be cancelled",
		"cancelled": "one request at a time cancels a job",
	},
	"who waits leaves":        {"gone": "nobody waits", "shown": "nobody waits", "ended": "nobody waits"},
	"the controller stops":    {"gone": "there is no such job"},
	"starts, told of it":      {"asked": "a controller starts with no job", "told": "a controller starts with no job", "told-ended": "a controller starts with no job", "shown": "a controller starts with no job", "cancelled": "a controller starts with no job", "ended": "a controller starts with no job"},
	"starts, told of its end": {"asked": "a controller starts with no job", "told": "a controller starts with no job", "told-ended": "a controller starts with no job", "shown": "a controller starts with no job", "cancelled": "a controller starts with no job", "ended": "a controller starts with no job"},
}

// TestTheTableSaysWhatHappensInEachState holds the table to every pair.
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
	}
	for happens := range impossible {
		if rows[happens] == nil {
			t.Errorf("no row says what happens when: %s", happens)
		}
	}
	for happens, in := range rows {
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
	*peer
	id string
	// events are the job's so far, and command its start-job that waits.
	events  int64
	command *asking
	// cancel is a cancel-job that waits.
	cancel *asking
	// waits gets what whoever waits got, and leave makes them go. waits is nil
	// when nobody does.
	waits chan answer
	leave context.CancelFunc
}

type answer struct {
	job *controller.Job
	err error
}

// someone waits for what ask comes to.
func (s *scene) someone(ask func(ctx context.Context) answer) {
	ctx, leave := context.WithCancel(s.Context())
	s.waits, s.leave = make(chan answer, 1), leave
	waits := s.waits
	go func() { waits <- ask(ctx) }()
	synctest.Wait()
}

func (s *scene) starts(operation string) agentprotocol.StartJob {
	s.Helper()
	s.someone(func(ctx context.Context) answer {
		job, err := s.hosts.Start(ctx, s.rig.command(operation, mine))
		return answer{job, err}
	})
	start, a := next[agentprotocol.StartJob](s.peer)
	s.command = a
	return start
}

func (s *scene) cancels() {
	s.Helper()
	s.someone(func(ctx context.Context) answer { return answer{nil, s.hosts.Cancel(ctx, s.id)} })
	_, s.cancel = next[agentprotocol.CancelJob](s.peer)
}

// event sends the job's event with this number.
func (s *scene) event(id int64, kind, data string) {
	s.Helper()
	s.tells(s.id, mine, "create", id, kind, data)
	s.events = max(s.events, id)
}

func (s *scene) named(over bool) agentprotocol.Job {
	return agentprotocol.Job{JobID: s.id, Workspace: mine, Operation: "create", LastEventID: max(s.events, 3), Ended: over}
}

// refusedFor has a manager's command refused because of the job, who then waits
// for it.
func (s *scene) refusedFor() {
	s.Helper()
	s.starts("rebuild")
	s.command.with(nil, &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: s.id})
}

// origins are the ways into each state.
var origins = map[string]map[string]func(s *scene){
	"gone":  {"unknown": func(*scene) {}},
	"asked": {"by a command": func(s *scene) { s.id = s.starts("create").JobID }},
	"told": {
		"by a hello":   func(s *scene) { s.returns(s.named(false)); s.refusedFor() },
		"by a refusal": func(s *scene) { s.refusedFor() },
	},
	"told-ended": {"by a hello": func(s *scene) { s.returns(s.named(true)); s.refusedFor() }},
	"shown": {
		"from a command": func(s *scene) {
			s.id = s.starts("create").JobID
			s.event(1, "state", waiting)
			<-s.waits
			s.waits = nil
		},
		"from an event": func(s *scene) { s.event(1, "state", waiting) },
	},
	"cancelled": {"from a command": func(s *scene) {
		s.id = s.starts("create").JobID
		s.event(1, "state", waiting)
		<-s.waits
		s.cancels()
		s.cancel.with(agentprotocol.CancelJobResult{}, nil)
	}},
	"ended": {
		"from a command": func(s *scene) {
			s.id = s.starts("create").JobID
			s.event(1, "state", waiting)
			<-s.waits
			s.waits = nil
			s.event(2, "result", result("ended", ""))
		},
		"before the reply to its cancellation": func(s *scene) {
			s.event(1, "state", waiting)
			s.cancels()
			s.event(2, "result", result("ended", ""))
			<-s.waits
			s.waits = nil
		},
	},
}

var happenings = map[string]func(s *scene){
	"refused": func(s *scene) {
		s.command.with(nil, &agentprotocol.Error{Kind: "workspace-exists", Message: "workspace other already exists"})
	},
	"started":              func(s *scene) { s.command.with(agentprotocol.StartJobResult{JobID: s.id}, nil) },
	"cut":                  func(s *scene) { s.cut() },
	"returns with it":      func(s *scene) { s.returns(s.named(false)) },
	"returns with its end": func(s *scene) { s.returns(s.named(true)) },
	"returns without it": func(s *scene) {
		s.returns()
		if again, _ := next[agentprotocol.StartJob](s.peer); again.JobID != s.id {
			s.Errorf("the command that is sent again is that of %s", again.JobID)
		}
	},
	"restarts":        func(s *scene) { s.restarts() },
	"its first event": func(s *scene) { s.event(1, "state", running) },
	"its next event":  func(s *scene) { s.event(s.events+1, "log", line) },
	"its end":         func(s *scene) { s.event(s.events+1, "result", result("ended", "")) },
	"its failure":     func(s *scene) { s.event(s.events+1, "result", result("failed", "k")) },
	"another event": func(s *scene) {
		before := s.events
		for id := int64(1); id <= before; id++ {
			s.event(id, "result", result("failed", "k"))
		}
		s.event(before+2, "result", result("failed", "k"))
		s.events = before
	},
	"cancelled": func(s *scene) {
		if s.cancel == nil {
			s.cancels()
		}
		s.cancel.with(agentprotocol.CancelJobResult{}, nil)
	},
	"who waits leaves": func(s *scene) {
		s.leave()
		if a := <-s.waits; !errors.Is(a.err, context.Canceled) {
			s.Errorf("who left got %v", a)
		}
		s.waits = nil
	},
	"the controller stops": func(s *scene) { s.stopController() },
	"starts, told of it": func(s *scene) {
		s.starting()
		s.returns(s.named(false))
	},
	"starts, told of its end": func(s *scene) {
		s.starting()
		s.returns(s.named(true))
	},
}

// starting starts the controller again.
func (s *scene) starting() {
	s.stopController()
	s.startController()
	s.network.Reach(s.hosts)
}

// got names what whoever waits got, by its name in the table.
func (s *scene) got() string {
	s.Helper()
	synctest.Wait()
	if s.waits == nil || len(s.waits) == 0 {
		return "-"
	}
	a := <-s.waits
	s.waits = nil
	var refused *agentprotocol.Error
	switch {
	case errors.Is(a.err, controller.ErrOffline):
		return "offline"
	case errors.Is(a.err, controller.ErrNotWaiting):
		return "not cancelled"
	case errors.As(a.err, &refused) && refused.Kind == "workspace-exists":
		return "the refusal"
	case errors.As(a.err, &refused) && refused.ActiveJobID == "":
		return "no ID"
	case errors.As(a.err, &refused) && refused.ActiveJobID == s.id:
		if _, ok := s.hosts.Get(s.id); !ok {
			return "the ID of a job that is not shown"
		}
		return "the job's ID"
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

// state tells the state of the job, by what a restart of its agent makes of it.
// Once nobody waits, nothing tells a job that was asked for from one that was told
// of, nor one that was told of as ended from one that is gone.
func (s *scene) state() []string {
	s.Helper()
	synctest.Wait()
	seen := func() jobs.State {
		if job, ok := s.hosts.Get(s.id); ok {
			return job.Snapshot().State
		}
		return ""
	}
	before, waited := seen(), s.waits != nil
	if before.Terminal() {
		return []string{"ended"}
	}
	s.restarts()
	after, got := seen(), s.got()
	switch {
	case before != "" && after == jobs.Failed:
		return []string{"shown"}
	case before != "" && after == jobs.Ended:
		return []string{"cancelled"}
	case after == jobs.Failed && !waited:
		return []string{"asked", "told"}
	case after == jobs.Failed && got == "the failed job":
		return []string{"asked"}
	case after == jobs.Failed && got == "the job's ID":
		return []string{"told"}
	case after == "" && !waited:
		return []string{"told-ended", "gone"}
	case after == "" && got == "no ID":
		return []string{"told-ended"}
	}
	return []string{string(before) + ", then " + string(after) + ", and who waited got " + got}
}

func TestWhatHappensToAJob(t *testing.T) {
	for _, row := range table(t) {
		for origin, bring := range origins[row.in] {
			for name, owner := range map[string]bool{"its own name": true, "a name of a later create": false} {
				if row.happens == "cancelled" && row.in == "ended" && origin == "from a command" {
					continue // Nobody cancels it.
				}
				if row.happens == "started" && row.in != "asked" && !strings.Contains(origin, "command") {
					continue // It has no command.
				}
				t.Run(strings.Join([]string{row.happens, row.in, origin, name}, "/"), func(t *testing.T) {
					inBubble(t, func(r *rig) { r.happens(row, bring, owner) })
				})
			}
		}
	}
}

func (r *rig) happens(row row, bring func(*scene), owner bool) {
	s := &scene{peer: r.peerOn(otherHost), id: agentprotocol.NewID()}
	s.quiet = true
	// The policies of the workspace are queued behind another job.
	soon, done := context.WithTimeout(r.Context(), time.Minute)
	defer done()
	if job, err := r.hosts.ApplyPolicies(soon, mine); job != nil || err != nil || s.tried.Load() != 1 {
		r.Fatalf("the policies are not queued: %v, %v", job, err)
	}
	bring(s)
	// What the job reserved is as it left it, unless it was given back: then
	// nothing may give it back once more.
	of := s.id
	if !owner {
		of = agentprotocol.NewID()
	}
	if err := errors.Join(r.data.AbandonCreate(r.Context(), mine, s.id), r.data.BeginCreateFrom(r.Context(), mine, of, "", "")); err != nil {
		r.Fatal(err)
	}
	r.hears()
	if got := s.got(); got != "-" {
		r.Fatalf("who waits got %s before anything happened", got)
	}
	tried := s.tried.Load()

	happenings[row.happens](s)

	if got := s.got(); got != row.gets {
		r.Errorf("who waits got %q, not %q", got, row.gets)
	}
	exists, err := r.data.Exists(r.Context(), mine)
	if err != nil {
		r.Fatal(err)
	}
	if want := row.name == "kept" || !owner; exists != want {
		r.Errorf("the name is reserved: %v, not %v", exists, want)
	}
	if got, want := s.tried.Load() > tried, row.policies == "tried"; got != want {
		r.Errorf("the policies are tried: %v, not %v", got, want)
	}
	switch heard := len(r.alerts); {
	case row.alert == "failed" && heard != 1, row.alert == "-" && heard != 0:
		r.Errorf("the alerts are %q", r.alerts)
	}
	if r.controllerOff {
		// What it knew is gone with it.
		s.starting()
		s.returns()
	}
	if got := s.state(); !slices.Contains(got, row.then) {
		r.Errorf("the job is %q then, not %q", got, row.then)
	}
}

// TestPoliciesAreOwnedUntilTheAgentDecides follows what is queued for a workspace
// through what its command can come to.
func TestPoliciesAreOwnedUntilTheAgentDecides(t *testing.T) {
	busy := &agentprotocol.Error{Kind: "workspace-busy", Message: "busy", ActiveJobID: agentprotocol.NewID()}
	ask := func(r *rig, p *peer) (agentprotocol.StartJob, *asking, chan answer, context.CancelFunc) {
		ctx, leave := context.WithCancel(r.Context())
		manager := make(chan answer, 1)
		go func() { job, err := r.hosts.ApplyPolicies(ctx, mine); manager <- answer{job, err} }()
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
	for name, c := range map[string]struct {
		decide func(r *rig, p *peer, id string, a *asking, leave context.CancelFunc)
		gets   string
		stays  bool
	}{
		"started": {func(_ *rig, p *peer, id string, a *asking, _ context.CancelFunc) {
			a.with(agentprotocol.StartJobResult{JobID: id}, nil)
			p.tells(id, mine, "apply-policies", 1, "state", running)
		}, "the job", false},
		"refused": {func(_ *rig, _ *peer, _ string, a *asking, _ context.CancelFunc) {
			a.with(nil, &agentprotocol.Error{Kind: "workspace-not-found", Message: "workspace not found: other"})
		}, "a refusal", false},
		"busy": {func(_ *rig, _ *peer, _ string, a *asking, _ context.CancelFunc) { a.with(nil, busy) }, "queued", true},
		"busy after its manager left": {func(_ *rig, _ *peer, _ string, a *asking, leave context.CancelFunc) {
			leave()
			synctest.Wait()
			a.with(nil, busy)
		}, "left", true},
		"started after its manager left": {func(_ *rig, p *peer, id string, a *asking, leave context.CancelFunc) {
			leave()
			synctest.Wait()
			a.with(agentprotocol.StartJobResult{JobID: id}, nil)
			p.tells(id, mine, "apply-policies", 1, "state", running)
		}, "left", false},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(r *rig) {
				p := r.peerOn(otherHost)
				start, a, manager, leave := ask(r, p)
				c.decide(r, p, start.JobID, a, leave)
				var refused *agentprotocol.Error
				got := "nothing"
				if len(manager) == 1 {
					switch a := <-manager; {
					case errors.Is(a.err, context.Canceled):
						got = "left"
					case errors.As(a.err, &refused):
						got = "a refusal"
					case a.job != nil && a.job.ID() == start.JobID:
						got = "the job"
					case a.job == nil && a.err == nil:
						got = "queued"
					}
				}
				if got != c.gets {
					r.Errorf("the manager got %s, not %s", got, c.gets)
				}
				if got := again(p); got != c.stays {
					r.Errorf("the policies stay queued: %v, not %v", got, c.stays)
				}
			})
		})
	}
	t.Run("the slot is free before the refusal arrived", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			p := r.peerOn(otherHost)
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
		inBubble(t, func(r *rig) {
			p := r.peerOn(otherHost)
			start, a, _, _ := ask(r, p)
			again(p)
			a.with(agentprotocol.StartJobResult{JobID: start.JobID}, nil)
			p.tells(start.JobID, mine, "apply-policies", 1, "state", running)
			p.idle()
		})
	})
	t.Run("the selection changes as the job starts", func(t *testing.T) {
		inBubble(t, func(r *rig) {
			p := r.peerOn(otherHost)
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
			inBubble(t, func(r *rig) {
				r.deaf, r.unrecorded = c.deaf, c.late
				p, id := fail(r)
				r.deaf, r.unrecorded = false, false
				if c.late {
					r.stopController()
				}
				for _, attempted := range r.attempts {
					if !c.never {
						attempted()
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
		inBubble(t, func(r *rig) {
			p, id := fail(r)
			sent := func(want bool) {
				r.Helper()
				if got, err := r.data.AlertSent(r.Context(), otherHost, id, "job-failed"); err != nil || got != want {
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
				inBubbleWith(t, 10*time.Minute, func(r *rig) {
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
				inBubbleWith(t, 10*time.Minute, func(r *rig) {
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
				inBubbleWith(t, 10*time.Minute, func(r *rig) {
					p := r.peerOn(otherHost)
					p.clock = clock
					p.tells(agentprotocol.NewID(), mine, "rebuild", 1, "state", running)
					time.Sleep(time.Minute)
					p.restarts()
					r.hears("failed rebuild other agent-restarted")
				})
			})
			t.Run("over", func(t *testing.T) {
				inBubbleWith(t, 10*time.Minute, func(r *rig) {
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
	inBubble(t, func(r *rig) {
		p := r.peerOn(otherHost)
		command := r.command("rebuild", mine)
		prepare := command.Prepare
		preparing, restarted := make(chan struct{}), make(chan struct{})
		command.Prepare = func(tx *store.Tx, job string) (agentprotocol.Parameters, error) {
			close(preparing)
			<-restarted
			return prepare(tx, job)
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
		s := <-started
		if s.err != nil || s.job.Snapshot().Error == nil || s.job.Snapshot().Error.Kind != "agent-restarted" {
			r.Errorf("the request got %+v", s)
		}
		p.idle()
		r.hears("failed rebuild other agent-restarted")
	})
}

// TestACancelSaysThatTheNameIsStillReserved has the database refuse to give the
// name back.
func TestACancelSaysThatTheNameIsStillReserved(t *testing.T) {
	inBubble(t, func(r *rig) {
		job := r.start("create", "alpha")
		r.question("alpha")
		r.refuseDeletes()
		if err := r.hosts.Cancel(r.Context(), job.ID()); err == nil || errors.Is(err, controller.ErrNotWaiting) || !strings.Contains(err.Error(), "alpha") {
			r.Errorf("answered %v", err)
		}
		if snap := job.Snapshot(); snap.State != jobs.Ended {
			r.Errorf("the job is %s", text(snap))
		}
	})
}

// TestTheNewestUnfinishedJobIsTheActiveOne has a workspace's next job come before
// the end of the one before it, as a replay can bring them.
func TestTheNewestUnfinishedJobIsTheActiveOne(t *testing.T) {
	inBubble(t, func(r *rig) {
		p := r.peerOn(otherHost)
		at := time.Now()
		old, newer := agentprotocol.NewID(), agentprotocol.NewID()
		for range 8 {
			p.tellsAt(at.Add(time.Minute), newer, mine, "rebuild", 1, "state", running)
			p.tellsAt(at, old, mine, "commit", 1, "state", running)
			if active, ok := r.hosts.Active(mine); !ok || active.JobID != newer {
				r.Fatalf("the workspace's job is %s", text(active))
			}
		}
		p.tells(newer, mine, "rebuild", 2, "result", result("succeeded", ""))
		if active, ok := r.hosts.Active(mine); !ok || active.JobID != old {
			r.Errorf("the workspace's job is %s", text(active))
		}
	})
}
