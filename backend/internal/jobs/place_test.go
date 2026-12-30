package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// samplePlace is a job's place that goes when the test says so.
type samplePlace struct {
	gone      error
	elsewhere string
	did       []string
	closed    bool
}

func (p *samplePlace) Here() error {
	if p.closed {
		panic("the place is closed")
	}
	return p.gone
}
func (p *samplePlace) Own() string { return "/own/alpha" }
func (p *samplePlace) Named(text string) string {
	if p.closed {
		return text
	}
	return strings.ReplaceAll(text, "/own/", "/root/")
}
func (p *samplePlace) Rest()             { p.did = append(p.did, "rest") }
func (p *samplePlace) Elsewhere() string { return p.elsewhere }
func (p *samplePlace) Make(ctx context.Context, id string) error {
	p.did = append(p.did, fmt.Sprintf("make %s, ended %t", id, ctx.Err() != nil))
	return p.gone
}
func (p *samplePlace) Close() error { p.closed = true; return nil }

// A job that ends while its place is not there has failed for that, whatever its last step
// says, unless its final step has decided.
func TestWhatAJobComesToWithoutItsPlace(t *testing.T) {
	gone := &workspace.Unusable{Message: "the root went"}
	const kind = workspace.KindUnusable
	for name, c := range map[string]struct {
		elsewhere string
		runner    func(ctx context.Context, run *Run, p *samplePlace) error
		state     State
		want      Error
	}{
		"it stays": {runner: func(context.Context, *Run, *samplePlace) error { return nil }, state: Succeeded},
		"it goes before a step": {runner: func(_ context.Context, run *Run, p *samplePlace) error {
			p.gone = gone
			err := run.Phase("second")
			if run.job.Snapshot().Phase == "second" {
				t.Error("the step began")
			}
			return err
		}, state: Failed, want: Error{kind, "the root went"}},
		"it goes during the last step": {runner: func(_ context.Context, _ *Run, p *samplePlace) error {
			p.gone = gone
			return nil
		}, state: Failed, want: Error{kind, "the root went; the job had done its last step by then"}},
		"a step fails without it": {runner: func(_ context.Context, _ *Run, p *samplePlace) error {
			p.gone = gone
			return &Failure{Kind: "sample", Err: errors.New("no such file")}
		}, state: Failed, want: Error{kind, "the root went; the step that was running failed with: no such file"}},
		"something is in the other folder": {elsewhere: "the other folder has a folder alpha", runner: func(_ context.Context, run *Run, p *samplePlace) error {
			p.gone = gone
			return run.Here()
		}, state: Failed, want: Error{kind, "the root went; the other folder has a folder alpha"}},
		"only the workspace's folder goes": {runner: func(_ context.Context, _ *Run, p *samplePlace) error {
			p.gone = errors.New("the folder was removed")
			return &Failure{Kind: "sample", Err: errors.New("no such file")}
		}, state: Failed, want: Error{"sample", "no such file"}},
		"the final step decided": {runner: func(_ context.Context, run *Run, p *samplePlace) error {
			return run.Final(func() error { p.gone = gone; return nil })
		}, state: Succeeded},
		"an interview ends": {runner: func(_ context.Context, _ *Run, p *samplePlace) error {
			p.gone = gone
			return ErrEnded
		}, state: Ended},
		"it panics": {runner: func(_ context.Context, _ *Run, p *samplePlace) error { panic("sample") },
			state: Failed, want: Error{"internal-error", "operation panicked: sample"}},
		"an error names its own path": {runner: func(context.Context, *Run, *samplePlace) error {
			return &Failure{Kind: "sample", Err: errors.New("open /own/alpha/file: refused")}
		}, state: Failed, want: Error{"sample", "open /root/alpha/file: refused"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := &samplePlace{elsewhere: c.elsewhere}
			m := NewManager(context.Background(), Options{Place: func(_ context.Context, name, operation string) (Place, error) {
				if name != "alpha" || operation != "start" {
					t.Errorf("a place for %s of %s", operation, name)
				}
				return p, nil
			}})
			job, err := m.Start("alpha", "start", func(ctx context.Context, run *Run) error { return c.runner(ctx, run, p) })
			if err != nil {
				t.Fatal(err)
			}
			snap := waitEnded(t, job)
			var got Error
			if snap.Error != nil {
				got = *snap.Error
			}
			if snap.State != c.state || got != c.want {
				t.Errorf("the job is %s with %+v, want %s with %+v", snap.State, got, c.state, c.want)
			}
			m.Wait()
			if !p.closed {
				t.Error("the place was not closed")
			}
		})
	}
}

// Without a place no job runs.
func TestAJobWithoutAPlaceDoesNotRun(t *testing.T) {
	m := NewManager(context.Background(), Options{Place: func(context.Context, string, string) (Place, error) {
		return nil, fmt.Errorf("open: %w", &workspace.Unusable{Message: "the root is not the host's"})
	}})
	job, err := m.Start("alpha", "start", func(context.Context, *Run) error {
		t.Error("the job ran")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if snap := waitEnded(t, job); snap.State != Failed || snap.Error.Kind != workspace.KindUnusable {
		t.Errorf("the job is %s with %+v", snap.State, snap.Error)
	}
	m.Wait()
}

// What a job does in its place goes to the folder that it began in, by a path that nobody
// else can read. The console has the usual one, also in a line that never ended.
func TestAJobWorksInItsPlace(t *testing.T) {
	p := &samplePlace{}
	m := NewManager(context.Background(), Options{Place: func(context.Context, string, string) (Place, error) { return p, nil }})
	ctx, cancel := context.WithCancel(context.Background())
	job, err := m.Start("alpha", "create", func(_ context.Context, run *Run) error {
		if own := run.Own("/root/alpha"); own != "/own/alpha" {
			t.Errorf("its own path is %s", own)
		}
		if err := run.SetState(WaitingForAnswers); err != nil {
			return err
		}
		if err := run.SetState(Running); err != nil {
			return err
		}
		cancel()
		if err := run.Make(ctx, "id-alpha"); err != nil {
			return err
		}
		fmt.Fprint(run.Log(""), "wrote /own/alpha/one\nand /own/alpha/two")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitEnded(t, job)
	m.Wait()
	if got := strings.Join(p.did, "; "); got != "rest; make id-alpha, ended false" {
		t.Errorf("the place was asked for %s", got)
	}
	var lines []string
	events, _, _ := job.EventsAfter(0)
	for _, e := range events {
		if e.Type == EventLog {
			lines = append(lines, eventText(t, e))
		}
	}
	if got := strings.Join(lines, "; "); got != "wrote /root/alpha/one; and /root/alpha/two" {
		t.Errorf("console %s", got)
	}
}

func (p *samplePlace) MakeCopy(context.Context, string, int64, map[string]string) error { return nil }
