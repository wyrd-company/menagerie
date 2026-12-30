// ---
// relationships:
//   implements: [workspace-moves, controller-and-agents]
//   references: moved-workspace-runs-on-two-hosts
// ---

package agentstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Move is what this host has of a move that it takes part in, for one workspace.
type Move struct {
	ID   string
	Side string
	// Containers are those whose restart policy the move changed, as they were, in the form of
	// whoever recorded them.
	Containers json.RawMessage
}

// ErrMoving means that a workspace takes nothing but the steps of its move: the source holds it, or
// the destination has a copy that is no workspace yet.
var ErrMoving = errors.New("the workspace is being moved to another host")

// Copy is a folder that a move left here or is making, which is no workspace.
type Copy struct {
	agentprotocol.Copy
	// MoveID is the move that made it last.
	MoveID string
	// Made is when Docker made each of its volumes. Another volume of the name, which somebody made
	// since, is none of the copy.
	Made map[string]string
	// Whole are the parts that the move has copied to the end: "" for the folder, and the volumes.
	Whole []string
}

// Move is what this host has of a move of a workspace, nil for none.
func (t *Tx) Move(name string) (*Move, error) {
	var m Move
	var containers string
	found, err := t.row(`SELECT move_id, side, containers FROM moves WHERE workspace = ?`, []any{name}, &m.ID, &m.Side, &containers)
	if err != nil || !found {
		return nil, err
	}
	m.Containers = json.RawMessage(containers)
	return &m, nil
}

// Move is what this host has of a move of a workspace, nil for none.
func (s *Store) Move(ctx context.Context, name string) (m *Move, err error) {
	err = s.Update(ctx, func(t *Tx) error { m, err = t.Move(name); return err })
	return m, err
}

// Copy is the copy that a workspace's folder is, nil for none.
func (t *Tx) Copy(name string) (*Copy, error) {
	var c Copy
	var volumes, whole string
	var at int64
	found, err := t.row(`SELECT state, move_id, bytes, volumes, whole, made_at FROM copies WHERE workspace = ?`, []any{name}, &c.State, &c.MoveID, &c.Bytes, &volumes, &whole, &at)
	if err != nil || !found {
		return nil, err
	}
	c.At = time.UnixMilli(at).UTC()
	if err := errors.Join(json.Unmarshal([]byte(volumes), &c.Made), json.Unmarshal([]byte(whole), &c.Whole)); err != nil {
		return nil, failed(err)
	}
	c.Volumes = slices.Sorted(maps.Keys(c.Made))
	return &c, nil
}

// Copy is the copy that a workspace's folder is, nil for none.
func (s *Store) Copy(ctx context.Context, name string) (c *Copy, err error) {
	err = s.Update(ctx, func(t *Tx) error { c, err = t.Copy(name); return err })
	return c, err
}

// Moving is ErrMoving for a workspace that takes nothing but the steps of its move.
func (s *Store) Moving(ctx context.Context, name string) error {
	return s.Update(ctx, func(t *Tx) error {
		moving, err := t.Moving(name)
		if err == nil && moving {
			err = ErrMoving
		}
		return err
	})
}

// Moving says that a workspace takes nothing but the steps of its move.
func (t *Tx) Moving(name string) (bool, error) {
	m, err := t.Move(name)
	if err != nil {
		return false, err
	}
	c, err := t.Copy(name)
	return m != nil && m.Side == agentprotocol.SideSource || c != nil, err
}

// ErrMoveEnded means that this host's part in a move has ended, so a step of it that comes late does
// nothing.
var ErrMoveEnded = errors.New("the move has ended on this host")

// How this host's part in a move ended.
const (
	// MoveSettled is of the destination, whose the workspace is.
	MoveSettled = "settled"
	// MoveLeft is of the source, which has let go of it.
	MoveLeft = "left"
	// MoveUndone is of a host on which nothing of the move is left but a copy.
	MoveUndone = "undone"
)

// howEnded is how a move ended here, "" for one that has not.
func (t *Tx) howEnded(id string) (how string, err error) {
	_, err = t.row(`SELECT how FROM ended_moves WHERE id = ?`, []any{id}, &how)
	return how, err
}

