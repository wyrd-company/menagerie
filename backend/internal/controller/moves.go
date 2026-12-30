// ---
// relationships:
//   implements: [workspace-moves, workspace-api]
//   references: [moved-workspace-runs-on-two-hosts, agent-protocol, job-without-timeout-blocks-workspace]
// ---

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// OperationMove is that of a move's job, which no agent has.
const OperationMove = "move"

// The refusals of what managers ask of moves.
const (
	// KindWorkspaceMoving refuses everything else that is asked of a workspace that has an
	// unfinished move.
	KindWorkspaceMoving = "workspace-moving"
	// KindMoveRefused is what a move is refused with that has refusals in its plan.
	KindMoveRefused = "move-refused"
	// KindHostUnchanged refuses a move to the host that the workspace is on.
	KindHostUnchanged = "host-unchanged"
	// kindMoveFailed is that of a move that failed by itself, and not by one of its steps.
	kindMoveFailed = "move-failed"
)

// ErrSwitched means that a move cannot be cancelled any more.
var ErrSwitched = errors.New("the move has given the workspace to the other host, or is about to, so it cannot be cancelled; move the workspace back instead")

// keepMoves is how long a move that has ended is listed by the controllers that start after it.
const keepMoves = 7 * 24 * time.Hour

// The pauses before something is tried again: busyPause where a job of the workspace ends soon,
// and from firstPause to lastPause where nobody knows when it will succeed.
const (
	busyPause  = 2 * time.Second
	firstPause = 5 * time.Second
	lastPause  = time.Minute
)

// isMoving refuses something because of a move. It names the move's job while that is unfinished.
func isMoving(m store.Move) error {
	refusal := &agentprotocol.Error{Kind: KindWorkspaceMoving, Message: fmt.Sprintf("workspace %s is being moved from host %s to host %s", m.Workspace, m.Source, m.Destination), ActiveJobID: m.ID}
	if m.EndedAt != nil {
		refusal.ActiveJobID = ""
		refusal.Message = fmt.Sprintf("host %s has still to undo its part of a move of workspace %s, which it does as soon as it is connected", m.Destination, m.Workspace)
	}
	return refusal
}

// hasNoMove refuses to remove a host that has a part in a move, or what one left.
func hasNoMove(tx *store.Tx, host string) error {
	taking, err := tx.MovesOn(host)
	if err != nil {
		return err
	}
	if len(taking) > 0 {
		return &HostInUseError{isMoving(taking[0]).Error()}
	}
	copies, err := tx.CopiesOn(host)
	if err != nil {
		return err
	}
	if len(copies) > 0 {
		return &HostInUseError{fmt.Sprintf("host %s has a copy of workspace %s that a move left; remove the copy first", host, copies[0].Workspace)}
	}
	return nil
}

// moves are those that this controller lists: every one that is unfinished or owed something, and
// those that have ended lately.
type moves struct {
	c *Controller
	// asking is had by who adds a move, from before it gets its number until it is in the list. So
	// one that is in the list finds every earlier one there.
	asking sync.Mutex
	// mu is taken last, as the controller's.
	mu  sync.Mutex
	all []*move
	// stirred is closed, and replaced, when a host has come or gone, or a move has gone on.
	stirred chan struct{}
}

func newMoves(ctx context.Context, c *Controller) (*moves, error) {
	ms := &moves{c: c, stirred: make(chan struct{})}
	stored, err := c.opts.Data.Moves(ctx, time.Now().Add(-keepMoves))
	if err != nil {
		return nil, err
	}
	for _, m := range stored {
		ms.all = append(ms.all, c.listed(m))
	}
	return ms, nil
}

// goOn has the moves that an earlier controller left go on.
func (ms *moves) goOn() {
	for _, v := range ms.list() {
		m := v.now()
		if m.EndedAt == nil {
			v.log("the controller has started again and goes on with the move; what the console had before is gone")
		}
		v.warns(m)
		if !isOver(m) {
			v.begin()
		}
	}
}

func (ms *moves) list() []*move {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return slices.Clone(ms.all)
}

func (ms *moves) find(which func(store.Move) bool) *move {
	for _, v := range ms.list() {
		if which(v.now()) {
			return v
		}
	}
	return nil
}

// of is the move with this ID, nil for none.
func (ms *moves) of(id string) *move {
	return ms.find(func(m store.Move) bool { return m.ID == id })
}

