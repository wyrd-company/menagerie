// ---
// relationships:
//   implements: controller-and-agents
//   references: menagerie-data-loss
// ---

package firststart

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/backuprepos"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// RunController opens the controller's database for a process that has no agent. It reads and
// changes nothing of the agent's part, which a start with both roles finds as it was.
func RunController(ctx context.Context, o Options) (*store.Store, error) {
	switch stage, err := store.StageOf(o.Controller); {
	case err != nil:
		return nil, err
	case stage == store.NotDivided:
		return nil, fmt.Errorf("%s is the database of an earlier release, which also has what this host's workspaces hold, and nothing was changed: start this release once with workspace-root and the agent's other keys as before, which gives the agent a database of its own", o.Controller)
	}
	// A database that is made here is of a controller, which has nothing on its host to take over.
	// Without the mark a later start with both roles would import into what is other hosts' by then.
	decided, err := store.Open(o.Controller, backuprepos.ImportID)
	if err != nil {
		return nil, err
	}
	hosts, err := hostsIn(ctx, decided)
	if err != nil {
		return nil, errors.Join(err, decided.Close())
	}
	if i := slices.IndexFunc(hosts, func(h store.Host) bool { return h.Own }); i >= 0 {
		o.Logf("menagerie: this process has no agent any more: the host %s, which was its own, is away until it has an agent whose key a manager approves", hosts[i].Name)
	}
	return decided, nil
}

// RunAgent opens the agent's database for a process that is not the controller. An install that
// was its own controller until now also has what it registered to hand over, which is nil
// otherwise.
func RunAgent(ctx context.Context, o Options) (*agentstore.Store, *agent.HandOver, error) {
	stage, err := store.StageOf(o.Controller)
	if err != nil {
		return nil, nil, err
	}
	var held *agentstore.Store
	var offer *agent.HandOver
	if stage == store.Missing {
		held, err = o.agentAlone(ctx)
	} else {
		held, offer, err = o.handOver(ctx)
	}
	if err != nil || offer != nil {
		return held, offer, err
	}
	made, err := held.Offer(ctx)
	switch {
	case err != nil:
	case made.Open():
		err = o.lost()
	case made.Settled:
		// The process stopped right after its controller had answered.
		err = o.putAway(ctx, held)
	}
	if err != nil {
		return nil, nil, errors.Join(err, held.Close())
	}
	return held, nil, nil
}

// agentAlone opens the data of an agent beside no database of a controller.
func (o Options) agentAlone(ctx context.Context) (*agentstore.Store, error) {
	// A division that was stopped right before its end left the agent's part here.
	unfinished := o.Agent + ".new"
	whole, err := agentstore.Whole(unfinished)
	if err != nil {
		return nil, err
	}
	if whole {
		there, err := agentstore.Exists(o.Agent)
		if err != nil {
			return nil, err
		}
		if err := o.putInPlace(unfinished, there); err != nil {
			return nil, err
		}
	} else if err := remove(unfinished); err != nil {
		return nil, err
	}
	return OpenAgent(ctx, o, nil)
}

// hostsIn are the hosts that a controller's database has.
func hostsIn(ctx context.Context, decided *store.Store) (hosts []store.Host, err error) {
	err = decided.Update(ctx, func(tx *store.Tx) error { hosts, err = tx.AllEnrolled(); return err })
	return hosts, err
}

// nameWait is how long Docker Engine may take to name the host.
const nameWait = 5 * time.Second

// stillOwn refuses a start with both roles when the host of this process got an agent of its
// own since the process was the controller alone. That host has the workspaces, and the agent
// here would find all of them taken: it would neither commit nor back up any. The controller's
// data say which host that is, whatever it is called by now. A host that was never the own one can
// be this one too, which only its name says.
func (o Options) stillOwn(ctx context.Context) error {
	if stage, err := store.StageOf(o.Controller); err != nil || stage != store.IsDivided {
		return err
	}
	decided, err := store.Open(o.Controller)
	if err != nil {
		return err
	}
	hosts, err := hostsIn(ctx, decided)
	if closed := decided.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return err
	}
	hasAgent := func(name string) error {
		return fmt.Errorf("the host %s has an agent of its own, whose key a manager approved, and nothing was changed: start this process as the controller alone, without workspace-root and the agent's other keys, and the agent beside it", name)
	}
	if i := slices.IndexFunc(hosts, func(h store.Host) bool { return h.WasOwn }); i >= 0 {
		return hasAgent(hosts[i].Name)
	}
	if len(hosts) == 0 || slices.ContainsFunc(hosts, func(h store.Host) bool { return h.Own }) {
		return nil
	}
	name, err := agentstore.NameIn(o.Agent)
	if err != nil {
		return err
	}
	if name == "" {
		asked, stop := context.WithTimeout(ctx, nameWait)
		defer stop()
		if name, err = o.Runtime.HostName(asked); err != nil {
			return fmt.Errorf("this process has no agent yet, and Docker Engine does not say whether this host is one of the approved ones, so nothing was changed: %w", err)
		}
	}
	if slices.ContainsFunc(hosts, func(h store.Host) bool { return h.Name == name }) {
		return hasAgent(name)
	}
	return nil
}
