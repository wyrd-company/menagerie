package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

// handover is an install that hands over the workspaces alpha and beta. The controller of the rig
// answers its offers when the test says.
type handover struct {
	*rig
	id string
	// offers has each offer as it comes, and answers what the controller says to each.
	offers  chan agentprotocol.TakeOver
	answers chan func() (agentprotocol.Result, error)
	// settled are the answers that were stored, and unstored is why none can be.
	settled  []agentprotocol.TakeOverResult
	unstored error
}

func handsOver(t *testing.T, operations func(*rig) agent.Operations, test func(h *handover)) {
	t.Helper()
	h := &handover{id: strings.Repeat("d", 32)}
	inBubble(t, operations, func(*rig) { test(h) }, func(r *rig) {
		h.rig, h.offers, h.answers = r, make(chan agentprotocol.TakeOver, 8), make(chan func() (agentprotocol.Result, error))
		r.makes("alpha", "beta", "stray")
		r.ok(r.data.Update(r.Context(), func(tx *agentstore.Tx) error { return tx.HasFolders([]string{"alpha", "beta"}, "") }),
			r.data.Offers(r.Context(), h.id, []agentprotocol.Assignment{assignment("alpha"), assignment("beta")}))
		r.revision = 1
		r.handOver = &agent.HandOver{Offer: agentprotocol.TakeOver{OfferID: h.id, PolicySettings: json.RawMessage(`{}`)}, Settled: func(ctx context.Context, taken agentprotocol.TakeOverResult) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.unstored != nil {
				return h.unstored
			}
			h.settled = append(h.settled, taken)
			return r.data.SettleOffer(ctx, taken.NameTaken)
		}}
		r.answer = func(ctx context.Context, _ *agentsession.Session, p agentprotocol.Params) (agentprotocol.Result, error) {
			offer, ok := p.(agentprotocol.TakeOver)
			if !ok {
				return nil, errors.New("not asked in this test")
			}
			h.offers <- offer
			select {
			case answer := <-h.answers:
				return answer()
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	})
}

// offered checks how many offers have come since it was last called, each the same.
func (h *handover) offered(n int) {
	h.Helper()
	synctest.Wait()
	if len(h.offers) != n {
		h.Fatalf("%d offers came, not %d", len(h.offers), n)
	}
	for range n {
		if offer := <-h.offers; offer.OfferID != h.id {
			h.Errorf("the offer is %+v", offer)
		}
	}
}

func (h *handover) answered(result agentprotocol.TakeOverResult, err error) {
	h.Helper()
	h.answers <- func() (agentprotocol.Result, error) {
		if err != nil {
			return nil, err
		}
		return result, nil
	}
	synctest.Wait()
}

// said are the kinds of what the controller got, without the events.
func (h *handover) said() (out []string) {
	synctest.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, report := range h.all {
		switch m := report.(type) {
		case agentprotocol.Inventory:
			var names []string
			for _, w := range m.Workspaces {
				names = append(names, w.Workspace)
			}
			out = append(out, "inventory "+strings.Join(names, " "))
		case agentprotocol.WorkspaceReport:
			out = append(out, "report "+m.Report.Workspace)
		}
	}
	return out
}

func (h *handover) lines(with string) (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, line := range h.logged {
		if strings.Contains(line, with) {
			n++
		}
	}
	return n
}

func (h *handover) hello() agentprotocol.Hello {
	synctest.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hellos[len(h.hellos)-1]
}

// TestAnInstallWorksOnUntilItIsTakenOver has the offer wait. The host works from its own
// assignments, the events of its jobs come, and nothing that would have the controller find or
// lose a workspace. With the answer the workspace whose name is taken is committed no more, and
// the inventory follows.
func TestAnInstallWorksOnUntilItIsTakenOver(t *testing.T) {
	handsOver(t, none, func(h *handover) {
		h.offered(1)
		if hello := h.hello(); hello.Takeover == nil || *hello.Takeover != h.id {
			h.Errorf("the hello names the offer %v", hello.Takeover)
		}
		if _, err := h.jobs.Start("alpha", agentprotocol.OperationCommit, func(context.Context, *jobs.Run) error { return nil }); err != nil {
			h.Fatal(err)
		}
		synctest.Wait()
		if events := h.got(); len(events) == 0 || events[len(events)-1].Workspace != "alpha" {
			h.Errorf("the events of the commit are %+v", events)
		}
		h.containers <- "beta"
		time.Sleep(20 * time.Minute)
		if said := h.said(); len(said) != 0 {
			h.Errorf("before it is taken over the agent says %q", said)
		}
		h.offered(0)
		for _, name := range []string{"alpha", "beta"} {
			if a, err := h.data.BackedUp(h.Context(), name); err != nil || a.WorkspaceID != idOf(name) {
				h.Errorf("%s is backed up as %+v, %v", name, a, err)
			}
		}

		h.answered(agentprotocol.TakeOverResult{Workspaces: []string{"beta"}, NameTaken: []string{"alpha"}, Kept: []agentprotocol.Kept{{Kind: "template", Name: "Kit", Message: "It keeps its name."}}}, nil)
		if len(h.settled) != 1 {
			h.Fatalf("the answers %+v are stored", h.settled)
		}
		if said := h.said(); !slices.Equal(said, []string{"inventory alpha beta stray"}) {
			h.Errorf("after it the agent says %q", said)
		}
		// Before the controller has sent any assignment.
		if _, err := h.data.BackedUp(h.Context(), "alpha"); !errors.Is(err, agentstore.ErrNotAssigned) {
			h.Errorf("alpha is still backed up: %v", err)
		}
		if _, err := h.data.BackedUp(h.Context(), "beta"); err != nil {
			h.Errorf("beta is not backed up any more: %v", err)
		}
		if n := h.lines("alpha is not committed or backed up here any more"); n != 1 {
			h.Errorf("the log says %d times that alpha is not backed up", n)
		}
		if h.lines("the controller kept what it had of Kit: It keeps its name.") != 1 {
			h.Error("the log does not say what the controller kept")
		}
		h.again()
		if hello := h.hello(); hello.Takeover != nil {
			h.Errorf("the offer is made again: %s", *hello.Takeover)
		}
		h.offered(0)
	})
}

// TestAJobOfATakenNameEndsBeforeTheHostHasJoined has a job of each workspace run when the answer
// comes. The one of the name that another host has is stopped once no other can begin, and the log and
// the inventory wait for its end, however long that takes. The other one goes on, and so does a
// removal of a folder whose name is taken, which a manager asked for.
func TestAJobOfATakenNameEndsBeforeTheHostHasJoined(t *testing.T) {
	handsOver(t, none, func(h *handover) {
		h.offered(1)
		pushed, goes := make(chan error, 1), make(chan struct{})
		goOn := sync.OnceFunc(func() { close(goes) })
		defer goOn()
		taken, err := h.jobs.Start("alpha", agentprotocol.OperationCommit, func(ctx context.Context, _ *jobs.Run) error {
			<-ctx.Done()
			_, err := h.data.BackedUp(context.WithoutCancel(ctx), "alpha")
			pushed <- err
			<-goes
			return context.Cause(ctx)
		})
		h.ok(err)
		kept, err := h.jobs.Start("beta", agentprotocol.OperationCommit, func(ctx context.Context, _ *jobs.Run) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-goes:
				return nil
			}
		})
		h.ok(err)
		removal, err := h.jobs.Start("stray", agentprotocol.OperationRemoveCopy, func(ctx context.Context, _ *jobs.Run) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-goes:
				return nil
			}
		})
		h.ok(err)
		synctest.Wait()
		h.answered(agentprotocol.TakeOverResult{Workspaces: []string{"beta"}, NameTaken: []string{"alpha", "stray"}}, nil)
		if len(pushed) != 1 {
			h.Fatalf("the job of alpha goes on: %+v, %+v", taken.Snapshot(), taken.Snapshot().Error)
		}
		if err := <-pushed; !errors.Is(err, agentstore.ErrNotAssigned) {
			h.Errorf("as it is stopped another job of alpha could begin: %v", err)
		}
		time.Sleep(time.Minute)
		const says = "alpha is not committed or backed up here any more"
		if h.lines(says) != 0 || len(h.said()) != 0 {
			h.Errorf("before it has ended the log says so %d times, and the agent says %q", h.lines(says), h.said())
		}
		goOn()
		<-taken.Done()
		<-kept.Done()
		if said := h.said(); h.lines(says) != 1 || !slices.Contains(said, "inventory alpha beta stray") {
			h.Errorf("after it the log says so %d times, and the agent says %q", h.lines(says), said)
		}
		if snap := taken.Snapshot(); snap.State != jobs.Failed || snap.Error.Kind != agent.KindNameTaken || !strings.Contains(snap.Error.Message, "a workspace on another host has the name alpha") {
			h.Errorf("the job of alpha is %+v, %+v", snap, snap.Error)
		}
		<-removal.Done()
		for _, job := range []*jobs.Job{kept, removal} {
			if snap := job.Snapshot(); snap.State != jobs.Succeeded {
				h.Errorf("the %s of %s is %+v", snap.Operation, snap.Workspace, snap.Error)
			}
		}
	})
}

