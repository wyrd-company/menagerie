// ---
// relationships:
//   validates: [workspace-moves, agent-protocol]
// ---

package agent_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

const move = "ffffffffffffffffffffffffffffffff"

// lastOf is what the controller last heard of a workspace.
func (r *rig) lastOf(name string) (out *agentprotocol.ReportedWorkspace) {
	for _, report := range r.reports() {
		switch m := report.(type) {
		case agentprotocol.WorkspaceReport:
			if m.Report.Workspace == name {
				out = &m.Report
			}
		case agentprotocol.Inventory:
			for _, w := range m.Workspaces {
				if w.Workspace == name {
					out = &w
				}
			}
		}
	}
	return out
}

// TestOnlyTheStepsOfItsMoveReachAWorkspace holds a workspace and then has its folder be a copy.
func TestOnlyTheStepsOfItsMoveReachAWorkspace(t *testing.T) {
	operations := func(*rig) agent.Operations {
		done := func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
			return func(context.Context, *jobs.Run) error { return nil }, nil
		}
		return agent.Operations{"start": done, agentprotocol.OperationMoveUndo: done}
	}
	inBubble(t, operations, func(r *rig) {
		ctx, s := context.Background(), r.session()
		step := start(jobA, agentprotocol.OperationMoveUndo, "sample")
		step.MoveID, step.Parameters = move, agentprotocol.MoveParameters{Side: "source"}
		r.ok(r.data.Hold(ctx, "sample", agentstore.Move{ID: move, Side: "source", Containers: []byte(`[]`)}))
		if _, err := ask(r, s, start(jobB, "start", "sample")); kind(err) != agent.KindWorkspaceMoving {
			t.Errorf("a workspace that is held was started: %v", err)
		}
		// The step's assignment is older than what the host has, which decides nothing.
		if _, err := ask(r, s, step); err != nil {
			t.Errorf("a step of the move was refused: %v", err)
		}
		synctest.Wait()
		if w := r.lastOf("sample"); w == nil || w.HeldFor == nil || *w.HeldFor != move {
			t.Errorf("the controller hears %+v", w)
		}
		r.assign()
		r.ok(r.data.Leave(ctx, "sample", agentstore.Copy{MoveID: move, Made: map[string]string{"data": "then"}, Copy: agentprotocol.Copy{State: "old", Bytes: 7}}))
		r.agent.Look()
		synctest.Wait()
		w := r.lastOf("sample")
		if w == nil || w.Copy == nil || w.Copy.State != "old" || w.Copy.Bytes != 7 || !slices.Equal(w.Copy.Volumes, []string{"data"}) || w.WorkspaceID != nil || w.HeldFor != nil {
			t.Fatalf("the controller hears %+v", w)
		}
		if _, err := ask(r, s, start(strings.Repeat("9", 32), "start", "sample")); kind(err) != agent.KindWorkspaceMoving {
			t.Errorf("a copy was started: %v", err)
		}
		// An assignment makes it the workspace.
		given := start(jobA, "start", "sample").Assignment
		given.WorkspaceID = strings.Repeat("7", 32)
		r.assign(given)
		r.agent.Look()
		synctest.Wait()
		if w := r.lastOf("sample"); w == nil || w.Copy != nil || w.WorkspaceID == nil || *w.WorkspaceID != given.WorkspaceID {
			t.Errorf("the controller hears %+v", w)
		}
	}, func(r *rig) {
		r.makes("sample")
		r.there(start(jobA, "start", "sample").Assignment)
	})
}

// TestACancelEndsAStepThatRuns is of the steps that can take long. The others are waited for.
func TestACancelEndsAStepThatRuns(t *testing.T) {
	for operation, ends := range map[string]bool{agentprotocol.OperationMoveCopy: true, agentprotocol.OperationMoveStop: false} {
		t.Run(operation, func(t *testing.T) {
			operations := func(r *rig) agent.Operations {
				return agent.Operations{operation: func(context.Context, agentprotocol.StartJob) (jobs.Runner, error) {
					return func(ctx context.Context, _ *jobs.Run) error {
						select {
						case <-ctx.Done():
							return context.Cause(ctx)
						case <-r.release:
							return nil
						}
					}, nil
				}}
			}
			inBubble(t, operations, func(r *rig) {
				step := start(jobA, operation, "sample")
				step.MoveID = move
				if step.Parameters = agentprotocol.Parameters(agentprotocol.MoveParameters{Side: "source"}); operation == agentprotocol.OperationMoveCopy {
					step.Parameters = agentprotocol.MoveCopyParameters{Side: "source", CopyID: jobB}
				}
				if _, err := ask(r, r.session(), step); err != nil {
					t.Fatal(err)
				}
				_, err := ask(r, r.session(), agentprotocol.CancelJob{JobID: jobA})
				want := jobs.Running
				if ends {
					want = jobs.Ended
				}
				if job, _ := r.jobs.Get(jobA); (err == nil) != ends || job.Snapshot().State != want {
					t.Errorf("the cancel answered %v, and the job is %s", err, job.Snapshot().State)
				}
				// Another step takes the place of one that can be ended.
				if ends {
					step.JobID = strings.Repeat("8", 32)
					_, err := ask(r, r.session(), step)
					again := step
					again.JobID = strings.Repeat("9", 32)
					if _, second := ask(r, r.session(), again); err != nil || second != nil {
						t.Errorf("the steps were answered %v and %v", err, second)
					}
					if job, _ := r.jobs.Get(step.JobID); job.Snapshot().State != jobs.Ended {
						t.Errorf("the step before is %s", job.Snapshot().State)
					}
					// A cancel of the first comes late, and is of that one alone.
					if _, err := ask(r, r.session(), agentprotocol.CancelJob{JobID: step.JobID}); err != nil {
						t.Error(err)
					}
					if job, _ := r.jobs.Get(again.JobID); job.Snapshot().State != jobs.Running {
						t.Errorf("the step that took its place is %s", job.Snapshot().State)
					}
				}
				close(r.release)
			})
		})
	}
}