// unfinished is the move that a workspace has, nil for none.
func (ms *moves) unfinished(workspace string) *move {
	return ms.find(func(m store.Move) bool { return m.Workspace == workspace && m.EndedAt == nil })
}

// expects says that a job of a host is one that a move waits for.
func (ms *moves) expects(host, job string) bool {
	return ms.find(func(m store.Move) bool {
		return m.Source == host && m.SourceJob == job || m.Destination == host && m.DestinationJob == job
	}) != nil
}

// refuses is why a command cannot be had because of a move, nil when it can. A create finds the
// name taken. A folder that is no part of the move can be removed.
func (ms *moves) refuses(command Command, host string) error {
	if command.Operation == agentprotocol.OperationCreate {
		return nil
	}
	v := ms.find(func(m store.Move) bool {
		return m.Workspace == command.Workspace && (m.EndedAt == nil || command.Operation == agentprotocol.OperationRemoveCopy && m.OwesUndo && m.Destination == host) &&
			(command.Operation != agentprotocol.OperationRemoveCopy || m.Has(host))
	})
	if v == nil {
		return nil
	}
	return isMoving(v.now())
}

// stir says that a host has come or gone, or that a move has gone on.
func (ms *moves) stir() {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	close(ms.stirred)
	ms.stirred = make(chan struct{})
}

func (ms *moves) stirs() <-chan struct{} {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.stirred
}

// blocked is the side of a move whose host has a part in a move that was asked for before, "" for
// none. A move is not blocked by one that has done all that it needs the host for.
func (ms *moves) blocked(m store.Move) string {
	for _, side := range []string{agentprotocol.SideSource, agentprotocol.SideDestination} {
		host := command{side: side}.host(m)
		if ms.find(func(other store.Move) bool {
			return other.Number < m.Number && (other.Source == host && needs(other, agentprotocol.SideSource) || other.Destination == host && needs(other, agentprotocol.SideDestination))
		}) != nil {
			return side
		}
	}
	return ""
}

// stepOf is the move that a job is a step of, and the workspace as it was when it began.
type stepOf struct{ move, workspaceID string }

// ofMove is the assignment of a step's command: the workspace's as it is now, whichever host has
// it. What a destination owes can be asked of it when the workspace is gone.
func (c *Controller) ofMove(name string, of *stepOf) (agentprotocol.Assignment, error) {
	out, err := c.present(name)
	if errors.Is(err, workspace.ErrNotFound) {
		return agentprotocol.Assignment{Workspace: name, WorkspaceID: of.workspaceID, Role: agentprotocol.RoleActive, SelectionImported: true}, nil
	}
	return out, err
}

// cancelLeft cancels what a session's agent still does for a move that waits for it no more: the
// host was away when the move went on without it.
func (c *Controller) cancelLeft(ctx context.Context, s *agentsession.Session) {
	for _, named := range s.Hello().Jobs {
		if named.Ended || !cancellable(named.Operation) || c.moves.expects(s.Host(), named.JobID) {
			continue
		}
		// One that ends meanwhile cannot be cancelled, and needs not.
		c.spawn(func() { _, _ = agentsession.Call(ctx, s, agentprotocol.CancelJob{JobID: named.JobID}) })
	}
}

// Move begins the move of a workspace to another host, unless its plan has refusals, which is an
// *agentprotocol.Error of KindMoveRefused. The other refusals are those of PlanMove. volumes are
// those of the workspace that are copied. When ctx ends before the plan is made, nothing begins.
func (c *Controller) Move(ctx context.Context, name, host string, volumes []string) (*Job, error) {
	m := store.Move{ID: agentprotocol.NewID(), Workspace: name, Destination: host, Step: store.MoveCheck}
	plan, err := c.planMove(ctx, m.ID, name, host, &volumes)
	if err != nil {
		return nil, err
	}
	if len(plan.Refusals) > 0 {
		return nil, &agentprotocol.Error{Kind: KindMoveRefused, Message: plan.refusal()}
	}
	m.Source, m.WorkspaceID, m.CreatedAt = plan.source, plan.workspaceID, time.Now()
	plan.planned(&m)
	c.moves.asking.Lock()
	defer c.moves.asking.Unlock()
	if err := c.opts.Data.Update(ctx, func(tx *store.Tx) error {
		on, err := tx.Host(name)
		if err != nil {
			return err
		}
		id, err := tx.WorkspaceID(name)
		if err != nil {
			return err
		}
		if _, creating, err := tx.Creating(name); err != nil {
			return err
		} else if creating || on != m.Source || id != m.WorkspaceID {
			return fmt.Errorf("%w: %s, as it was when the move was planned", workspace.ErrNotFound, name)
		}
		if other, moving, err := tx.UnfinishedMove(name); err != nil {
			return err
		} else if moving {
			return isMoving(other)
		}
		return tx.AddMove(&m)
	}); err != nil {
		return nil, err
	}
	v := c.listed(m)
	v.isPlanned = true
	c.moves.mu.Lock()
	c.moves.all = append(c.moves.all, v)
	c.moves.mu.Unlock()
	// A controller that stops here leaves it to the next one.
	v.begin()
	return v.job, nil
}

