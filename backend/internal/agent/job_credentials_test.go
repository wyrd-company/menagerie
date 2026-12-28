package agent_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

type jobKeySource struct {
	lists atomic.Int32
}

func (*jobKeySource) AppChoices() []gitcreds.App { return nil }

func (s *jobKeySource) Keys(context.Context) ([]gitcreds.Key, error) {
	if s.lists.Add(1) == 1 {
		return []gitcreds.Key{{PublicKey: "current-key"}}, nil
	}
	return nil, nil
}

func TestJobChecksCredentialsOnlyForCurrentAssignmentsWithAFreeSlot(t *testing.T) {
	const (
		correctedJob = "0000000000000000000000000000000c"
		competingJob = "0000000000000000000000000000000d"
	)
	source := &jobKeySource{}
	commit := func(id, repository, key string) agentprotocol.StartJob {
		p := start(id, agentprotocol.OperationCommit, "alpha")
		p.Assignment = at("alpha", repository)
		p.Assignment.BackupRepository.Credential = &agentprotocol.Credential{SSHKey: key}
		p.Parameters = agentprotocol.CommitParameters{Message: "message"}
		return p
	}
	var preparations atomic.Int32
	inBubble(t, func(r *rig) agent.Operations {
		return agent.Operations{
			agentprotocol.OperationStop: r.waiting,
			agentprotocol.OperationCommit: func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
				if command.JobID == correctedJob && preparations.Add(1) == 1 {
					// One job finishes between the credential check and the slot acquisition.
					job, err := r.jobs.StartAs(competingJob, "alpha", agentprotocol.OperationStop,
						func(context.Context, *jobs.Run) error { return nil })
					if err != nil {
						return nil, err
					}
					<-job.Done()
				}
				return func(context.Context, *jobs.Run) error { return nil }, nil
			},
		}
	}, func(r *rig) {
		s := r.session()
		stop := start(jobA, agentprotocol.OperationStop, "alpha")
		stop.Assignment = at("alpha", "current")
		if _, err := ask(r, s, stop); err != nil {
			r.Fatal(err)
		}
		job, ok := r.jobs.Get(jobA)
		if !ok {
			r.Fatal("stop did not start a job")
		}
		_, err := ask(r, s, commit(jobB, "current", "current-key"))
		var refused *agentprotocol.Error
		if !errors.As(err, &refused) || refused.Kind != agent.KindWorkspaceBusy || refused.ActiveJobID != jobA || source.lists.Load() != 0 {
			r.Fatalf("busy command answered %v after %d key listings", err, source.lists.Load())
		}
		close(r.release)
		<-job.Done()
		if _, err := ask(r, s, commit(jobB, "current", "current-key")); !errors.As(err, &refused) || refused.Kind != agent.KindWorkspaceBusy || refused.ActiveJobID != jobA || source.lists.Load() != 0 {
			r.Fatalf("replayed busy command answered %v after %d key listings", err, source.lists.Load())
		}

		if _, err := ask(r, s, commit(correctedJob, "old", "old-key")); kind(err) != "assignment-outdated" || source.lists.Load() != 0 {
			r.Fatalf("outdated command answered %v after %d key listings", err, source.lists.Load())
		}
		current := commit(correctedJob, "current", "current-key")
		first, err := ask(r, s, current)
		if err != nil || source.lists.Load() != 1 || preparations.Load() != 2 {
			r.Fatalf("corrected command answered %v after %d key listings and %d preparations", err, source.lists.Load(), preparations.Load())
		}
		if again, err := ask(r, r.again(), current); again != first || err != nil || source.lists.Load() != 1 || len(r.jobs.All()) != 3 {
			r.Fatalf("replayed start answered %s, %v after %d key listings and %d jobs", again, err, source.lists.Load(), len(r.jobs.All()))
		}
	}, func(r *rig) {
		r.credentials = source
		r.there(at("alpha", "current"))
	})
}
