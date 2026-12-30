// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
//   references: menagerie
// ---

package agent

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

const (
	// listEvery is how often the workspace root is listed, for the folders that appear or
	// go without a job.
	listEvery = 2 * time.Second
	// lookWait is how long Docker Engine and the workspace's folder may take for one look,
	// before the agent reports that it cannot say more.
	lookWait = 10 * time.Second
	// bindingWait is how long Wyrwood may take of a look, so that a start with a Wyrwood
	// that does not answer is not kept waiting, as its first inventory waits for the looks.
	bindingWait = 3 * time.Second
	// againEvery is how often a workspace is looked at again that a look did not find whole.
	againEvery = time.Minute
)

// looks is what the agent found as it last looked at each workspace of its host, and what
// of it the controller was told in this session.
//
// A folder is gone only when it is not in the host's workspace root. A root that cannot be
// listed, or in which none of the host's workspaces are, as when a mount is missing, says
// nothing: each workspace is unknown then, and the host reports the problem.
//
// A workspace is looked at by one goroutine at a time, and the root is listed by one. A
// look that is asked for while one runs begins after it, so whoever waits for a look
// sees all that was there when it asked. A folder that never answers thereby holds one
// goroutine, and who waits goes on after lookWait with what is known without it.
type looks struct {
	a *Agent

	mu sync.Mutex
	// flights are the looks at each workspace that run, "" for the listing of the root and
	// inventories for what a session is told of the whole host.
	flights map[string]*flight
	// root is the identity of the workspace root as it was last seen to be the host's, ""
	// before that, and good when that was last stored, zero while the root is away. problem
	// is why it cannot be used now, "" while it can. listing is when the listing that runs
	// began, zero while none does.
	root, problem string
	listing, good time.Time
	// told says that the host has heard which workspaces it has. Until the first assignments
	// say so, no session is told that one is not there; see agentstore. What a look that began
	// before that saw of the root is not remembered: root and good stay as they are, so each
	// workspace is unknown, and it ends no problem.
	told bool
	// listed are the workspaces of the last listing.
	listed []string
	// latest is what the last look at each workspace found. One that is no longer on the
	// host is not in it.
	latest map[string]agentprotocol.ReportedWorkspace
	// unread are the workspaces whose binding Wyrwood could not say.
	unread map[string]bool

	// session is that of the connection, and ctx its context, nil while there is none. sent
	// is what it was told, and whole says that this was the inventory, with sentProblem:
	// from then on each change is sent.
	session     *agentsession.Session
	ctx         context.Context
	sent        map[string]agentprotocol.ReportedWorkspace
	sentProblem string
	whole       bool

	// looking is called as a look begins, with "" for the listing of the root, and with
	// decided once the data have said whether the root is the host's. awaited is called once
	// after a look that was awaited. They are a test's hooks, nil otherwise.
	looking func(workspace string)
	awaited func()
}

// flight is a look that runs.
type flight struct {
	done chan struct{}
	// next is the look that begins after it, nil when nobody asked for one.
	next *flight
	// answered says that what it found was taken.
	answered bool
}

// These are no workspace's names: inventories is a key of the flights, and decided is for
// looking.
const (
	inventories = "/"
	decided     = "/decided"
)

func newLooks(a *Agent) *looks {
	return &looks{a: a, flights: map[string]*flight{}, latest: map[string]agentprotocol.ReportedWorkspace{},
		unread: map[string]bool{}, sent: map[string]agentprotocol.ReportedWorkspace{}}
}

// fly has look run for a key, after the one that runs, and returns the look that begins
// after this call.
func (l *looks) fly(key string, look func(*flight)) *flight {
	l.mu.Lock()
	defer l.mu.Unlock()
	if running := l.flights[key]; running != nil {
		if running.next == nil {
			running.next = &flight{done: make(chan struct{})}
		}
		return running.next
	}
	f := &flight{done: make(chan struct{})}
	l.flights[key] = f
	go func() {
		for f := f; f != nil; {
			look(f)
			close(f.done)
			l.mu.Lock()
			f = f.next
			if f != nil {
				l.flights[key] = f
			} else {
				delete(l.flights, key)
			}
			l.mu.Unlock()
		}
	}()
	return f
}

// at has a workspace looked at.
func (l *looks) at(workspace string) *flight {
	return l.fly(workspace, func(f *flight) {
		if entry, ok := l.look(workspace); ok {
			l.mu.Lock()
			defer l.mu.Unlock()
			f.answered = true
			l.found(workspace, entry)
		}
	})
}