// CancelMove has a move be undone, and returns once that is recorded. It is ErrSwitched for one
// that is past that, ErrNotWaiting for one that has ended or is undone because it failed, and for a
// job that is no move, and ErrNoJob for none.
func (c *Controller) CancelMove(ctx context.Context, id string) (*Job, error) {
	v, err := c.moveOf(id)
	if err != nil {
		return nil, err
	}
	return v.job, v.change(ctx, func(m *store.Move) error {
		switch {
		case m.EndedAt != nil:
			return ErrNotWaiting
		case m.Step == store.MoveSwitch || m.Switched():
			return ErrSwitched
		case m.Cancelled:
			return nil
		case !canStop(*m) || stops(*m):
			return ErrNotWaiting
		}
		m.Cancelled = true
		return nil
	}, nil)
}

// DestinationOff has a manager say that the destination of a move that is undone is off, so that
// the source starts the workspace without waiting for it. It is ErrNotWaiting unless the undo waits
// for a destination that is away.
func (c *Controller) DestinationOff(ctx context.Context, id string) error {
	v, err := c.moveOf(id)
	if err != nil {
		return err
	}
	err = v.change(ctx, func(m *store.Move) error {
		if m.EndedAt != nil || m.Step != store.MoveUndo || !m.Starting || m.DestinationDone || m.OwesUndo || c.on(m.Destination) != nil {
			return ErrNotWaiting
		}
		m.OwesUndo = true
		ends(m, time.Now())
		return nil
	}, nil)
	if err == nil {
		v.log(fmt.Sprintf("a manager confirmed that host %s is off; the undo goes on without it, and host %s removes what it has of the move when it is back", v.now().Destination, v.now().Destination))
	}
	return err
}

func (c *Controller) moveOf(id string) (*move, error) {
	if v := c.moves.of(id); v != nil {
		return v, nil
	}
	if _, known := c.Get(id); known {
		return nil, ErrNotWaiting
	}
	return nil, ErrNoJob
}

// move is one move, with the job that managers see.
type move struct {
	c   *Controller
	job *Job
	// isPlanned says that its plan was made for the job, right before it.
	isPlanned bool

	// turn is had by who changes it, over the transaction and what follows from it.
	turn sync.Mutex
	mu   sync.Mutex
	is   store.Move
	// changed is closed, and replaced, when it has.
	changed chan struct{}
	// waiting are the sides that it waits for.
	waiting map[string]bool
}

// listed is a move as the list has it, whose job has said how far it is.
func (c *Controller) listed(m store.Move) *move {
	job := c.newJob(m.ID, m.Workspace, m.Source, "")
	job.operation, job.state, job.limit, job.move = OperationMove, shown, 0, &jobs.Move{From: m.Source, To: m.Destination}
	close(job.decided)
	v := &move{c: c, job: job, is: m, changed: make(chan struct{}), waiting: map[string]bool{}}
	v.tellStep(m)
	job.mu.Lock()
	job.created = m.CreatedAt
	job.mu.Unlock()
	if m.EndedAt != nil {
		v.tellEnd(m)
	}
	return v
}

func (v *move) now() store.Move {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.is
}

func (v *move) changes() <-chan struct{} {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.changed
}

