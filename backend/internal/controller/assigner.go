// ---
// relationships:
//   implements: controller-and-agents
//   references: agent-protocol
// ---

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// assigner sends a session's agent the assignments of its host.
type assigner struct {
	// turn is had by who makes and sends a document, so that each is newer than the one
	// before.
	turn chan struct{}
	// stored is the content of the document that the agent has stored in this session, nil
	// for none.
	stored []byte
	// changed has something when the data changed since the last document was made.
	changed chan struct{}
}

func newAssigner() *assigner {
	return &assigner{turn: make(chan struct{}, 1), changed: make(chan struct{}, 1)}
}

// assign sends the assignments of a session's host as they are now, unless its agent has
// them, and returns once it stored them. The number is made in the transaction that
// reads them, so of two documents the one with the higher number is the newer one. An agent
// whose key is not its host's any more gets none, which is agentsession.ErrEnded.
func (c *Controller) assign(ctx context.Context, s *agentsession.Session) error {
	c.mu.Lock()
	p := c.hosts[s.Host()]
	c.mu.Unlock()
	if p == nil {
		return agentsession.ErrEnded
	}
	a := p.assigner
	select {
	case a.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-a.turn }()
	var message agentprotocol.Assign
	var content []byte
	var speaks bool
	if err := retry.Until(ctx, c.logged("reading the assignments of host "+s.Host()), func(ctx context.Context) error {
		return c.opts.Data.Update(ctx, func(tx *store.Tx) (err error) {
			message = agentprotocol.Assign{}
			if speaks, err = tx.Speaks(s.Host(), s.Key()); err != nil || !speaks {
				return err
			}
			if message.Assignments, err = assignments(tx, s.Host()); err != nil {
				return err
			}
			if content, err = json.Marshal(message.Assignments); err != nil || a.stored != nil && slices.Equal(content, a.stored) {
				return err
			}
			message.Revision, err = tx.NextRevision(s.Host(), s.Hello().AssignmentRevision)
			return err
		})
	}); err != nil {
		return err
	}
	if !speaks {
		return agentsession.ErrEnded
	}
	if message.Revision == 0 {
		return nil
	}
	reply, err := agentsession.Call(ctx, s, message)
	if err != nil {
		return err
	}
	if reply.Revision != message.Revision {
		return fmt.Errorf("the agent of host %s keeps the assignments %d instead of %d", s.Host(), reply.Revision, message.Revision)
	}
	a.stored = content
	return nil
}

// keepAssigned sends a session's agent the assignments that it lacks, and each later
// change, until the session ends. What could not be sent is tried again after a pause,
// because its number is a change of the data too.
func (c *Controller) keepAssigned(ctx context.Context, s *agentsession.Session, a *assigner) {
	for {
		over := false
		if err := retry.Until(ctx, c.logged("sending the assignments of host "+s.Host()), func(ctx context.Context) error {
			err := c.assign(ctx, s)
			if over = errors.Is(err, agentsession.ErrEnded); over {
				return nil
			}
			return err
		}); err != nil || over {
			return
		}
		select {
		case <-a.changed:
		case <-ctx.Done():
			return
		}
	}
}

// changed says to each session's assigner, and to an offer that waits, that the data changed.
func (c *Controller) changed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.hosts {
		select {
		case p.assigner.changed <- struct{}{}:
		default:
		}
		select {
		case p.stirred <- struct{}{}:
		default:
		}
	}
}

// recordRepository records a job's request in one transaction, or returns why not.
func recordRepository(tx *store.Tx, host, process string, p agentprotocol.RecordBackupRepository) (*agentprotocol.Error, error) {
	before, asked, err := tx.JobRecord(host, p.JobID)
	if err != nil {
		return nil, err
	}
	if asked {
		if before.Refusal == "" {
			return nil, nil
		}
		var refusal agentprotocol.Error
		return &refusal, json.Unmarshal([]byte(before.Refusal), &refusal)
	}
	out := store.JobRecord{Host: host, Job: p.JobID, Process: process, Workspace: p.Workspace}
	refusal, err := setRepository(tx, host, p)
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		raw, err := json.Marshal(refusal)
		if err != nil {
			return nil, err
		}
		out.Refusal = string(raw)
	}
	return refusal, tx.SetJobRecord(out)
}

func setRepository(tx *store.Tx, host string, p agentprotocol.RecordBackupRepository) (*agentprotocol.Error, error) {
	on, err := tx.Host(p.Workspace)
	if err != nil {
		return nil, err
	}
	id, err := tx.WorkspaceID(p.Workspace)
	if err != nil {
		return nil, err
	}
	if on != host || id != p.WorkspaceID {
		return &agentprotocol.Error{Kind: "workspace-not-found", Message: fmt.Sprintf("host %s has no workspace %s", host, p.Workspace)}, nil
	}
	repository, err := tx.BackupRepositoryAt(p.URL)
	if errors.Is(err, store.ErrNoBackupRepository) || err == nil && repository.ID != p.RepositoryID {
		return &agentprotocol.Error{Kind: "unknown-backup-repository", Message: fmt.Sprintf("backup repository %s is not registered at the URL any more", p.RepositoryID)}, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, tx.SetWorkspaceBackupRepository(p.Workspace, repository.ID)
}
