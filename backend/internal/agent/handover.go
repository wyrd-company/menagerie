// ---
// relationships:
//   implements: [controller-and-agents, agent-protocol]
// ---

package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
)

// HandOver is what an install that became an agent has to hand over to its controller.
type HandOver struct {
	// Offer is what managers had registered there, with the ID that the data have stored.
	Offer agentprotocol.TakeOver
	// Settled stores what the controller answered, so that no later process offers it again.
	Settled func(ctx context.Context, taken agentprotocol.TakeOverResult) error
}

// KindNameTaken is the error kind of a job that was stopped because another host has the name of
// its workspace.
const KindNameTaken = "name-taken"

// offerAgain is how long the agent waits before it repeats an offer that the controller could
// not answer.
const offerAgain = 10 * time.Second

// offers is the ID of the offer that is not settled, nil for none.
func (a *Agent) offers() *string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.handOver == nil {
		return nil
	}
	return &a.handOver.Offer.OfferID
}

// handsOver makes the offer in a session until the controller has answered, and says whether it
// has. The answer can take as long as a manager does. Until it is stored this host works from its
// own assignments, and after that from the controller's.
func (a *Agent) handsOver(ctx context.Context, s *agentsession.Session) bool {
	a.mu.Lock()
	offer := a.handOver
	a.mu.Unlock()
	a.opts.Logf("menagerie: offered the controller what this install had registered; its commits and backups go on as before until that is taken over")
	var taken agentprotocol.TakeOverResult
	said := ""
	for {
		var err error
		if taken, err = agentsession.Call(ctx, s, offer.Offer); err == nil {
			break
		}
		if ctx.Err() != nil || errors.Is(err, agentsession.ErrEnded) {
			return false
		}
		if text := err.Error(); text != said {
			a.opts.Logf("menagerie: the controller did not take over what this install had registered, which is offered again: %v", err)
			said = text
		}
		select {
		case <-time.After(offerAgain):
		case <-ctx.Done():
			return false
		}
	}
	a.opts.Logf("menagerie: the controller has taken over what this install had registered, with the workspaces: %s", orNone(taken.Workspaces))
	for _, k := range taken.Kept {
		a.opts.Logf("menagerie: the controller kept what it had of %s: %s", k.Name, k.Message)
	}
	// It is stored also when the session has ended. When that fails for as long as the session
	// lasts, the next one gets the same answer.
	if !a.settled {
		if err := retry.Until(ctx, a.logged("storing that this install was taken over"), func(ctx context.Context) error {
			return offer.Settled(context.WithoutCancel(ctx), taken)
		}); err != nil {
			return false
		}
		a.settled = true
		// A job that begins from here on finds no assignment of such a name. A commit that had found
		// it may be about to push, over the branch that is the other workspace's now, so it ends
		// first. Any other job of the name is the controller's, which knows whose it is.
		for _, name := range taken.NameTaken {
			if ended := a.opts.Jobs.Stop(name, agentprotocol.OperationCommit, jobs.Error{Kind: KindNameTaken, Message: fmt.Sprintf("the job was stopped, because a workspace on another host has the name %s and its backup branch; the folder here stays as it is, and is not backed up any more", name)}); ended != nil {
				a.stopping = append(a.stopping, ended)
			}
		}
	}
	// A session that ends does not wait for it. The next one makes the offer again, hears the same
	// answer, and waits in its place.
	for _, ended := range a.stopping {
		select {
		case <-ended:
		case <-ctx.Done():
			return false
		}
	}
	for _, name := range taken.NameTaken {
		a.opts.Logf("menagerie: %s is not committed or backed up here any more, because a workspace on another host has the name; its folder and its container stay as they are", name)
	}
	a.mu.Lock()
	a.handOver = nil
	a.mu.Unlock()
	return true
}

func orNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}