// change is the one place where a move changes. to says how, or why not, which is its error. also
// is stored in the same transaction. What managers see follows once it is stored.
func (v *move) change(ctx context.Context, to func(*store.Move) error, also func(*store.Tx, store.Move) error) error {
	v.turn.Lock()
	defer v.turn.Unlock()
	before := v.now()
	m := before
	if err := to(&m); err != nil {
		return err
	}
	var refusal error
	if err := retry.Until(ctx, v.c.logged("recording how far the move of workspace "+m.Workspace+" is"), func(ctx context.Context) error {
		err := v.c.opts.Data.Update(ctx, func(tx *store.Tx) error {
			if also != nil {
				if err := also(tx, m); err != nil {
					return err
				}
			}
			return tx.SetMove(m)
		})
		if refusal = nil; errors.Is(err, store.ErrNotTheSame) {
			refusal, err = err, nil
		}
		return err
	}); err != nil {
		return err
	}
	if refusal != nil {
		return refusal
	}
	v.mu.Lock()
	v.is = m
	close(v.changed)
	v.changed = make(chan struct{})
	v.mu.Unlock()
	if m.Step != before.Step || m.BeganAt != before.BeganAt && v.c.opts.MoveLimit > 0 {
		v.tellStep(m)
	}
	if m.EndedAt != nil && before.EndedAt == nil {
		v.tellEnd(m)
	}
	v.warns(m)
	v.c.moves.stir()
	if m.EndedAt != nil && before.EndedAt == nil {
		// What managers chose meanwhile.
		v.c.policies.try(m.Workspace)
	}
	return nil
}

// goesOn is change by the move itself, which ends only with the controller.
func (v *move) goesOn(to func(*store.Move)) {
	_ = v.change(v.c.ctx, func(m *store.Move) error { to(m); return nil }, nil)
}

// tell adds an event to the job that managers see.
func (v *move) tell(kind string, data any) {
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	v.job.mu.Lock()
	defer v.job.mu.Unlock()
	v.tellLocked(kind, raw)
}

func (v *move) tellLocked(kind string, raw json.RawMessage) {
	if v.job.state.over() {
		return
	}
	v.job.append(jobs.Event{ID: v.job.next(), At: time.Now(), Type: kind, Data: raw}, time.Now())
}

func (v *move) log(text string) {
	v.tell(jobs.EventLog, struct {
		Text string `json:"text"`
	}{text})
}

// tellStep has the job be in the phase of the move's step, on the host that has the workspace.
func (v *move) tellStep(m store.Move) {
	v.job.mu.Lock()
	defer v.job.mu.Unlock()
	if v.job.host = m.Source; m.Switched() {
		v.job.host = m.Destination
	}
	state := jobs.StateData{State: jobs.Running, Phase: m.Step}
	if limit := v.c.opts.MoveLimit; limit > 0 && m.BeganAt != nil && canStop(m) {
		at := m.BeganAt.Add(limit)
		state.Deadline, state.Limit = &at, &jobs.Limit{Seconds: limit.Seconds(), Scope: jobs.ScopeJob}
	}
	raw, _ := json.Marshal(state)
	v.tellLocked(jobs.EventState, raw)
}

// tellEnd ends the job as the move has.
func (v *move) tellEnd(m store.Move) {
	result := jobs.ResultData{State: jobs.Succeeded}
	switch {
	case m.Cancelled:
		result.State = jobs.Ended
	case m.Failure != nil:
		result.State = jobs.Failed
		result.Error = &jobs.Error{Kind: m.Failure.Kind, Message: fmt.Sprintf("%s; the move was undone, and the workspace is on host %s as it was", m.Failure.Message, m.Source)}
	}
	raw, _ := json.Marshal(result)
	v.job.mu.Lock()
	defer v.job.mu.Unlock()
	if v.job.state.over() {
		return
	}
	v.job.move.WaitingFor = nil
	v.job.append(jobs.Event{ID: v.job.next(), At: *m.EndedAt, Type: jobs.EventResult, Data: raw}, time.Now())
	v.job.state = ended
	close(v.job.done)
}

// warns raises the alerts that a move calls for by now. Each is sent once: the data have a record
// of it. They have it for the source, for which the host in an alert is the workspace's.
func (v *move) warns(m store.Move) {
	raise := func(event string) {
		v.job.mu.Lock()
		defer v.job.mu.Unlock()
		v.c.alert(m.Source, "", v.job.alert(event))
	}
	if m.Switched() {
		raise(alerts.EventWorkspaceMoved)
	}
	if m.EndedAt != nil && m.Failure != nil && !m.Cancelled {
		raise(alerts.EventJobFailed)
	}
}

