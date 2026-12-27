package agent

import "github.com/wyrd-company/menagerie/backend/internal/jobs"

// Began is what the job engine calls for each job that starts.
func (a *Agent) Began(job *jobs.Job) { a.began(job) }