func (t *Tx) moveEnded(id string) error {
	how, err := t.howEnded(id)
	if err == nil && how != "" {
		err = ErrMoveEnded
	}
	return err
}

// HowMoveEnded is how a move ended here, "" for one that has not.
func (s *Store) HowMoveEnded(ctx context.Context, id string) (how string, err error) {
	err = s.Update(ctx, func(t *Tx) error { how, err = t.howEnded(id); return err })
	return how, err
}

// endMove ends this host's part in a move for good. How it ended first stays.
func (t *Tx) endMove(name, id, how string) error {
	if _, err := t.exec(`INSERT INTO ended_moves (id, how) VALUES (?, ?) ON CONFLICT DO NOTHING`, id, how); err != nil {
		return err
	}
	_, err := t.exec(`DELETE FROM moves WHERE workspace = ? AND move_id = ?`, name, id)
	return err
}

// MoveEnded is ErrMoveEnded for a move whose part here has ended.
func (s *Store) MoveEnded(ctx context.Context, id string) error {
	return s.Update(ctx, func(t *Tx) error { return t.moveEnded(id) })
}

// Hold records that this host takes part in a move with a workspace, before it changes any of the
// containers. A step that is done again keeps what the one before it recorded. The move of another
// ID is refused.
func (s *Store) Hold(ctx context.Context, name string, m Move) error {
	return s.Update(ctx, func(t *Tx) error {
		if err := t.moveEnded(m.ID); err != nil {
			return err
		}
		if had, err := t.Move(name); err != nil {
			return err
		} else if had != nil && had.ID != m.ID {
			return fmt.Errorf("%w: this host has it in another move, %s", ErrMoving, had.ID)
		}
		_, err := t.exec(`INSERT INTO moves (workspace, move_id, side, containers) VALUES (?, ?, ?, ?) ON CONFLICT (workspace) DO NOTHING`,
			name, m.ID, m.Side, string(m.Containers))
		return err
	})
}

// Containers records what a move changes of a workspace's containers, in place of what it did before.
func (s *Store) Containers(ctx context.Context, name, move string, containers json.RawMessage) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`UPDATE moves SET containers = ? WHERE workspace = ? AND move_id = ?`, string(containers), name, move)
		return err
	})
}

// Release ends this host's part in a move, which leaves it the workspace.
func (s *Store) Release(ctx context.Context, name, move, how string) error {
	return s.Update(ctx, func(t *Tx) error { return t.endMove(name, move, how) })
}

// Leave ends the source's part in a move that has gone to another host, in one step with having the
// folder be an old copy. It refuses while the host holds a container name or a key of it.
func (s *Store) Leave(ctx context.Context, name string, c Copy) error {
	return s.Update(ctx, func(t *Tx) error {
		if err := t.endMove(name, c.MoveID, MoveLeft); err != nil {
			return err
		}
		if _, err := t.exec(`DELETE FROM workspaces WHERE name = ?`, name); err != nil {
			return err
		}
		folder, err := t.Folder(name)
		if err != nil || !folder.There {
			return err
		}
		return t.setCopy(name, c)
	})
}

func (t *Tx) setCopy(name string, c Copy) error {
	if c.Made == nil {
		c.Made = map[string]string{}
	}
	volumes, err := encode(c.Made)
	if err != nil {
		return err
	}
	if c.Whole == nil {
		c.Whole = []string{}
	}
	whole, err := encode(c.Whole)
	if err != nil {
		return err
	}
	_, err = t.exec(`INSERT INTO copies (workspace, state, move_id, bytes, volumes, whole, made_at) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (workspace) DO UPDATE SET state = excluded.state, move_id = excluded.move_id, bytes = excluded.bytes, volumes = excluded.volumes, whole = excluded.whole, made_at = excluded.made_at`,
		name, c.State, c.MoveID, c.Bytes, volumes, whole, time.Now().UnixMilli())
	return err
}

// ErrNotACopy means that a folder is there which no move made, so that no copy may replace it.
var ErrNotACopy = errors.New("this host has a folder of the workspace's name that is no copy of it")