// waits says whether the move waits for the host of a side, and why, for managers to see.
func (v *move) waits(side, why string) {
	m := v.now()
	v.mu.Lock()
	was := v.waiting[side]
	v.waiting[side] = why != ""
	of := ""
	for _, side := range []string{agentprotocol.SideDestination, agentprotocol.SideSource} {
		// What the destination owes, nobody waits for.
		if v.waiting[side] && (side != agentprotocol.SideDestination || !m.OwesUndo) && of == "" {
			of = side
		}
	}
	// Both sides say it at the same time, and what the later one finds stays.
	v.job.mu.Lock()
	if v.job.state.over() {
		of = ""
	}
	v.job.move.WaitingFor = optional(of)
	v.job.mu.Unlock()
	v.mu.Unlock()
	if why != "" && !was {
		v.log(why)
	}
}

// begin has the move go on beside its caller until it is over or the controller stops.
func (v *move) begin() {
	v.c.spawn(v.watches)
	v.c.spawn(func() {
		repeating := false
		for v.c.ctx.Err() == nil {
			switch m := v.now(); {
			case isOver(m):
				return
			case repeats(m):
				if !repeating {
					repeating = true
					for _, side := range []string{agentprotocol.SideDestination, agentprotocol.SideSource} {
						v.c.spawn(func() { v.repeat(side) })
					}
				}
				changed := v.changes()
				if now := v.now(); now.Step == m.Step && !isOver(now) {
					select {
					case <-changed:
					case <-v.c.ctx.Done():
					}
				}
			case stops(m):
				v.goesOn(func(m *store.Move) { undone(m, nil, time.Now()) })
			case m.Step == store.MoveCheck:
				v.check()
			case m.Step == store.MoveSwitch:
				v.switches()
			default:
				v.takePart(m)
			}
		}
	})
}

// watches has a move that takes longer than it can be undone, and warns once of one that takes
// longer than anyone wants.
func (v *move) watches() {
	limit, warned := v.c.opts.MoveLimit, false
	for v.c.ctx.Err() == nil {
		changed := v.changes()
		m := v.now()
		if m.EndedAt != nil {
			return
		}
		var due <-chan time.Time
		stop := func() bool { return true }
		if m.BeganAt != nil {
			ran := time.Since(*m.BeganAt)
			next := time.Duration(-1)
			if v.c.opts.LongRunning > 0 && !warned {
				if ran >= v.c.opts.LongRunning {
					warned = true
					v.job.mu.Lock()
					v.c.alert(m.Source, "", v.job.alert(alerts.EventJobLongRunning))
					v.job.mu.Unlock()
				} else {
					next = v.c.opts.LongRunning - ran
				}
			}
			if limit > 0 && canStop(m) && !stops(m) {
				if ran >= limit {
					v.goesOn(func(m *store.Move) {
						if canStop(*m) && !stops(*m) {
							m.Failure = &store.MoveFailure{Kind: jobs.KindTimedOut, Message: fmt.Sprintf("the move passed its %s limit in the %s phase", jobs.FormatLimit(limit), m.Step)}
						}
					})
					continue
				}
				if left := limit - ran; next < 0 || left < next {
					next = left
				}
			}
			if next >= 0 {
				timer := time.NewTimer(next)
				due, stop = timer.C, timer.Stop
			}
		}
		select {
		case <-due:
		case <-changed:
		case <-v.c.ctx.Done():
		}
		stop()
	}
}

// pause waits, or until the move changes.
func (v *move) pause(d time.Duration) {
	changed := v.changes()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-changed:
	case <-v.c.ctx.Done():
	}
}

// check waits for the move's turn and for both hosts, and makes the plan again unless that was
// done right before the job began.
func (v *move) check() {
	for v.c.ctx.Err() == nil {
		stirred, changed := v.c.moves.stirs(), v.changes()
		m := v.now()
		side := v.c.moves.blocked(m)
		if side == "" || stops(m) {
			break
		}
		v.isPlanned = false
		v.waits(side, fmt.Sprintf("waiting for another move that host %s takes part in", command{side: side}.host(m)))
		select {
		case <-stirred:
		case <-changed:
		case <-v.c.ctx.Done():
		}
		v.waits(side, "")
	}
	if m := v.now(); stops(m) {
		return
	} else if m.BeganAt == nil {
		v.goesOn(func(m *store.Move) { at := time.Now(); m.BeganAt = &at })
	}
	if v.isPlanned {
		v.goesOn(goOn)
		return
	}
	for _, side := range []string{agentprotocol.SideSource, agentprotocol.SideDestination} {
		if v.reaches(side, true) == nil {
			return
		}
	}
	m := v.now()
	v.log("checking both hosts again")
	ctx, cancel := v.untilStopped()
	defer cancel()
	plan, err := v.c.planMove(ctx, m.ID, m.Workspace, m.Destination, &m.Volumes)
	switch {
	case v.c.ctx.Err() != nil || stops(v.now()):
	case err == nil && plan.passes():
		v.pause(busyPause)
	case err != nil:
		v.goesOn(func(m *store.Move) { undone(m, failureOf(err, kindMoveFailed), time.Now()) })
	case len(plan.Refusals) > 0:
		v.goesOn(func(m *store.Move) {
			undone(m, &store.MoveFailure{Kind: KindMoveRefused, Message: plan.refusal()}, time.Now())
		})
	default:
		v.goesOn(func(m *store.Move) {
			plan.planned(m)
			if !stops(*m) {
				goOn(m)
			}
		})
	}
}

