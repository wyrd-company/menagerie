// ---
// relationships:
//   validates: workspace-moves
// ---

package store

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestMovesAreKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "menagerie.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	update := func(fn func(*Tx) error) {
		t.Helper()
		if err := s.Update(t.Context(), fn); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	var before string
	first := Move{ID: "one", Workspace: "alpha", Source: "site-a", Destination: "site-b", Step: MoveCheck, CreatedAt: at}
	second := Move{ID: "two", Workspace: "beta", Source: "site-a", Destination: "site-c", Step: MoveCheck, CreatedAt: at}
	for _, host := range []string{"site-a", "site-b", "site-c"} {
		if err := s.AddHost(t.Context(), host); err != nil {
			t.Fatal(err)
		}
	}
	update(func(tx *Tx) (err error) {
		if err := errors.Join(tx.AddWorkspace("alpha", "site-a"), tx.AddWorkspace("beta", "site-a")); err != nil {
			return err
		}
		before, err = tx.WorkspaceID("alpha")
		first.WorkspaceID = before
		return errors.Join(err, tx.AddMove(&first), tx.AddMove(&second))
	})
	if first.Number >= second.Number || first.Number == 0 {
		t.Errorf("the moves have the numbers %d and %d", first.Number, second.Number)
	}
	// A workspace has one that is unfinished, also for who does not look first.
	again := Move{ID: "three", Workspace: "alpha", Source: "site-a", Destination: "site-c", Step: MoveCheck, CreatedAt: at}
	if err := s.Update(t.Context(), func(tx *Tx) error { return tx.AddMove(&again) }); !errors.Is(err, ErrMoving) {
		t.Errorf("a second move: %v", err)
	}
	if err := s.Update(t.Context(), func(tx *Tx) error {
		_, err := tx.exec(`INSERT INTO moves (id, workspace, source, destination, step, state, created_at) VALUES ('three', 'alpha', 'site-a', 'site-c', 'check', '{}', '')`)
		return err
	}); err == nil {
		t.Error("the index takes a second move")
	}

	first.Step, first.Part, first.Volumes, first.Bytes, first.Running, first.HasCopy, first.BeganAt = MoveCopy, 1, []string{"data"}, 5, true, true, &at
	first.SourceJob, first.DestinationJob, first.Copying, first.Stopping, first.Starting, first.Losses = "a", "b", true, true, true, 2
	first.Failure = &MoveFailure{"kind", "why"}
	update(func(tx *Tx) error { return tx.SetMove(first) })
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	if moves, err := s.Moves(t.Context(), at.Add(time.Hour)); err != nil || !reflect.DeepEqual(moves, []Move{first, second}) {
		t.Errorf("the moves are\n%+v\nnot\n%+v, %v", moves, []Move{first, second}, err)
	}

	// The switch is of the workspace that the move began with.
	other := first
	other.WorkspaceID = "another"
	if err := s.Update(t.Context(), func(tx *Tx) error { return tx.SwitchMove(other) }); !errors.Is(err, ErrNotTheSame) {
		t.Errorf("another workspace switches: %v", err)
	}
	update(func(tx *Tx) error { return tx.SwitchMove(first) })
	update(func(tx *Tx) error {
		host, _ := tx.Host("alpha")
		id, err := tx.WorkspaceID("alpha")
		if host != "site-b" || id == before || len(id) != 32 {
			t.Errorf("it is on %s as %s", host, id)
		}
		return err
	})

	on := func(host string, want ...string) {
		t.Helper()
		update(func(tx *Tx) error {
			moves, err := tx.MovesOn(host)
			var ids []string
			for _, m := range moves {
				ids = append(ids, m.ID)
			}
			if !reflect.DeepEqual(ids, want) {
				t.Errorf("host %s has a part in %q, not %q", host, ids, want)
			}
			return err
		})
	}
	on("site-a", "one", "two")
	on("site-b", "one")
	// One that has ended keeps both hosts while the destination owes something: it would go with either.
	first.EndedAt, first.OwesUndo = &at, true
	update(func(tx *Tx) error { return tx.SetMove(first) })
	on("site-a", "one", "two")
	on("site-b", "one")
	update(func(tx *Tx) error {
		if _, moving, err := tx.UnfinishedMove("alpha"); err != nil || moving {
			t.Errorf("it is unfinished %t, %v", moving, err)
		}
		return tx.AddMove(&again)
	})
	if moves, err := s.Moves(t.Context(), at.Add(time.Hour)); err != nil || len(moves) != 3 {
		t.Errorf("the moves are %+v, %v", moves, err)
	}
	first.OwesUndo = false
	update(func(tx *Tx) error { return tx.SetMove(first) })
	if moves, err := s.Moves(t.Context(), at); err != nil || len(moves) != 3 {
		t.Errorf("the moves are %+v, %v", moves, err)
	}
	if moves, err := s.Moves(t.Context(), at.Add(time.Hour)); err != nil || len(moves) != 2 {
		t.Errorf("an old move is kept: %+v, %v", moves, err)
	}
	// A host that was renamed keeps its moves.
	update(func(tx *Tx) error {
		_, err := tx.exec(`UPDATE hosts SET name = 'renamed' WHERE name = 'site-c'`)
		return err
	})
	on("renamed", "two", "three")
}

func TestAlertsOfMovesStay(t *testing.T) {
	s := open(t)
	if err := s.AddHost(t.Context(), "site-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddHost(t.Context(), "site-b"); err != nil {
		t.Fatal(err)
	}
	m := Move{ID: "one", Workspace: "alpha", Source: "site-a", Destination: "site-b", Step: MoveCheck, CreatedAt: time.Now()}
	if err := errors.Join(s.Update(t.Context(), func(tx *Tx) error { return tx.AddMove(&m) }),
		s.RecordAlert(t.Context(), Alert{"site-a", "one", "job-failed"}, ""), s.RecordAlert(t.Context(), Alert{"site-a", "job", "job-failed"}, "process"),
		s.KeepJobs(t.Context(), "site-a", "", "another")); err != nil {
		t.Fatal(err)
	}
	if alerts, err := s.Alerts(t.Context()); err != nil || !reflect.DeepEqual(alerts, []Alert{{"site-a", "one", "job-failed"}}) {
		t.Errorf("the alerts are %+v, %v", alerts, err)
	}
}
