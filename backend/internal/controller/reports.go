// ---
// relationships:
//   implements: controller-and-agents
//   references: agent-protocol
// ---

package controller

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// reports records what the hosts report, each host's in the order it came. The sessions
// do not wait for the data: a report waits here, and the end of a job waits for the
// reports that came before it.
type reports struct {
	c  *Controller
	mu sync.Mutex
	// waiting has those of each host that are not recorded, the one that is being recorded
	// first. A host with one has a goroutine that records them.
	waiting map[string][]*report
	// inventoried are the hosts whose inventory this controller has recorded. The channel
	// is closed, and replaced, when one more is.
	inventoried map[string]bool
	arrived     chan struct{}
}

// report is one change of the data that a host calls for.
type report struct {
	what string
	// record makes the change, and then is called once it is there.
	record func(*store.Tx) error
	then   func()
	// recorded is closed after that.
	recorded chan struct{}
}

func newReports(c *Controller) *reports {
	return &reports{c: c, waiting: map[string][]*report{}, inventoried: map[string]bool{}, arrived: make(chan struct{})}
}

// put has a change recorded after those of the host that wait.
func (r *reports) put(host string, change *report) {
	change.recorded = make(chan struct{})
	r.mu.Lock()
	defer r.mu.Unlock()
	r.waiting[host] = append(r.waiting[host], change)
	if len(r.waiting[host]) == 1 {
		r.c.spawn(func() { r.run(host, change) })
	}
}

// said has a change recorded that an agent calls for, which dialed with key. The transaction
// checks that this is still the key of the host. What an agent has said and what is not
// recorded when its key is retired or its host is removed is dropped, so that it speaks neither
// for the agent that has the host now nor for a host that is not there.
func (r *reports) said(host, key string, change *report) {
	record, then, speaks := change.record, change.then, false
	change.record = func(tx *store.Tx) (err error) {
		if speaks, err = tx.Speaks(host, key); err != nil || !speaks {
			return err
		}
		return record(tx)
	}
	change.then = func() {
		if speaks && then != nil {
			then()
		}
	}
	r.put(host, change)
}

// run records a host's changes until none waits or the controller stops.
func (r *reports) run(host string, change *report) {
	for change != nil {
		if err := retry.Until(r.c.ctx, r.c.logged(change.what), func(ctx context.Context) error {
			return r.c.opts.Data.Update(ctx, change.record)
		}); err != nil {
			return
		}
		if change.then != nil {
			change.then()
		}
		close(change.recorded)
		r.mu.Lock()
		r.waiting[host] = r.waiting[host][1:]
		if change = nil; len(r.waiting[host]) > 0 {
			change = r.waiting[host][0]
		} else {
			delete(r.waiting, host)
		}
		r.mu.Unlock()
	}
}

// before is closed once what a host has reported so far is recorded. It is nil when that
// is so already.
func (r *reports) before(host string) <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if waiting := r.waiting[host]; len(waiting) > 0 {
		return waiting[len(waiting)-1].recorded
	}
	return nil
}

// release has the end of a create recorded after what its host has reported so far, and
// returns what is closed then. The change is the controller's, and not a session's or a request's: a job
// outlives them.
func (r *reports) release(host, workspace, job string) <-chan struct{} {
	var out settled
	change := &report{
		what: "releasing the name of workspace " + workspace,
		record: func(tx *store.Tx) (err error) {
			out, err = settle(tx, workspace, nameEvent{job: job})
			return err
		},
		then: func() { r.c.followed(map[string]settled{workspace: out}) },
	}
	r.put(host, change)
	return change.recorded
}

// received records a report of a session.
func (r *reports) received(s *agentsession.Session, message agentprotocol.Report) {
	host, process, at := s.Host(), s.Hello().ProcessID, time.Now()
	switch m := message.(type) {
	case agentprotocol.WorkspaceReport:
		var out settled
		r.said(host, s.Key(), &report{
			what: "recording the report of host " + host + " on workspace " + m.Report.Workspace,
			record: func(tx *store.Tx) (err error) {
				if out, err = record(tx, host, process, m.Report); err != nil {
					return err
				}
				return tx.SetReportedAt(host, at)
			},
			then: func() { r.c.followed(map[string]settled{m.Report.Workspace: out}) },
		})
	case agentprotocol.Inventory:
		var out map[string]settled
		r.said(host, s.Key(), &report{
			what: "recording the inventory of host " + host,
			record: func(tx *store.Tx) (err error) {
				if out, err = recordAll(tx, host, process, m); err != nil {
					return err
				}
				if err := tx.Describe(host, described(m.Host)); err != nil {
					return err
				}
				return tx.SetReportedAt(host, at)
			},
			then: func() {
				r.c.followed(out)
				r.first(s, out)
				if m.Host.WorkspaceRootProblem == nil {
					r.c.spawn(func() { r.c.policies.hasRoot(host) })
				}
			},
		})
	}
}

// described is what an agent says of its host as the data keep it.
func described(h agentprotocol.Host) store.Described {
	return store.Described{MenagerieVersion: h.MenagerieVersion, Architecture: h.Architecture, FreeBytes: h.FreeBytes}
}