// untilStopped is a context that ends when the move is to be undone.
func (v *move) untilStopped() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(v.c.ctx)
	v.c.spawn(func() {
		for {
			changed := v.changes()
			if stops(v.now()) {
				cancel()
				return
			}
			select {
			case <-changed:
			case <-ctx.Done():
				return
			}
		}
	})
	return ctx, cancel
}

// switches gives the workspace to the destination, in the transaction that records it.
func (v *move) switches() {
	err := v.change(v.c.ctx, func(m *store.Move) error { goOn(m); return nil }, func(tx *store.Tx, m store.Move) error { return tx.SwitchMove(m) })
	switch {
	case errors.Is(err, store.ErrNotTheSame):
		v.goesOn(func(m *store.Move) { undone(m, failureOf(err, kindMoveFailed), time.Now()) })
	case err == nil:
		m := v.now()
		v.log(fmt.Sprintf("workspace %s is on host %s now", m.Workspace, m.Destination))
		v.c.opts.Logf("menagerie: moved workspace %s from host %s to host %s", m.Workspace, m.Source, m.Destination)
	}
}

// failureOf is what a move fails with because of an error.
func failureOf(err error, kind string) *store.MoveFailure {
	var refused *agentprotocol.Error
	if errors.As(err, &refused) {
		kind = refused.Kind
	}
	return &store.MoveFailure{Kind: kind, Message: err.Error()}
}

// outcome is what became of a job of a step.
type outcome struct {
	is outcomeKind
	// failure is why it failed.
	failure *store.MoveFailure
	// why is what it was lost with.
	why string
}

// losing is a job that was lost with the host that had it.
func losing(host string) outcome {
	return outcome{is: lostJob, why: fmt.Sprintf("the agent of host %s restarted, or its connection ended", host)}
}

type outcomeKind int

// What becomes of a job, the one that counts most last.
const (
	wasDone outcomeKind = iota
	// stopped is one that was not needed any more.
	stopped
	// later is one that was not sent, or that the agent refused for now. It is sent again, and
	// nothing was lost.
	later
	// failedJob is one that the agent refused or that failed.
	failedJob
	// lostJob is one of which nobody knows what became.
	lostJob
)

// takePart has the jobs of a part be done before the switch, and records what came of them.
func (v *move) takePart(m store.Move) {
	came := v.attempt(m, todo(m))
	if v.c.ctx.Err() != nil {
		return
	}
	v.goesOn(func(m *store.Move) {
		switch now := time.Now(); {
		case stops(*m):
			undone(m, nil, now)
		case came.is == wasDone:
			goOn(m)
		case came.is == failedJob:
			undone(m, came.failure, now)
		case came.is == lostJob:
			lost(m, came.why, now)
		default:
			forgetJobs(m)
		}
	})
	if came.is == lostJob && v.now().Step == m.Step {
		v.log(fmt.Sprintf("a job was lost, because %s; it is done again", came.why))
	}
	if (came.is == later || came.is == stopped) && v.now().Step == m.Step {
		v.pause(busyPause)
	}
}

// repeat has the job of a side be done in a release or an undo, again and again until it succeeds.
func (v *move) repeat(side string) {
	for wait := firstPause; v.c.ctx.Err() == nil; {
		changed := v.changes()
		m := v.now()
		if isOver(m) {
			return
		}
		mine := slices.DeleteFunc(todo(m), func(x command) bool { return x.side != side })
		if len(mine) == 0 {
			if m.EndedAt != nil && side == agentprotocol.SideSource {
				return
			}
			select {
			case <-changed:
			case <-v.c.ctx.Done():
			}
			continue
		}
		came := v.attempt(m, mine)
		if v.c.ctx.Err() != nil {
			return
		}
		v.goesOn(func(m *store.Move) {
			if came.is == wasDone {
				did(m, side, time.Now())
			} else if side == agentprotocol.SideSource {
				m.SourceJob = ""
			} else {
				m.DestinationJob = ""
			}
		})
		switch came.is {
		case wasDone:
			wait = firstPause
		case failedJob:
			v.log(fmt.Sprintf("host %s could not do its part of the step %s, which is tried again: %s", mine[0].host(m), m.Step, came.failure.Message))
			v.sleep(wait)
			wait = min(2*wait, lastPause)
		case later:
			v.sleep(busyPause)
		}
	}
}

