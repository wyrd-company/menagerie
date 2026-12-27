// ---
// relationships:
//   implements: controller-and-agents
// ---

package controller

import (
	"context"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
)

// due is an alert that a change of a job calls for.
type due struct {
	host, event string
	snap        jobs.Snapshot
}

// ledger sends the alerts that are due, in the order they fell due, unless the data
// has a record of an earlier attempt. It sends none before it has looked, so while
// the database is busy they wait.
type ledger struct {
	c *Controller
	// looking ends lookTime after the controller stopped: an alert that fell due
	// just before is still sent, but nothing waits longer for a database that is
	// busy then.
	looking context.Context

	mu sync.Mutex
	// waiting are those that no one has looked for, and sending says that someone
	// does.
	waiting []due
	sending bool
}

// lookTime is how long the ledger goes on looking after the controller stopped.
const lookTime = time.Second

func newLedger(c *Controller) *ledger {
	looking, end := context.WithCancel(context.WithoutCancel(c.ctx))
	context.AfterFunc(c.ctx, func() { time.AfterFunc(lookTime, end) })
	return &ledger{c: c, looking: looking}
}

func (l *ledger) add(alerts []due) {
	if l.c.opts.Alerts == nil || len(alerts) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.waiting = append(l.waiting, alerts...)
	if !l.sending {
		l.sending = l.c.spawn(l.send)
	}
	if !l.sending {
		for _, a := range l.waiting {
			l.drops(a)
		}
		l.waiting = nil
	}
}

// drops logs an alert that is not sent because the controller stopped. When its job's
// agent still knows the job, the next controller gets its events again, and sends it.
func (l *ledger) drops(a due) {
	l.c.opts.Logf("menagerie: %s alert for job %s dropped: the controller stopped before it was known whether it was sent", a.event, a.snap.JobID)
}

func (l *ledger) send() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.waiting) > 0 {
		next := l.waiting[0]
		l.waiting = l.waiting[1:]
		l.mu.Unlock()
		l.sendOne(next)
		l.mu.Lock()
	}
	l.sending = false
}

// sendOne sends an alert, unless its delivery was attempted before this controller
// started, and has it recorded when its delivery has been.
func (l *ledger) sendOne(a due) {
	c, job := l.c, a.snap.JobID
	var sent bool
	if err := retry.Until(l.looking, c.logged("looking for an earlier "+a.event+" alert of job "+job), func(ctx context.Context) (err error) {
		sent, err = c.opts.Data.AlertSent(ctx, a.host, job, a.event)
		return err
	}); err != nil {
		l.drops(a)
		return
	} else if sent {
		return
	}
	attempted := func(ctx context.Context) {
		if err := retry.Until(ctx, c.logged("recording the "+a.event+" alert of job "+job), func(ctx context.Context) error {
			return c.opts.Data.RecordAlert(ctx, a.host, job, a.event)
		}); err != nil {
			c.opts.Logf("menagerie: the %s alert of job %s was sent and is not recorded, so it can be sent once more: %v", a.event, job, err)
		}
	}
	switch a.event {
	case alerts.EventJobFailed:
		c.opts.Alerts.JobFailed(a.snap, attempted)
	case alerts.EventJobLongRunning:
		c.opts.Alerts.JobLongRunning(a.snap, attempted)
	}
}