// followed does what the settled names call for.
func (c *Controller) followed(names map[string]settled) {
	for _, name := range slices.Sorted(maps.Keys(names)) {
		s := names[name]
		switch {
		case s.backups != "":
			c.opts.Logf("menagerie: dropped workspace %s, which host %s has ended: the folder there counts as another one and is not backed up; the dropped one backed up to %s; if the workspace that is listed now is the same one, Move backups attaches that repository again", name, s.dropped, s.backups)
		case s.dropped != "":
			c.opts.Logf("menagerie: dropped workspace %s, which host %s has ended: the folder there counts as another one; the dropped one had no backup repository", name, s.dropped)
		}
		if s.discovered != "" {
			c.opts.Logf("menagerie: found workspace %s on host %s", name, s.discovered)
		}
		if s.taken {
			c.imported(name)
		}
	}
}

// imported applies a selection that was taken from a binding, which then has the
// required policies too, and names each value that is not the workspace's name, so that
// an operator sees a workspace whose values reach past its own key.
func (c *Controller) imported(name string) {
	selection, err := c.opts.Data.Selection(c.ctx, name)
	if err != nil {
		return
	}
	for _, value := range slices.Sorted(maps.Keys(selection.Values)) {
		if selection.Values[value] != name {
			c.opts.Logf("menagerie: imported value %s=%s of workspace %s differs from its name", value, selection.Values[value], name)
		}
	}
	c.policies.want(name, nil)
}

// first applies, once the first inventory of a host is recorded in this controller, the
// selection of each of its workspaces whose binding does not have it. A failed
// attempt is not repeated until something else calls for it. An inventory that is recorded
// once its session is over is not the first: the next one is, of whichever agent has the
// host then.
func (r *reports) first(s *agentsession.Session, names map[string]settled) {
	host := s.Host()
	r.mu.Lock()
	if s.Over() {
		r.mu.Unlock()
		return
	}
	again := r.inventoried[host]
	r.inventoried[host] = true
	close(r.arrived)
	r.arrived = make(chan struct{})
	r.mu.Unlock()
	if again {
		return
	}
	var unapplied []string
	if err := retry.Until(r.c.ctx, r.c.logged("finding the policies that host "+host+" has not applied"), func(ctx context.Context) error {
		return r.c.opts.Data.Update(ctx, func(tx *store.Tx) error {
			unapplied = nil
			reports, err := tx.ReportsBy(host)
			if err != nil {
				return err
			}
			for _, report := range reports {
				on, err := tx.Host(report.Workspace)
				if err != nil {
					return err
				}
				if _, creating, err := tx.Creating(report.Workspace); err != nil {
					return err
				} else if on != host || creating || !report.HasFolder() || report.Copy != nil || names[report.Workspace].discovered != "" {
					continue
				}
				selection, err := tx.Selection(report.Workspace)
				if err != nil {
					return err
				}
				if selection.Imported && (report.AppliedRevision == nil || *report.AppliedRevision != selection.Revision) {
					unapplied = append(unapplied, report.Workspace)
				}
			}
			return nil
		})
	}); err != nil {
		return
	}
	for _, name := range unapplied {
		r.c.policies.want(name, nil)
	}
}

// forget has the next inventory of a host be its first, once its sessions have ended.
func (r *reports) forget(host string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.inventoried, host)
}

// AwaitInventory waits until the first inventory of a host is recorded, ctx ends or the
// controller stops, which is ErrOffline.
func (c *Controller) AwaitInventory(ctx context.Context, host string) error {
	for {
		c.reports.mu.Lock()
		there, arrived := c.reports.inventoried[host], c.reports.arrived
		c.reports.mu.Unlock()
		if there {
			return nil
		}
		select {
		case <-arrived:
		case <-c.ctx.Done():
			return ErrOffline
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// strand frees the names whose create an earlier controller asked for and nobody can send
// any more: the process it was for is there and does not name the job. That process
// answered or dropped all of an earlier session before it began this one, so it
// refused the job or never got it.
func (c *Controller) strand(hello agentprotocol.Hello, host string) {
	named := map[string]bool{}
	for _, job := range hello.Jobs {
		named[job.JobID] = true
	}
	for _, create := range c.inherited {
		if create.Host != host || create.Process != hello.ProcessID || named[create.Job] {
			continue
		}
		c.reports.release(host, create.Workspace, create.Job)
	}
}

// recordBackupRepository records, once for each job, the repository that a move-backup
// has moved a workspace's backups to. It answers when the agent has stored the
// assignments that say so: a document made before is never stored after them, and the
// job, which keeps the workspace's slot until the answer, leaves no commit that goes
// elsewhere. A refusal is recorded too, so that a repetition is answered as the first was.
func (c *Controller) recordBackupRepository(ctx context.Context, s *agentsession.Session, p agentprotocol.RecordBackupRepository) (none agentprotocol.RecordBackupRepositoryResult, err error) {
	var refusal *agentprotocol.Error
	var speaks bool
	if err := retry.Until(ctx, c.logged("recording the backup repository of workspace "+p.Workspace), func(ctx context.Context) error {
		return c.opts.Data.Update(ctx, func(tx *store.Tx) (err error) {
			if speaks, err = tx.Speaks(s.Host(), s.Key()); err != nil || !speaks {
				return err
			}
			refusal, err = recordRepository(tx, s.Host(), s.Hello().ProcessID, p)
			return err
		})
	}); err != nil {
		return none, err
	}
	if !speaks {
		// Nothing is recorded, neither a repository nor a refusal, so there is no answer. Its
		// session ends now.
		<-ctx.Done()
		return none, ctx.Err()
	}
	if refusal != nil {
		return none, refusal
	}
	c.mu.Lock()
	c.recorded[jobOf{s.Host(), p.JobID}] = true
	c.mu.Unlock()
	return none, c.assign(ctx, s)
}