func (v *move) sleep(d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-v.c.ctx.Done():
	}
}

// reaches waits for the session of a side's host that takes commands, and has the assignments that
// it began with. It is nil when the controller stops, or, when that can be, the move is to be
// undone.
func (v *move) reaches(side string, stoppable bool) *agentsession.Session {
	defer v.waits(side, "")
	for {
		stirred, changed := v.c.moves.stirs(), v.changes()
		m := v.now()
		if v.c.ctx.Err() != nil || stoppable && stops(m) {
			return nil
		}
		host := command{side: side}.host(m)
		if s, open := v.c.sessions.Session(host); open {
			if p := v.c.on(host); p != nil && p.hasJoined() {
				select {
				case <-p.assigned:
				case <-v.c.ctx.Done():
				}
				return s
			}
		}
		v.waits(side, fmt.Sprintf("waiting for host %s, which is away", host))
		select {
		case <-stirred:
		case <-changed:
		case <-v.c.ctx.Done():
		}
	}
}

// attempt has the jobs of these commands be done once, all at the same time, and says what became
// of them. When one of a pair ends without success the other is stopped. Jobs that an earlier
// controller recorded are gone on with, and not sent again when their agent knows them.
func (v *move) attempt(m store.Move, commands []command) outcome {
	stoppable := !repeats(m)
	sessions := make([]*agentsession.Session, len(commands))
	for i, x := range commands {
		if sessions[i] = v.reaches(x.side, stoppable); sessions[i] == nil {
			return outcome{is: stopped}
		}
	}
	sent := make([]*Job, len(commands))
	resumed, pair := false, ""
	for i, x := range commands {
		if id := recorded(m, x.side); id != "" {
			resumed = true
			if job, known := v.c.job(id); known && job.host == x.host(m) {
				sent[i] = job
			}
		}
	}
	if !resumed {
		if m.Step == store.MoveCopy {
			// Each pair has an ID of its own, also one that is sent again.
			pair = agentprotocol.NewID()
			defer v.c.sessions.ExpectCopy(pair, m.Source, m.Destination)()
		}
		if m.Step == store.MoveRelease {
			// The agent gives the containers back their restart policy once the workspace is its
			// own, and lets go of one that is not any more.
			if err := v.c.assign(v.c.ctx, sessions[0]); err != nil {
				return outcome{is: later}
			}
		}
		if !v.send(m, commands, sessions, sent, pair, stoppable) {
			return outcome{is: stopped}
		}
	}
	// over is closed when one of them has not succeeded.
	over := make(chan struct{})
	stop := sync.OnceFunc(func() { close(over) })
	came := make(chan outcome, len(commands))
	for i, x := range commands {
		follow := func() {
			out := losing(x.host(m))
			if sent[i] != nil {
				out = v.follow(sent[i], x, stoppable, over)
			}
			if out.is != wasDone {
				stop()
			}
			came <- out
		}
		if !v.c.spawn(follow) {
			return outcome{is: stopped}
		}
	}
	var worst outcome
	for range commands {
		if out := <-came; out.is > worst.is {
			worst = out
		} else if out.is == failedJob && worst.is == failedJob {
			worst.failure = both(worst.failure, out.failure)
		}
	}
	if len(commands) > 1 && worst.is == failedJob {
		// The controller carries the bytes, so a side whose connection has ended, or that an
		// earlier controller had, fails both.
		for i, x := range commands {
			if resumed {
				return outcome{is: lostJob, why: "the controller restarted"}
			}
			if now, _ := v.c.sessions.Session(x.host(m)); now != sessions[i] {
				return losing(x.host(m))
			}
		}
	}
	return worst
}

// both is why a pair failed whose two sides did. One that says no more than that its stream ended
// has failed because of the other.
func both(a, b *store.MoveFailure) *store.MoveFailure {
	switch {
	case a.Kind == agentprotocol.KindCopyEnded:
		return b
	case b.Kind == agentprotocol.KindCopyEnded:
		return a
	}
	return &store.MoveFailure{Kind: a.Kind, Message: a.Message + "; the other host: " + b.Message}
}