// await has a workspace looked at, and returns when the session has been told what was found,
// also one that has no inventory yet. After lookWait it tells what is known without the look.
// It waits for no session.
func (l *looks) await(workspace string) {
	timer := time.NewTimer(lookWait)
	defer timer.Stop()
	f := l.at(workspace)
	select {
	case <-f.done:
	case <-timer.C:
		l.without(f, workspace)
	}
	l.settle(workspace)
	l.mu.Lock()
	awaited := l.awaited
	l.awaited = nil
	l.mu.Unlock()
	if awaited != nil {
		awaited()
	}
}

// list has the workspace root listed, and each workspace looked at that was last found with a
// folder and has none in it, or the other way round, whatever that look was for.
func (l *looks) list() *flight {
	return l.fly("", func(*flight) {
		l.mu.Lock()
		l.listing = time.Now()
		l.mu.Unlock()
		l.begins("")
		seen, err := l.see(l.a.ctx)
		l.mu.Lock()
		l.listing = time.Time{}
		l.mu.Unlock()
		if err != nil {
			l.trouble(err)
			return
		}
		l.trouble(nil)
		there := map[string]bool{}
		for _, name := range seen.Names {
			there[name] = true
		}
		var changed []string
		l.mu.Lock()
		l.listed = seen.Names
		for name := range there {
			if last, found := l.latest[name]; !found || last.State == agentprotocol.StateNoFolder {
				changed = append(changed, name)
			}
		}
		for name, last := range l.latest {
			if !there[name] && last.State != agentprotocol.StateNoFolder {
				changed = append(changed, name)
			}
		}
		l.mu.Unlock()
		for _, name := range changed {
			l.at(name)
		}
	})
}