// copying records that the folder of a name, which is there, is an incomplete copy from here on, in
// the root with the identity in. It is false when that is not the host's.
//
// part is what is to be copied now, which is not whole from here on.
func (s *Store) copying(ctx context.Context, name, in, part string, c Copy, empty bool) (recorded bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		if recorded, err = t.hosts(in); err != nil || !recorded {
			return err
		}
		if err := t.moveEnded(c.MoveID); err != nil {
			return err
		}
		had, err := t.Copy(name)
		if err != nil {
			return err
		}
		assigned, _, err := t.assigned(name)
		if err != nil {
			return err
		}
		if assigned != "" || had == nil && !empty {
			return ErrNotACopy
		}
		if had != nil {
			// The volumes of an earlier copy are still its own, whether this move copies them or not.
			made := maps.Clone(had.Made)
			maps.Copy(made, c.Made)
			c.Made = made
			if had.MoveID == c.MoveID {
				c.Whole = slices.DeleteFunc(had.Whole, func(p string) bool { return p == part })
			}
		}
		if err := t.HasFolder(name); err != nil {
			return err
		}
		return t.setCopy(name, c)
	})
	return recorded && err == nil, err
}

// Copied records that a move has copied a part of its copy to the end: "" for the folder, or a volume.
func (s *Store) Copied(ctx context.Context, name, move, part string) error {
	return s.Update(ctx, func(t *Tx) error {
		c, err := t.Copy(name)
		if err != nil {
			return err
		}
		if c == nil || c.MoveID != move {
			return ErrNotACopy
		}
		c.Whole = append(slices.DeleteFunc(c.Whole, func(p string) bool { return p == part }), part)
		return t.setCopy(name, *c)
	})
}

// MakeCopy has the folder of the workspace be an incomplete copy, and makes it when it is not there.
// A folder that is there and no copy is ErrNotACopy. volumes has the one that is to be copied
// now, with when Docker made it, and is empty for the folder.
func (p *Place) MakeCopy(ctx context.Context, move string, bytes int64, volumes map[string]string) error {
	part := ""
	for name := range volumes {
		part = name
	}
	if err := p.Here(); err != nil {
		return err
	}
	made := p.folder == ""
	if made {
		folder, err := p.root.Make(p.name)
		if err != nil {
			return err
		}
		p.folder = folder
	}
	// One that is empty can be of a process that made it and stopped before it recorded that.
	entries, err := os.ReadDir(p.Own())
	if err != nil {
		return err
	}
	recorded, err := p.data.copying(ctx, p.name, p.root.Identity(), part, Copy{MoveID: move, Made: volumes, Copy: agentprotocol.Copy{State: agentprotocol.CopyIncomplete, Bytes: bytes}}, len(entries) == 0)
	if err == nil && !recorded {
		err = &workspace.Unusable{Message: "the workspace root was replaced by another folder meanwhile"}
	}
	if err != nil && made {
		// Nobody knows of it, and nothing is in it.
		p.folder = ""
		return errors.Join(err, p.root.Unmake(p.name))
	}
	return err
}

// become has a copy be the workspace that an assignment gives the name, and says whether it was one.
func (t *Tx) become(name string) (bool, error) {
	c, err := t.Copy(name)
	if err != nil || c == nil {
		return false, err
	}
	_, err = t.exec(`DELETE FROM copies WHERE workspace = ?`, name)
	return true, err
}

// IsAssigned says that the stored assignments have a workspace of this name.
func (t *Tx) IsAssigned(name string) (bool, error) {
	id, _, err := t.assigned(name)
	return id != "", err
}

// Abandon ends the destination's part in a move that is undone, with what its jobs named for the
// workspace. The copy stays. It refuses while the host holds a container name or a key of it.
func (s *Store) Abandon(ctx context.Context, name, move string) error {
	return s.Update(ctx, func(t *Tx) error {
		if err := t.endMove(name, move, MoveUndone); err != nil {
			return err
		}
		_, err := t.exec(`DELETE FROM workspaces WHERE name = ?`, name)
		return err
	})
}
