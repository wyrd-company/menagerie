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
	var volumes string
	var at int64
	found, err := t.row(`SELECT state, move_id, bytes, volumes, made_at FROM copies WHERE workspace = ?`, []any{name}, &c.State, &c.MoveID, &c.Bytes, &volumes, &at)
	if err != nil || !found {
		return nil, err
	}
	c.At = time.UnixMilli(at).UTC()
	return &c, failed(json.Unmarshal([]byte(volumes), &c.Volumes))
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

// Hold records that this host takes part in a move with a workspace, before it changes any of the
// containers. A step that is done again keeps what the one before it recorded. The move of another
// ID is refused.
func (s *Store) Hold(ctx context.Context, name string, m Move) error {
	return s.Update(ctx, func(t *Tx) error {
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

// Release ends this host's part in a move.
func (s *Store) Release(ctx context.Context, name, move string) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`DELETE FROM moves WHERE workspace = ? AND move_id = ?`, name, move)
		return err
	})
}

// Leave ends the source's part in a move that has gone to another host, in one step with having the
// folder be an old copy. It refuses while the host holds a container name or a key of it.
func (s *Store) Leave(ctx context.Context, name string, c Copy) error {
	return s.Update(ctx, func(t *Tx) error {
		if _, err := t.exec(`DELETE FROM moves WHERE workspace = ? AND move_id = ?`, name, c.MoveID); err != nil {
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
	if c.Volumes == nil {
		c.Volumes = []string{}
	}
	volumes, err := encode(c.Volumes)
	if err != nil {
		return err
	}
	_, err = t.exec(`INSERT INTO copies (workspace, state, move_id, bytes, volumes, made_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (workspace) DO UPDATE SET state = excluded.state, move_id = excluded.move_id, bytes = excluded.bytes, volumes = excluded.volumes, made_at = excluded.made_at`,
		name, c.State, c.MoveID, c.Bytes, volumes, time.Now().UnixMilli())
	return err
}

// ErrNotACopy means that a folder is there which no move made, so that no copy may replace it.
var ErrNotACopy = errors.New("this host has a folder of the workspace's name that is no copy of it")

// copying records that the folder of a name, which is there, is an incomplete copy from here on, in
// the root with the identity in. It is false when that is not the host's.
func (s *Store) copying(ctx context.Context, name, in string, c Copy, empty bool) (recorded bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		if recorded, err = t.hosts(in); err != nil || !recorded {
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
			c.Volumes = union(had.Volumes, c.Volumes)
		}
		if err := t.HasFolder(name); err != nil {
			return err
		}
		return t.setCopy(name, c)
	})
	return recorded && err == nil, err
}

func union(a, b []string) []string {
	out := append([]string{}, a...)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// MakeCopy has the folder of the workspace be an incomplete copy, and makes it when it is not there.
// A folder that is there and no copy is ErrNotACopy.
func (p *Place) MakeCopy(ctx context.Context, move string, bytes int64, volumes []string) error {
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
	recorded, err := p.data.copying(ctx, p.name, p.root.Identity(), Copy{MoveID: move, Copy: agentprotocol.Copy{State: agentprotocol.CopyIncomplete, Bytes: bytes, Volumes: volumes}}, len(entries) == 0)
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
		if _, err := t.exec(`DELETE FROM moves WHERE workspace = ? AND move_id = ?`, name, move); err != nil {
			return err
		}
		_, err := t.exec(`DELETE FROM workspaces WHERE name = ?`, name)
		return err
	})
}