// lists has the workspace root listed, and waits for that until ctx ends. After lookWait the
// root is one that does not answer. Nobody waits again for one that hangs: its listing says
// when it no longer does.
func (l *looks) lists(ctx context.Context) error {
	l.mu.Lock()
	hangs := l.problem == noAnswer.Message
	l.mu.Unlock()
	if hangs {
		return nil
	}
	timer := time.NewTimer(lookWait)
	defer timer.Stop()
	select {
	case <-l.list().done:
	case <-timer.C:
		l.trouble(noAnswer)
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// see lists the workspace root. Its error is a *workspace.Unusable, or that this process ends.
func (l *looks) see(ctx context.Context) (seen workspace.Sight, err error) {
	l.mu.Lock()
	is, fresh, told := l.root, time.Since(l.good) < agentstore.SeenEvery, l.told
	l.mu.Unlock()
	// The data are to have when the root was last there, and whoever opens it by them removes
	// the file with which an operator accepts another.
	if seen, err = l.a.opts.HostRequests.Root.See(); err == nil && is != "" && seen.Identity == is && !seen.Marked && fresh {
		return seen, nil
	}
	unusable := (*workspace.Unusable)(nil)
	if err = retry.Until(ctx, l.a.logged("reading which folders the workspace root had"), func(ctx context.Context) (err error) {
		if seen, err = l.a.opts.Data.See(ctx, l.a.opts.HostRequests.Root); errors.As(err, &unusable) {
			return nil
		}
		return err
	}); err != nil {
		return seen, err
	}
	l.begins(decided)
	if unusable != nil {
		return seen, unusable
	}
	if told {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.root, l.good = seen.Identity, time.Now()
	}
	return seen, nil
}

// trouble takes why the workspace root cannot be used, nil when it can. When that has
// changed, the session is told of the whole host again.
func (l *looks) trouble(why error) {
	var unusable *workspace.Unusable
	if why != nil && !errors.As(why, &unusable) {
		return // This process ends.
	}
	problem := ""
	if unusable != nil {
		problem = unusable.Message
	}
	l.mu.Lock()
	before := l.problem
	if problem != "" {
		l.good = time.Time{}
	} else if l.told && l.good.IsZero() {
		// The root was seen before the first assignments, or before it went. The next
		// listing says what it is now.
		problem = before
	}
	if l.problem = problem; before != problem {
		// It is told with the inventory that says why.
		l.whole = false
	}
	l.mu.Unlock()
	switch {
	case before == problem:
		return
	case problem != "":
		l.a.opts.Logf("menagerie: %s", problem)
	default:
		l.a.opts.Logf("menagerie: the workspace root can be used again")
	}
	l.tell()
}

// everything has each workspace looked at that has a folder or that the host holds
// something for, and returns the looks.
func (l *looks) everything(ctx context.Context) map[string]*flight {
	var holders []string
	if err := retry.Until(ctx, l.a.logged("listing what the host holds"), func(ctx context.Context) (err error) {
		holders, err = l.a.opts.Data.Holders(ctx)
		return err
	}); err != nil {
		return nil
	}
	names := map[string]bool{}
	l.mu.Lock()
	for _, name := range l.listed {
		names[name] = true
	}
	for name := range l.latest {
		names[name] = true
	}
	l.mu.Unlock()
	for _, name := range holders {
		names[name] = true
	}
	out := map[string]*flight{}
	for name := range names {
		out[name] = l.at(name)
	}
	return out
}

// keep looks at the host until ctx ends.
func (l *looks) keep(ctx context.Context) {
	if watch := l.a.opts.Containers; watch != nil {
		go watch(ctx, func(folder string) {
			if folder == "" {
				l.everything(ctx)
				return
			}
			name := filepath.Base(folder)
			if own, err := l.a.opts.HostRequests.Root.FolderPath(name); err == nil && own == folder {
				l.at(name)
			}
		})
	}
	lists, again := time.NewTicker(listEvery), time.NewTicker(againEvery)
	defer lists.Stop()
	defer again.Stop()
	for {
		select {
		case <-lists.C:
			// While a listing hangs, this asks for one more at most.
			l.list()
			l.mu.Lock()
			hangs := !l.listing.IsZero() && time.Since(l.listing) >= lookWait
			l.mu.Unlock()
			if hangs {
				l.trouble(noAnswer)
			}
		case <-again.C:
			l.again()
		case <-ctx.Done():
			return
		}
	}
}

// again has the workspaces looked at that a look did not find whole: those whose binding
// Wyrwood could not say, and those whose folder has no applied record, as while it is
// being cloned.
func (l *looks) again() {
	l.mu.Lock()
	names := maps.Clone(l.unread)
	for name, last := range l.latest {
		if last.State != agentprotocol.StateNoFolder && last.AppliedRecord == nil {
			names[name] = true
		}
	}
	l.mu.Unlock()
	for name := range names {
		l.at(name)
	}
}

// starting and ended follow the connection.
func (l *looks) starting(s *agentsession.Session) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.session, l.ctx, l.sent, l.whole = s, nil, map[string]agentprotocol.ReportedWorkspace{}, false
}

// started has the session told of the whole host. ctx is that of the session.
func (l *looks) started(ctx context.Context) {
	l.mu.Lock()
	l.ctx = ctx
	l.mu.Unlock()
	l.tell()
}

func (l *looks) ended() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.session, l.ctx, l.whole = nil, nil, false
}

// tell has the session told of the whole host, after what it is being told now.
func (l *looks) tell() {
	l.fly(inventories, func(*flight) {
		l.mu.Lock()
		ctx, s := l.ctx, l.session
		l.mu.Unlock()
		if s != nil && ctx != nil {
			l.inventory(ctx, s)
		}
	})
}

func problem(message string) *agentprotocol.WorkspaceRootProblem {
	if message == "" {
		return nil
	}
	return &agentprotocol.WorkspaceRootProblem{Message: message}
}

// noAnswer is why a workspace root cannot be used whose listing hangs.
var noAnswer = &workspace.Unusable{Message: "read workspace root: it does not answer"}

// assigned is called once assignments are stored. The first ones that a host gets let its
// inventory go.
func (l *looks) assigned() {
	l.mu.Lock()
	first := !l.told
	l.told = true
	l.mu.Unlock()
	if first {
		l.tell()
	}
}

