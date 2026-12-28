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
	// assigner sends the session the host's assignments. assigned is closed by isAssigned
	// once the first of them are over, or the session is.
	assigner   *assigner
	assigned   chan struct{}
	isAssigned func()
	// joined is closed, by joins, once the host has nothing that is still to be taken over. Until
	// then it is sent no assignments, nothing that it reports is recorded, and no manager's
	// command goes to it. stirred has something when the data changed since the offer was looked at.
	joined  chan struct{}
	joins   func()
	stirred chan struct{}
	// offered says that the hello named an offer, also once that is settled.
	offered bool
}

// hasJoined says that the host has nothing that is still to be taken over.
func (p *presence) hasJoined() bool {
	select {
	case <-p.joined:
		return true
	default:
		return false
	}
}

// on returns what a host is known to be from its session, nil while there is none. That
// lasts until each call of the session has returned, which is after its end.
func (c *Controller) on(host string) *presence {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hosts[host]
}

// at returns the session of the job's process, nil while there is none.
func (c *Controller) at(job *Job) *presence {
	if p := c.on(job.host); p != nil && p.process == job.process {
		return p
	}
	return nil
}

// opened is when the interval that an event opens began, by the controller's
// clock. An event that comes as it happens opens it now. One that the hello named
// happened before the hello, by the agent's clock.
func (c *Controller) opened(job *Job, event jobs.Event) time.Time {
	p := c.at(job)
	if p == nil || event.ID > p.named[job.id] {
		return time.Now()
	}
	return p.heard.Add(-max(p.said.Sub(event.At), 0))
}

// watch has a job that runs looked at again once it will have run for LongRunning.
// It is called when anything has happened to the job, with the job's lock held.
func (c *Controller) watch(job *Job) {
	if job.timer != nil {
		job.timer.Stop()
		job.timer = nil
	}
	if job.limit <= 0 || job.warned || !job.judged(c.at(job)) {
		return
	}
	job.timer = time.AfterFunc(max(job.limit-job.ran-time.Since(job.open), 0), func() {
		c.happen(job, happened{h: runsLong})
	})
}

// judged says that the job runs as far as its agent can tell now: the session is
// there and the copy has every event the hello named.
func (j *Job) judged(p *presence) bool {
	return p != nil && int64(len(j.events)) >= p.named[j.id] && !j.open.IsZero()
}

// warn returns the alert of a job that has run for that long, the first time it is
// too long.
func (j *Job) warn(ran time.Duration) []due {
	if j.limit <= 0 || j.warned || ran < j.limit {
		return nil
	}
	j.warned = true
	return []due{j.alert(alerts.EventJobLongRunning)}
}
