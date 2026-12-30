// ---
// relationships:
//   implements: workspace-moves
//   references: moved-workspace-runs-on-two-hosts
// ---

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// The steps of a move.
const (
	MoveCheck   = "check"
	MoveBuild   = "build"
	MoveStop    = "stop"
	MoveCopy    = "copy"
	MoveStart   = "start"
	MoveSwitch  = "switch"
	MoveRelease = "release"
	MoveUndo    = "undo"
)

// Move is the move of a workspace from one host to another.
type Move struct {
	// Number is its place among the moves in the order in which they were asked for.
	Number int64
	// ID is that of its job.
	ID, Workspace       string
	Source, Destination string
	// Step is where it is.
	Step string
	MoveState
	// OwesUndo says that a manager had the undo go on without the destination, which has still
	// to do its part.
	OwesUndo  bool
	CreatedAt time.Time
	// EndedAt is nil while it is unfinished.
	EndedAt *time.Time
}

// MoveState is what the controller has to know to go on with a move.
type MoveState struct {
	// WorkspaceID is the workspace as it was when the move was asked for.
	WorkspaceID string `json:"workspaceId"`
	// Volumes are those to copy, Bytes the size of all that is copied, and Running whether the
	// workspace ran, all by the plan.
	Volumes []string `json:"volumes"`
	Bytes   int64    `json:"bytes"`
	Running bool     `json:"running"`
	// HasCopy says that the destination had some of it before the move.
	HasCopy bool `json:"hasCopy"`
	// BeganAt is when its turn came, nil before.
	BeganAt *time.Time `json:"beganAt,omitempty"`
	// Part is which part of the step is next: a side of build, or what copy copies, of which 0
	// is the folder and each other one a volume.
	Part int `json:"part"`
	// SourceJob and DestinationJob are the jobs that were to be sent for this part, "" for
	// none, and SourceDone and DestinationDone say that the side has nothing left to do in the
	// step.
	SourceJob       string `json:"sourceJob,omitempty"`
	DestinationJob  string `json:"destinationJob,omitempty"`
	SourceDone      bool   `json:"sourceDone,omitempty"`
	DestinationDone bool   `json:"destinationDone,omitempty"`
	// Copying says that the part of copy was to be sent before, so that the destination can
	// have some of it.
	Copying bool `json:"copying,omitempty"`
	// Stopping and Starting say that move-stop and move-start were to be sent. Each is stored
	// before the command is, and stays: an undo is asked of a side that may have begun.
	Stopping bool `json:"stopping,omitempty"`
	Starting bool `json:"starting,omitempty"`
	// Losses is how often a job was lost.
	Losses int `json:"losses,omitempty"`
	// Failure is why it is undone, or was, unless Cancelled says that a manager wanted that.
	Failure   *MoveFailure `json:"failure,omitempty"`
	Cancelled bool         `json:"cancelled,omitempty"`
}

// MoveFailure is what a move fails with.
type MoveFailure struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// Switched says that the destination is recorded as the workspace's host.
func (m Move) Switched() bool { return m.Step == MoveRelease }

// Has says that a host takes part in the move.
func (m Move) Has(host string) bool { return m.Source == host || m.Destination == host }

// ErrMoving means that the workspace has an unfinished move.
var ErrMoving = errors.New("the workspace is being moved")

// ErrNotTheSame means that the workspace is not the one, or not on the host, that its move began
// with.
var ErrNotTheSame = errors.New("the workspace is not the one that the move began with any more")

const moveColumns = `number, id, workspace, source, destination, step, state, owes_undo, created_at, ended_at`

// AddMove records a move that was asked for, and gives it its number.
func (t *Tx) AddMove(m *Move) error {
	if other, moving, err := t.UnfinishedMove(m.Workspace); err != nil {
		return err
	} else if moving {
		return fmt.Errorf("%w: move %s", ErrMoving, other.ID)
	}
	state, err := json.Marshal(m.MoveState)
	if err != nil {
		return err
	}
	result, err := t.exec(`INSERT INTO moves (id, workspace, source, destination, step, state, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Workspace, m.Source, m.Destination, m.Step, string(state), m.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	m.Number, err = result.LastInsertId()
	return err
}

// SetMove records how far a move is.
func (t *Tx) SetMove(m Move) error {
	state, err := json.Marshal(m.MoveState)
	if err != nil {
		return err
	}
	var ended any
	if m.EndedAt != nil {
		ended = m.EndedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err = t.exec(`UPDATE moves SET step = ?, state = ?, owes_undo = ?, ended_at = ? WHERE id = ?`, m.Step, string(state), m.OwesUndo, ended, m.ID)
	return err
}

// UnfinishedMove is the move that a workspace has, and false for none.
func (t *Tx) UnfinishedMove(workspace string) (Move, bool, error) {
	moves, err := t.moves(`workspace = ? AND ended_at IS NULL`, workspace)
	if err != nil || len(moves) == 0 {
		return Move{}, false, err
	}
	return moves[0], true, nil
}

// MovesOn are the moves that a host still has a part in, and those of which a destination still owes
// an undo, whichever side the host was: the move, and what is owed with it, goes with either host.
func (t *Tx) MovesOn(host string) ([]Move, error) {
	return t.moves(`(source = ?1 OR destination = ?1) AND (ended_at IS NULL OR owes_undo = 1)`, host)
}

// SwitchMove gives a workspace to the destination of its move, with a new ID: what the source
// still has of the old one is never the workspace again. It is ErrNotTheSame when there is no
// such workspace on the source.
func (t *Tx) SwitchMove(m Move) error {
	result, err := t.exec(`UPDATE workspaces SET host = ?, id = lower(hex(randomblob(16))) WHERE name = ? AND id = ? AND host = ?`, m.Destination, m.Workspace, m.WorkspaceID, m.Source)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("Menagerie's data: %w", err)
	} else if n != 1 {
		return ErrNotTheSame
	}
	return nil
}

// Moves are the moves in the data, in their order. Those that have nothing left to do and ended
// before since are removed first.
func (s *Store) Moves(ctx context.Context, since time.Time) (moves []Move, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		all, err := t.moves(`1`)
		if err != nil {
			return err
		}
		moves = nil
		for _, m := range all {
			if m.EndedAt == nil || m.OwesUndo || !m.EndedAt.Before(since) {
				moves = append(moves, m)
			} else if _, err := t.exec(`DELETE FROM moves WHERE id = ?`, m.ID); err != nil {
				return err
			}
		}
		return nil
	})
	return moves, err
}

func (t *Tx) moves(which string, args ...any) (out []Move, err error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT `+moveColumns+` FROM moves WHERE `+which+` ORDER BY number`, args...)
	if err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var m Move
		var state, created string
		var ended sql.NullString
		if err := rows.Scan(&m.Number, &m.ID, &m.Workspace, &m.Source, &m.Destination, &m.Step, &state, &m.OwesUndo, &created, &ended); err != nil {
			return nil, fmt.Errorf("Menagerie's data: %w", err)
		}
		if err := json.Unmarshal([]byte(state), &m.MoveState); err != nil {
			return nil, fmt.Errorf("Menagerie's data: move %s: %w", m.ID, err)
		}
		if m.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return nil, fmt.Errorf("Menagerie's data: move %s: %w", m.ID, err)
		}
		if ended.Valid {
			at, err := time.Parse(time.RFC3339Nano, ended.String)
			if err != nil {
				return nil, fmt.Errorf("Menagerie's data: move %s: %w", m.ID, err)
			}
			m.EndedAt = &at
		}
		out = append(out, m)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	return out, nil
}