// inventory sends a session everything that is on the host, once all of it has been
// looked at in this session. While the workspace root cannot be used, each workspace is
// unknown in it, and it says why. A host that has not heard which workspaces it has sends none
// yet, because what an inventory leaves out is gone.
func (l *looks) inventory(ctx context.Context, s *agentsession.Session) {
	l.mu.Lock()
	told := l.told
	l.mu.Unlock()
	if !told || l.lists(ctx) != nil {
		return
	}
	timer := time.NewTimer(lookWait)
	defer timer.Stop()
	late := false
	for name, f := range l.everything(ctx) {
		if !late {
			select {
			case <-f.done:
				continue
			case <-timer.C:
				late = true
			case <-ctx.Done():
				return
			}
		}
		l.without(f, name)
	}
	host := l.a.describe()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.session != s {
		return
	}
	// It can have changed since the host was described.
	host.WorkspaceRootProblem = problem(l.problem)
	if l.whole && l.sentProblem == l.problem && reflect.DeepEqual(l.sent, l.latest) {
		return
	}
	all := agentprotocol.Inventory{Host: host}
	for _, name := range slices.Sorted(maps.Keys(l.latest)) {
		all.Workspaces = append(all.Workspaces, l.latest[name])
	}
	if err := s.Send(ctx, all); err != nil {
		l.unsent(err)
		return
	}
	l.sent, l.sentProblem, l.whole = maps.Clone(l.latest), l.problem, true
}

// without takes what is known of a workspace without the look f, unless that has answered
// by now.
func (l *looks) without(f *flight, workspace string) {
	entry, ok := l.unanswered(workspace)
	l.mu.Lock()
	defer l.mu.Unlock()
	if ok && !f.answered {
		l.found(workspace, entry)
	}
}

// found takes what a look found, and sends it when it says something new. l.mu is held.
func (l *looks) found(workspace string, entry agentprotocol.ReportedWorkspace) {
	if gone(entry) {
		delete(l.latest, workspace)
	} else {
		l.latest[workspace] = entry
	}
	if l.whole {
		l.send(workspace)
	}
}

// settle has the session told what was last found of a workspace before the end of a job
// on it, also before the inventory.
func (l *looks) settle(workspace string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.send(workspace)
}

// send tells the session what was last found of a workspace, unless it knows. l.mu is
// held, so the reports leave in the order of what they say.
func (l *looks) send(workspace string) {
	if l.session == nil || !agentprotocol.ValidWorkspaceName(workspace) {
		return
	}
	now, there := l.latest[workspace]
	told, known := l.sent[workspace]
	if there && known && reflect.DeepEqual(now, told) || !there && !known && l.whole {
		return
	}
	if !there {
		now = agentprotocol.ReportedWorkspace{Workspace: workspace, State: agentprotocol.StateNoFolder}
	}
	if err := l.session.Send(context.WithoutCancel(l.a.ctx), agentprotocol.WorkspaceReport{Report: now}); err != nil {
		l.unsent(err)
		return
	}
	l.sent[workspace] = now
	if !there && l.whole {
		delete(l.sent, workspace)
	}
}

func (l *looks) unsent(err error) {
	if !errors.Is(err, agentsession.ErrEnded) && l.a.ctx.Err() == nil {
		l.a.opts.Logf("menagerie: the workspaces of this host cannot be reported to the controller: %v", err)
	}
}

// gone says that a workspace is no longer on the host: its folder is not there, and the
// host holds nothing for it.
func gone(r agentprotocol.ReportedWorkspace) bool {
	return r.State == agentprotocol.StateNoFolder && len(r.BoundNames) == 0 && r.XolotlKey == nil
}

func (l *looks) begins(key string) {
	l.mu.Lock()
	looking := l.looking
	l.mu.Unlock()
	if looking != nil {
		looking(key)
	}
}

// look finds what the host has of a workspace. It is false when the agent's data cannot
// be read any more, because this process ends.
func (l *looks) look(workspace string) (out agentprotocol.ReportedWorkspace, ok bool) {
	l.begins(workspace)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(l.a.ctx), lookWait)
	defer cancel()
	state, folder, holding, ok := l.folder(l.a.ctx, workspace)
	if !ok {
		return out, false
	}
	switch state {
	case agentprotocol.StateNoFolder:
		out = entry(workspace, holding, false)
		out.State = state
		return out, true
	case agentprotocol.StateUnknown:
		return l.unknown(workspace, holding), true
	}
	out = entry(workspace, holding, true)
	status, err := l.a.opts.HostRequests.Status.Status(ctx, folder)
	if out.State = status.State; err != nil {
		out.State = agentprotocol.StateUnknown
	} else if status.ContainerID != "" {
		out.ContainerID = &status.ContainerID
	}
	if record, err := applied.Read(folder); err == nil {
		out.AppliedRecord = &agentprotocol.AppliedRecord{Source: record.Source, Commit: record.Commit}
		if record.Ref != "" {
			out.AppliedRecord.Ref = &record.Ref
		}
	}
	if revision, ok := l.nameless(ctx, workspace, holding); ok {
		out.AppliedRevision = &revision
	}
	out.Binding = l.binding(ctx, workspace, holding)
	return out, true
}