// TestASessionThatEndsDoesNotWaitForAJobOfATakenName has the session end while the job of a taken
// name takes long to end. The agent dials again, offers the same, and hears the same answer, which it
// does not store twice. It has joined once the job has ended, in whatever session that is, and an
// agent that ends does not wait at all.
func TestASessionThatEndsDoesNotWaitForAJobOfATakenName(t *testing.T) {
	handsOver(t, none, func(h *handover) {
		h.offered(1)
		goes := make(chan struct{})
		goOn := sync.OnceFunc(func() { close(goes) })
		defer goOn()
		_, err := h.jobs.Start("alpha", agentprotocol.OperationCommit, func(ctx context.Context, _ *jobs.Run) error { <-goes; return ctx.Err() })
		h.ok(err)
		synctest.Wait()
		taken := agentprotocol.TakeOverResult{Workspaces: []string{"beta"}, NameTaken: []string{"alpha"}}
		h.answered(taken, nil)
		for range 3 {
			h.again()
			h.offered(1)
			if hello := h.hello(); hello.Takeover == nil || *hello.Takeover != h.id {
				h.Fatalf("the hello names the offer %v", hello.Takeover)
			}
			h.answered(taken, nil)
			time.Sleep(time.Minute)
			if said := h.said(); len(said) != 0 || len(h.settled) != 1 {
				h.Errorf("before the job has ended the agent says %q, and has stored %d answers", said, len(h.settled))
			}
		}
		goOn()
		if said := h.said(); !slices.Contains(said, "inventory alpha beta stray") || h.lines("alpha is not committed or backed up here any more") != 1 {
			h.Errorf("after it the agent says %q", said)
		}
		h.again()
		if hello := h.hello(); hello.Takeover != nil {
			h.Errorf("the offer is made again: %s", *hello.Takeover)
		}
	})
}

