// ---
// relationships:
//   implements: controller-and-agents
//   references: [menagerie-data-loss, agent-protocol]
// ---

package firststart

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// handOver opens the data of an install that starts as an agent alone, with what it has to hand
// over to its new controller. It is nil for one whose controller has settled that already.
func (o Options) handOver(ctx context.Context) (held *agentstore.Store, offer *agent.HandOver, err error) {
	if err := o.ofThisHostAlone(ctx); err != nil {
		return nil, nil, err
	}
	decided, held, err := o.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		// It is closed before anybody gives it another name.
		if err = errors.Join(err, decided.Close()); err != nil {
			err = errors.Join(err, held.Close())
			held, offer = nil, nil
		}
	}()
	made, err := held.Offer(ctx)
	if err != nil {
		return held, nil, err
	}
	if made.Settled {
		return held, nil, nil
	}
	out, err := o.offer(ctx, decided, held, made.ID)
	if err != nil {
		return held, nil, err
	}
	if err := o.reach(stepOffered); err != nil {
		return held, nil, err
	}
	o.Logf("menagerie: this install had a controller of its own: %d workspaces, %d templates and %d backup repositories are handed over to the controller of this configuration once a manager approves this host; until then the workspaces are committed and backed up as before", len(out.Workspaces), len(out.Templates), len(out.BackupRepositories))
	return held, &agent.HandOver{Offer: out, Settled: func(ctx context.Context, taken agentprotocol.TakeOverResult) error {
		return o.settled(ctx, held, taken)
	}}, nil
}

// ofThisHostAlone refuses to make an agent of a process that is the controller of other hosts.
// It could hand over only what is on its own host, and what managers decided of the workspaces of
// the others would be lost.
func (o Options) ofThisHostAlone(ctx context.Context) error {
	if stage, err := store.StageOf(o.Controller); err != nil || stage != store.IsDivided {
		return err
	}
	decided, err := store.Open(o.Controller)
	if err != nil {
		return err
	}
	var others []string
	err = decided.Update(ctx, func(tx *store.Tx) error {
		others = nil
		hosts, err := tx.AllEnrolled()
		if err != nil {
			return err
		}
		for _, h := range hosts {
			if names, err := tx.WorkspacesOf(h.Name); err != nil {
				return err
			} else if !h.Own && len(names) > 0 {
				others = append(others, h.Name)
			}
		}
		return nil
	})
	if err = errors.Join(err, decided.Close()); err != nil || len(others) == 0 {
		return err
	}
	return fmt.Errorf("%s is the data of a controller with the workspaces of other hosts, %s, which an agent cannot hand over, and nothing was changed: start this process as their controller again, with oidc and without controller, or give this agent a data volume of its own", o.Controller, strings.Join(others, ", "))
}

// offer reads what the install hands over, and stores its ID with the assignments that this host
// works from until it is settled. An offer that a start before this one stored keeps both.
func (o Options) offer(ctx context.Context, decided *store.Store, held *agentstore.Store, id string) (out agentprotocol.TakeOver, err error) {
	var own string
	if err := decided.Update(ctx, func(tx *store.Tx) error {
		hosts, err := tx.AllEnrolled()
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(hosts, func(h store.Host) bool { return h.Own }); i >= 0 {
			own = hosts[i].Name
		}
		out, err = controller.Offer(tx, own)
		return err
	}); err != nil {
		return out, err
	}
	var assignments []agentprotocol.Assignment
	if err := held.Update(ctx, func(tx *agentstore.Tx) error {
		assignments = nil
		for i := range out.Workspaces {
			a := &out.Workspaces[i].Assignment
			named, err := tx.Named(a.Workspace)
			if err != nil {
				return err
			}
			*a = named.With(*a)
			// A create that made its folder, and of whose end nobody heard, made the workspace.
			if folder, err := tx.Folder(a.Workspace); err != nil {
				return err
			} else if folder.There && folder.ID == a.WorkspaceID {
				a.Role = agentprotocol.RoleActive
			}
			assignments = append(assignments, *a)
		}
		return nil
	}); err != nil {
		return out, err
	}
	if id != "" {
		out.OfferID = id
		return out, nil
	}
	out.OfferID = agentprotocol.NewID()
	return out, held.Offers(ctx, out.OfferID, assignments)
}

// settled stores that the controller has answered. From then on no start offers this again, and
// what is left is to put the database away, which the next start does when this one cannot.
func (o Options) settled(ctx context.Context, held *agentstore.Store, taken agentprotocol.TakeOverResult) error {
	if err := held.SettleOffer(ctx, taken.NameTaken); err != nil {
		return err
	}
	if err := o.reach(stepSettled); err != nil {
		return err
	}
	if err := o.putAway(ctx, held); err != nil {
		o.Logf("menagerie: the database of the earlier install stays at %s until the next start: %v", o.Controller, err)
	}
	return nil
}

// handedOver ends the name of the database that a controller has taken over.
const handedOver = ".taken-over"

// putAway gives the database that was handed over its last name, and then forgets the offer.
// When there is none any more, only that is left.
func (o Options) putAway(ctx context.Context, held *agentstore.Store) error {
	to, err := free(o.Controller + handedOver)
	if err != nil {
		return err
	}
	if _, err := os.Stat(o.Controller); err == nil {
		if err := move(o.Controller, to); err != nil {
			return err
		}
		o.Logf("menagerie: the database of the earlier install is kept as %s, for a return to an install of its own", to)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := o.reach(stepPutAway); err != nil {
		return err
	}
	if err := held.ForgetOffer(ctx); err != nil {
		return err
	}
	return o.reach(stepHandedOver)
}

// free is a path at which there is nothing: this one, or with the first number that has none.
func free(path string) (string, error) {
	to := path
	for n := 2; ; n++ {
		if _, err := os.Lstat(to); errors.Is(err, os.ErrNotExist) {
			return to, nil
		} else if err != nil {
			return "", err
		}
		to = fmt.Sprintf("%s-%d", path, n)
	}
}

// move gives a database another name. Its log goes first, so that it never stands beside another
// database of the name.
func move(from, to string) error {
	for _, of := range []string{"-shm", "-wal"} {
		if err := os.Rename(from+of, to+of); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return store.Settle(from, to)
}

// lost refuses a start whose offer nobody has settled and whose database is gone. The assignments
// here have only the names of what was registered, and the first ones of the controller would take
// the backup repository from every workspace.
func (o Options) lost() error {
	return fmt.Errorf("what managers had registered in this install is still to be handed over, and its database %s is gone; nothing was changed: put the file back from a backup, or copy %s.before-split there, which an upgrade from the earlier release left. When there is neither, move %s away: the workspaces and their containers stay, and the controller finds them without their backup repositories, templates and policy settings, which have to be registered and chosen again", o.Controller, o.Controller, o.Agent)
}