// folder says whether a workspace's folder is there: with the state no-folder when it is
// not, unknown when the workspace root cannot say so, and "" with its path when it is. The
// data have it by then, and holding is what they say. It is false when they cannot be read
// any more, because this process ends.
func (l *looks) folder(ctx context.Context, name string) (state, path string, holding agentstore.Holding, ok bool) {
	for {
		// What the data say before the look decides whether a create has made the folder
		// since.
		if holding, ok = l.holding(ctx, name); !ok {
			return "", "", holding, false
		}
		there, in, known := l.there(ctx, name)
		if !known {
			return agentprotocol.StateUnknown, "", holding, true
		}
		recorded := true
		if err := retry.Until(ctx, l.a.logged("recording whether workspace "+name+" has its folder"), func(ctx context.Context) (err error) {
			if ctx = l.atTheEnd(ctx); there {
				recorded, err = l.a.opts.Data.Found(ctx, name, in)
			} else {
				recorded, err = l.a.opts.Data.Gone(ctx, name, holding.Folder, in)
			}
			return err
		}); err != nil {
			return "", "", holding, false
		}
		if !recorded {
			// The data may know another root by now.
			l.mu.Lock()
			l.root = ""
			l.mu.Unlock()
			continue
		}
		if holding, ok = l.holding(ctx, name); !ok || !there {
			return agentprotocol.StateNoFolder, "", holding, ok
		}
		path, _ = l.a.opts.HostRequests.Root.FolderPath(name)
		return "", path, holding, true
	}
}

// there says whether a workspace's folder is in the host's workspace root, whose identity is
// in, and is not known while that cannot be used.
func (l *looks) there(ctx context.Context, name string) (there bool, in string, known bool) {
	root := l.a.opts.HostRequests.Root
	for range 2 {
		l.mu.Lock()
		is, problem := l.root, l.problem
		l.mu.Unlock()
		if problem != "" {
			return false, "", false
		}
		if workspace.ValidName(name) != nil && is != "" {
			return false, is, true
		}
		there, in, err := root.SeeFolder(name)
		if err == nil && in.Identity == is {
			if in.Marked {
				_, _ = l.see(ctx) // It removes the file, which says nothing of this folder.
			}
			return there, is, true
		}
		// It is another folder than the one that was last seen to be the root, or none.
		if _, err := l.see(ctx); err != nil {
			l.trouble(err)
			return false, "", false
		}
	}
	return false, "", false
}

// holding reads what the host's data say of a workspace.
func (l *looks) holding(ctx context.Context, workspace string) (out agentstore.Holding, ok bool) {
	err := retry.Until(ctx, l.a.logged("reading what the host holds for workspace "+workspace), func(ctx context.Context) (err error) {
		out, err = l.a.opts.Data.Holding(l.atTheEnd(ctx), workspace)
		return err
	})
	return out, err == nil
}

// atTheEnd is a context for the data that does not end with this process, whose last jobs
// leave something to be read and recorded. That of a session or a request ends as it does.
func (l *looks) atTheEnd(ctx context.Context) context.Context {
	if ctx.Done() == l.a.ctx.Done() {
		return context.WithoutCancel(ctx)
	}
	return ctx
}

// entry is what the host's data say of a workspace.
func entry(workspace string, h agentstore.Holding, folder bool) agentprotocol.ReportedWorkspace {
	out := agentprotocol.ReportedWorkspace{Workspace: workspace, State: agentprotocol.StateUnknown, Values: h.Named.Values,
		AppliedRevision: h.AppliedRevision, FailedRevision: h.FailedRevision, Removing: h.Removing}
	if h.Folder.ID != "" && h.Copy == nil {
		out.WorkspaceID = &h.Folder.ID
	}
	if h.HeldFor != "" {
		out.HeldFor = &h.HeldFor
	}
	if h.Copy != nil && folder {
		out.Copy = &h.Copy.Copy
	}
	if h.Ended != "" {
		out.EndedWorkspaceID = &h.Ended
	}
	for _, n := range h.Held.Names {
		out.BoundNames = append(out.BoundNames, n.Name)
	}
	switch key := h.Named.Key; {
	case folder && key != "":
		out.XolotlKey = &key
	case !folder && len(h.Held.Keys) > 0:
		held := h.Held.Keys[0].String()
		out.XolotlKey = &held
	}
	if h.Failure != nil {
		out.ApplyFailure = &agentprotocol.Error{Kind: h.Failure.Kind, Message: h.Failure.Message}
	}
	return out
}