// send records the jobs of these commands and then has them sent. It is false when the move is to
// be undone by then, and nothing was.
func (v *move) send(m store.Move, commands []command, sessions []*agentsession.Session, sent []*Job, pair string, stoppable bool) bool {
	for i, x := range commands {
		job := v.c.newJob(agentprotocol.NewID(), m.Workspace, x.host(m), sessions[i].Hello().ProcessID)
		job.operation, job.session, job.parameters, job.limit = x.operation, sessions[i], parametersOf(m, x, pair), 0
		job.step = &stepOf{m.ID, m.WorkspaceID}
		sent[i] = job
	}
	if err := v.change(v.c.ctx, func(m *store.Move) error {
		if stoppable && stops(*m) {
			return errOver
		}
		for i, x := range commands {
			records(m, x, sent[i].id)
		}
		return nil
	}, nil); err != nil {
		return false
	}
	for i, x := range commands {
		if line := says(m, x); line != "" {
			v.log(line)
		}
		// From here on it is sent, or ends with its session.
		v.c.happen(sent[i], happened{h: isAsked})
	}
	return true
}

// follow adds what a step's job says to the console of the move until the job has ended. over says
// that it is not needed any more.
func (v *move) follow(job *Job, x command, stoppable bool, over <-chan struct{}) outcome {
	host := job.host
	defer v.waits(x.side, "")
	var after int64
	var asked chan error
	stop, refused := false, false
	for {
		stirred, changed := v.c.moves.stirs(), v.changes()
		select {
		case <-over:
			stop = true
		default:
			stop = stop || stoppable && stops(v.now())
		}
		if stop {
			// It is closed for good.
			over = nil
		}
		away := v.c.at(job) == nil
		if stop && away {
			// It is not waited for. The agent is told to end it when it is back.
			v.c.happen(job, happened{h: losesHost})
			return losing(host)
		}
		why := ""
		if away {
			why = fmt.Sprintf("waiting for host %s, which is away", host)
		}
		v.waits(x.side, why)

		events, done, more := job.EventsAfter(after)
		for _, e := range events {
			after = e.ID
			if e.Type == jobs.EventLog || e.Type == agentprotocol.EventProgress {
				v.tell(e.Type, e.Data)
			}
		}
		var decided <-chan struct{}
		select {
		case <-job.decided:
			if out, final := job.became(done); final {
				return out
			}
		default:
			decided = job.decided
		}
		if stop && decided == nil && asked == nil && !refused && x.cancels() {
			asked = make(chan error, 1)
			v.c.happen(job, happened{h: isToCancel, asker: asked})
		}
		select {
		case <-more:
		case <-decided:
		case <-stirred:
		case <-changed:
		case <-over:
		case err := <-asked:
			// It has to end by itself when it cannot be cancelled. A host that was away is asked again.
			asked, refused = nil, !errors.Is(err, ErrOffline)
		case <-v.c.ctx.Done():
			return outcome{is: stopped}
		}
	}
}

// became is what became of a step's job that is decided, and false while it runs.
func (j *Job) became(done bool) (outcome, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.state.known() {
		var refused *agentprotocol.Error
		switch {
		case j.refusal == nil:
			return losing(j.host), true
		case errors.Is(j.refusal, ErrOffline), errors.As(j.refusal, &refused) && refused.Kind == kindWorkspaceBusy:
			return outcome{is: later}, true
		}
		return outcome{is: failedJob, failure: failureOf(j.refusal, kindMoveFailed)}, true
	}
	if !done || !j.state.over() {
		return outcome{}, false
	}
	switch {
	case j.view.State == jobs.Succeeded:
		return outcome{}, true
	case j.view.State == jobs.Ended:
		return outcome{is: stopped}, true
	case j.failure != nil && j.failure.Kind == KindAgentRestarted:
		// The controller says so of a job whose agent's process has gone, and an agent of one that
		// it ends because its process does.
		return losing(j.host), true
	case j.failure != nil:
		return outcome{is: failedJob, failure: &store.MoveFailure{Kind: j.failure.Kind, Message: j.failure.Message}}, true
	}
	return outcome{is: failedJob, failure: &store.MoveFailure{Kind: kindMoveFailed, Message: "a job of the move failed and did not say why"}}, true
}
