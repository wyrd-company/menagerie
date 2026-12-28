package agent

import "github.com/wyrd-company/menagerie/backend/internal/jobs"

// Began tells the agent of a job as the engine does.
func (a *Agent) Began(job *jobs.Job) { a.began(job) }

// Decided is what Hang calls looking with once the data have said whether the workspace root is
// the host's, and before the agent remembers it.
const Decided = decided

// RootProblem is why the agent cannot use its workspace root, "" while it can.
func RootProblem(a *Agent) string {
	a.looks.mu.Lock()
	defer a.looks.mu.Unlock()
	return a.looks.problem
}

// Hang calls looking with the name of each workspace as a look at it begins, and with "" as
// the workspace root is listed, which waits for it.
func Hang(a *Agent, looking func(workspace string)) {
	a.looks.mu.Lock()
	defer a.looks.mu.Unlock()
	a.looks.looking = looking
}

// Reported calls reported once, after the next report was sent and before the job that it
// is of gives back its workspace's slot.
func Reported(a *Agent, reported func()) {
	a.looks.mu.Lock()
	defer a.looks.mu.Unlock()
	a.looks.awaited = reported
}
