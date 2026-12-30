// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
// ---

package agentstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
)

// Offer is what an install that became an agent hands over to its controller. ID is "" when
// there is none, or none any more, and Settled says that the controller has answered it.
type Offer struct {
	ID      string
	Settled bool
}

// Open says that the controller has not settled it.
func (o Offer) Open() bool { return o.ID != "" && !o.Settled }

// Offer is the one of this host.
func (s *Store) Offer(ctx context.Context) (o Offer, err error) {
	err = s.Update(ctx, func(t *Tx) error { o, err = t.offer(); return err })
	return o, err
}

func (t *Tx) offer() (o Offer, err error) {
	_, err = t.row(`SELECT coalesce(offer, ''), offer_settled FROM host`, nil, &o.ID, &o.Settled)
	return o, err
}

// Offers stores a new offer before its controller hears of it, and in the same transaction the
// assignments that the host made of what it offers, and works from until the controller has
// settled it. Whoever finds the offer there leaves the assignments alone: the controller can have
// settled it since and sent its own, which lack each workspace whose name another host has.
func (s *Store) Offers(ctx context.Context, id string, assignments []agentprotocol.Assignment) error {
	return s.Update(ctx, func(t *Tx) error {
		revision, err := t.revision()
		if err != nil {
			return err
		}
		if _, _, err := t.assign(revision+1, assignments, ""); err != nil {
			return err
		}
		_, err = t.exec(`UPDATE host SET offer = ?, offer_settled = 0`, id)
		return err
	})
}

// SettleOffer stores that the controller has answered the offer. The workspaces whose names it
// left to those of other hosts have no assignment from then on, so nothing here commits them or
// backs them up, also before the controller's first assignments are there.
func (s *Store) SettleOffer(ctx context.Context, nameTaken []string) error {
	return s.Update(ctx, func(t *Tx) error {
		for _, name := range nameTaken {
			if _, err := t.exec(`DELETE FROM assignments WHERE workspace = ?`, name); err != nil {
				return err
			}
		}
		_, err := t.exec(`UPDATE host SET offer_settled = 1 WHERE offer IS NOT NULL`)
		return err
	})
}

// ForgetOffer ends an offer whose database has gone to its last place, or one of an install that
// is its own controller again.
func (s *Store) ForgetOffer(ctx context.Context) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`UPDATE host SET offer = NULL, offer_settled = 0`)
		return err
	})
}

// ErrNoCopy means that a folder is not one that remove-copy may remove: it is a workspace of this
// host, or this host does not know that it is none.
var ErrNoCopy = errors.New("this host does not know the folder as one whose name another host's workspace has")

// ErrReplacedCopy means that a folder has come in the place of one whose removal had begun.
var ErrReplacedCopy = errors.New("is another one than the one whose removal had begun")

// RemovesCopy decides that the folder of a name goes, whose workspace is another host's, the one
// with this ID. In the same transaction it stores that this folder is being removed, by its
// identity, so an assignment that comes later finds that decided. It is ErrNoCopy when an
// assignment here has the name, when the offer that has the assignments is open, when the folder
// is that very workspace, and when it is not there.
//
// It is ErrReplacedCopy when another folder of the name had begun to go and never went. Who asks
// again means that one, as far as this host knows, so the one that is there now stays. That the
// other had begun is forgotten with the refusal, so the next request is of this one.
func (s *Store) RemovesCopy(ctx context.Context, name, id, folder string) error {
	replaced := false
	if err := s.Update(ctx, func(t *Tx) error {
		if err := t.isCopy(name, id); err != nil {
			return err
		}
		var began string
		if _, err := t.row(`SELECT coalesce(removing, '') FROM workspaces WHERE name = ?`, []any{name}, &began); err != nil {
			return err
		}
		if replaced = began != "" && began != folder; replaced {
			return t.SetRemoving(name, "")
		}
		return t.SetRemoving(name, folder)
	}); err != nil {
		return err
	}
	if replaced {
		return fmt.Errorf("the folder %s %w; the same request again removes this one", name, ErrReplacedCopy)
	}
	return nil
}

// IsCopy is the check of RemovesCopy alone.
func (s *Store) IsCopy(ctx context.Context, name, id string) error {
	return s.Update(ctx, func(t *Tx) error { return t.isCopy(name, id) })
}

func (t *Tx) isCopy(name, id string) error {
	offer, err := t.offer()
	if err != nil {
		return err
	}
	assigned, _, err := t.assigned(name)
	if err != nil {
		return err
	}
	folder, err := t.Folder(name)
	if err != nil {
		return err
	}
	c, err := t.Copy(name)
	if err != nil {
		return err
	}
	m, err := t.Move(name)
	if err != nil {
		return err
	}
	switch {
	case m != nil:
		return fmt.Errorf("%w: %s is being moved", ErrNoCopy, name)
	case offer.Open():
		return fmt.Errorf("%w: what this host registered is not taken over yet", ErrNoCopy)
	case assigned != "":
		return fmt.Errorf("%w: %s is a workspace of this host", ErrNoCopy, name)
	case !folder.There:
		return fmt.Errorf("%w: there is no folder %s", ErrNoCopy, name)
	case c != nil:
	case id == "" || folder.ID == id:
		return fmt.Errorf("%w: the folder %s is the workspace that has the name", ErrNoCopy, name)
	}
	return nil
}