// unanswered is what is known of a workspace whose folder does not answer.
func (l *looks) unanswered(workspace string) (out agentprotocol.ReportedWorkspace, ok bool) {
	holding, ok := l.holding(l.a.ctx, workspace)
	if !ok {
		return out, false
	}
	return l.unknown(workspace, holding), true
}

// unknown is what the data say of a workspace whose folder nobody can look at, with the
// applied record that it had.
func (l *looks) unknown(workspace string, holding agentstore.Holding) agentprotocol.ReportedWorkspace {
	out := entry(workspace, holding, true)
	l.mu.Lock()
	defer l.mu.Unlock()
	out.AppliedRecord = l.latest[workspace].AppliedRecord
	return out
}

// nameless records a selection as applied that no binding has to hold: the workspace has
// no current name and no job, and its next provisioning job binds the selection. It
// does not cover an attempt that failed.
func (l *looks) nameless(ctx context.Context, workspace string, h agentstore.Holding) (int64, bool) {
	if _, busy := l.a.opts.Jobs.Active(workspace); busy || !h.Assigned || !h.Imported || h.AppliedRevision != nil || h.Failure != nil || h.Held.Current() != "" {
		return 0, false
	}
	if err := l.a.opts.Data.AppliedWithoutName(ctx, workspace, h.SelectionRevision); err != nil {
		return 0, false
	}
	return h.SelectionRevision, true
}

// binding reads what a workspace's binding holds while the controller does not have the
// workspace's selection, nil for any other and while Wyrwood does not answer.
func (l *looks) binding(ctx context.Context, workspace string, h agentstore.Holding) *agentprotocol.Binding {
	lacking := !h.Imported && (h.Assigned || len(h.Held.Names) > 0)
	var out *agentprotocol.Binding
	if lacking && l.a.opts.Binding != nil {
		ctx, cancel := context.WithTimeout(ctx, bindingWait)
		defer cancel()
		binding, err := l.a.opts.Binding(ctx, workspace)
		if err == nil {
			out = &binding
		}
		l.mu.Lock()
		first := err != nil && !l.unread[workspace]
		l.mu.Unlock()
		if first {
			l.a.opts.Logf("menagerie: reading which policies the binding of workspace %s has, which is tried again: %v", workspace, err)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if lacking && out == nil {
		l.unread[workspace] = true
	} else {
		delete(l.unread, workspace)
	}
	return out
}

// usable refuses what needs the workspace root while that cannot be used: a job would write
// below a mount that is missing. It has the root listed, which can be away since it last was.
// While nobody has told the host which workspaces it has, no root is known to be the host's.
func (l *looks) usable(ctx context.Context) error {
	l.mu.Lock()
	told := l.told
	l.mu.Unlock()
	if !told {
		return &workspace.Unusable{Message: "this host has only just connected and has not heard yet which workspaces it has; try again"}
	}
	if err := l.lists(ctx); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.problem != "" {
		return &workspace.Unusable{Message: l.problem}
	}
	return nil
}

// hasBinding says that the last look at a workspace read what its binding holds.
func (l *looks) hasBinding(workspace string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.latest[workspace].Binding != nil
}

// Look looks at the whole host now, and returns when what changed is sent. The agent does
// so by itself as things happen; a test asks for it.
func (a *Agent) Look() {
	<-a.looks.list().done
	for _, f := range a.looks.everything(a.ctx) {
		<-f.done
	}
}

// Wait waits, once Run has returned and the agent's context has ended, until no look runs any
// more, so that nothing uses the agent's data. It is for a test: a look at a folder that never
// answers does not end.
func (a *Agent) Wait() {
	for {
		var running *flight
		a.looks.mu.Lock()
		for _, running = range a.looks.flights {
			break
		}
		a.looks.mu.Unlock()
		if running == nil {
			return
		}
		<-running.done
	}
}

// Workspaces are what the agent last found on its host, in name order.
func (a *Agent) Workspaces() []agentprotocol.ReportedWorkspace {
	a.looks.mu.Lock()
	defer a.looks.mu.Unlock()
	out := []agentprotocol.ReportedWorkspace{}
	for _, name := range slices.Sorted(maps.Keys(a.looks.latest)) {
		out = append(out, a.looks.latest[name])
	}
	return out
}