// TestAnOfferIsMadeUntilItsAnswerIsStored loses the answer with the session, has the controller
// fail at it, and the agent fail to store it.
func TestAnOfferIsMadeUntilItsAnswerIsStored(t *testing.T) {
	taken := agentprotocol.TakeOverResult{Workspaces: []string{"alpha", "beta"}}
	t.Run("the session ends", func(t *testing.T) {
		handsOver(t, none, func(h *handover) {
			h.offered(1)
			for range 3 {
				h.again()
				h.offered(1)
			}
			h.answered(taken, nil)
			if len(h.settled) != 1 || len(h.said()) != 1 {
				h.Errorf("%+v is stored, and the agent says %q", h.settled, h.said())
			}
		})
	})
	t.Run("the controller fails", func(t *testing.T) {
		handsOver(t, none, func(h *handover) {
			h.offered(1)
			for range 3 {
				h.answered(agentprotocol.TakeOverResult{}, &agentprotocol.Error{Kind: "internal-error", Message: "the disk is full"})
				if len(h.settled) != 0 || len(h.said()) != 0 {
					h.Fatalf("a failure is stored as %+v, and the agent says %q", h.settled, h.said())
				}
				time.Sleep(10 * time.Second)
				h.offered(1)
			}
			if n := h.lines("the disk is full"); n != 1 {
				h.Errorf("the log says it %d times", n)
			}
			h.answered(taken, nil)
			if len(h.settled) != 1 {
				h.Error("the answer is not stored")
			}
		})
	})
	t.Run("the answer cannot be stored", func(t *testing.T) {
		handsOver(t, none, func(h *handover) {
			h.offered(1)
			h.with(func() { h.unstored = errors.New("the disk is full") })
			h.answered(taken, nil)
			time.Sleep(time.Minute)
			if len(h.said()) != 0 {
				h.Errorf("the agent says %q", h.said())
			}
			// The next session gets the same answer, and has it stored.
			h.again()
			h.offered(1)
			h.with(func() { h.unstored = nil })
			h.answered(taken, nil)
			if len(h.settled) != 1 || len(h.said()) != 1 {
				h.Errorf("%+v is stored, and the agent says %q", h.settled, h.said())
			}
		})
	})
}
