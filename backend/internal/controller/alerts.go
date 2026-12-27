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
)

// due is an alert that a change of a job calls for.
type due struct {
	host, event string
	snap        jobs.Snapshot
}

// alert raises an alert. When it is its turn it is sent, unless the data has a record
// of an earlier attempt: a controller that started again gets the events of a job
// again. While the database is busy it is not known whether there is one, so the alert
// waits, and with it those behind it in the queue of Options.Alerts.
func (c *Controller) alert(a due) {
	if c.opts.Alerts == nil {
		return
	}
	job := a.snap.JobID
	delivery := alerts.Delivery{
		Due: func(ctx context.Context) (due bool, err error) {
			err = retry.Until(ctx, c.logged("looking for an earlier "+a.event+" alert of job "+job), func(ctx context.Context) error {
				sent, err := c.opts.Data.AlertSent(ctx, a.host, job, a.event)
				due = !sent
				return err
			})
			return due, err
		},
		Attempted: func(ctx context.Context) {
			if err := retry.Until(ctx, c.logged("recording the "+a.event+" alert of job "+job), func(ctx context.Context) error {
				return c.opts.Data.RecordAlert(ctx, a.host, job, a.event)
			}); err != nil {
				c.opts.Logf("menagerie: the %s alert of job %s was sent and is not recorded, so it can be sent once more: %v", a.event, job, err)
			}
		},
	}
	switch a.event {
	case alerts.EventJobFailed:
		c.opts.Alerts.JobFailed(a.snap, delivery)
	case alerts.EventJobLongRunning:
		c.opts.Alerts.JobLongRunning(a.snap, delivery)
	}
}
