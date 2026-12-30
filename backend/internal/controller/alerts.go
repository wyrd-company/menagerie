// ---
// relationships:
//   implements: controller-and-agents
// ---

package controller

import (
	"context"

	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// due is an alert that a change of a job calls for.
type due struct {
	event string
	snap  jobs.Snapshot
}

// alert raises an alert of a job of this process of a host's agent, unless this controller has, or an earlier one
// attempted it: a controller that started again gets the events of a job again.
func (c *Controller) alert(host, process string, d due) {
	a := store.Alert{Host: host, Job: d.snap.JobID, Event: d.event}
	if c.opts.Alerts == nil || !c.raises(a) {
		return
	}
	attempted := func(ctx context.Context) {
		if err := retry.Until(ctx, c.logged("recording the "+a.Event+" alert of job "+a.Job), func(ctx context.Context) error {
			return c.opts.Data.RecordAlert(ctx, a, process)
		}); err != nil {
			c.opts.Logf("menagerie: the %s alert of job %s was sent and is not recorded, so it can be sent once more: %v", a.Event, a.Job, err)
		}
	}
	switch d.event {
	case alerts.EventJobFailed:
		c.opts.Alerts.JobFailed(d.snap.Host, d.snap, attempted)
	case alerts.EventJobLongRunning:
		c.opts.Alerts.JobLongRunning(d.snap.Host, d.snap, attempted)
	case alerts.EventWorkspaceMoved:
		c.opts.Alerts.WorkspaceMoved(d.snap.Host, d.snap, attempted)
	}
}

// raises says whether an alert is raised for the first time, and remembers it.
func (c *Controller) raises(a store.Alert) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.raised[a] {
		return false
	}
	c.raised[a] = true
	return true
}
