// ---
// relationships:
//   implements: controller-and-agents
//   references: job-without-timeout-blocks-workspace
// ---

package controller

import (
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// presence is a host whose session is there, with what its hello said.
type presence struct {
	process string
	// said is the hello's time by the agent's clock, and heard by the
	// controller's.
	said, heard time.Time
	// named are the last events of the jobs the hello named.
	named map[string]int64
}

// present returns the session of the job's process, nil while there is none.
func (c *Controller) present(job *Job) *presence {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.hosts[job.host]; p != nil && p.process == job.process {
		return p
	}
	return nil
}

// opened is when the interval that an event opens began, by the controller's
// clock. An event that comes as it happens opens it now. One that the hello named
// happened before the hello, by the agent's clock.
func (c *Controller) opened(job *Job, event jobs.Event) time.Time {
	p := c.present(job)
	if p == nil || event.ID > p.named[job.id] {
		return time.Now()
	}
	return p.heard.Add(-max(p.said.Sub(event.At), 0))
}

// watch has a job that runs warned of once it has run for LongRunning. It is
// called when the job's events or its host's session have changed.
func (c *Controller) watch(job *Job) {
	if job.limit <= 0 {
		return
	}
	p := c.present(job)
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.timer != nil {
		job.timer.Stop()
		job.timer = nil
	}
	if job.warned || !job.judgedLocked(p) {
		return
	}
	job.timer = time.AfterFunc(max(job.limit-job.ran-time.Since(job.open), 0), func() { c.judge(job) })
}

// judgedLocked says that the job runs as far as its agent can tell now: the
// session is there and the copy has every event the hello named.
func (j *Job) judgedLocked(p *presence) bool {
	return p != nil && int64(len(j.events)) >= p.named[j.id] && !j.open.IsZero()
}

// judge warns of a job that runs for too long by now.
func (c *Controller) judge(job *Job) {
	job.turn.Lock()
	defer job.turn.Unlock()
	p := c.present(job)
	job.mu.Lock()
	var raised []due
	if job.judgedLocked(p) {
		raised = job.warnLocked(job.ran + time.Since(job.open))
	}
	job.mu.Unlock()
	for _, alert := range raised {
		c.alert(job, alert)
	}
}

// warnLocked returns the alert of a job that has run for that long, the first
// time it is too long.
func (j *Job) warnLocked(ran time.Duration) []due {
	if j.limit <= 0 || j.warned || ran < j.limit {
		return nil
	}
	j.warned = true
	return []due{{alerts.EventJobLongRunning, j.snapshotLocked()}}
}
