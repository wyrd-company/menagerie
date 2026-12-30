// ---
// relationships:
//   implements: [controller-and-agents, workspace-api]
//   references: [controller-commands-every-host, agent-protocol]
// ---

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// ErrUnknownKey means that a manager named a key that is not pending for that name.
var ErrUnknownKey = errors.New("no such key is pending for this host")

// HostInUseError refuses to remove a host, or to approve a key for it.
type HostInUseError struct{ Message string }

func (e *HostInUseError) Error() string { return e.Message }

// PendingKey is a key that an agent dialed with and that is not approved for its name.
type PendingKey struct {
	// Name is the host's name the agent gives itself.
	Name string
	// Fingerprint is the SHA-256 fingerprint of the key.
	Fingerprint string
	// Address is where it last dialed from.
	Address string
	// Replaces says that a host has the name.
	Replaces bool
}

// pendingLimit is how many keys can be pending at a time. Anyone who reaches the agents'
// port can offer one.
const pendingLimit = 256

// enrollment has the keys that are pending. They are in memory alone: nobody has decided
// anything of them, and whoever reaches the port has no way to write to the data. When the
// controller starts again their agents dial again.
type enrollment struct {
	// mu is held while something is decided of a key or a host, over the transaction and
	// what follows from it. It is taken before every other lock.
	mu sync.Mutex
	// pending are in the order in which they last dialed, and have no Replaces.
	pending []PendingKey
}

func (e *enrollment) find(name, key string) int {
	return slices.IndexFunc(e.pending, func(p PendingKey) bool { return p.Name == name && p.Fingerprint == key })
}

// holder is who has a name, seen from a key, by its name in the table of the package
// documentation. The tests make their cases from that table.
type holder string

const (
	noHost    holder = "nobody"
	thisKeys  holder = "its host"
	otherKeys holder = "another"
	ownHost   holder = "the own host"
)

// keyState is what a key is for the name that its agent dials with.
type keyState string

const (
	unknown  keyState = "unknown"
	pending  keyState = "pending"
	approved keyState = "approved"
)

// standing is where a key and its name are.
type standing struct {
	name holder
	key  keyState
}

// enrolling is what can happen to a key or a host, by its name in the table.
type enrolling string

const (
	dials      enrolling = "it dials"
	isApproved enrolling = "it is approved"
	isRejected enrolling = "it is rejected"
	isRemoved  enrolling = "the host is removed; it is to go, and has a workspace"
)

// decision is what comes of it.
type decision struct {
	then standing
	// refusal is why not, nil when it is done. Then nothing changes.
	refusal error
	// ends is why the sessions of the host end, "" when they go on.
	ends agentprotocol.Reason
}

// after is the table of the package documentation. host is the name, and workspaces are those
// of the host that has it.
func (s standing) after(h enrolling, host string, workspaces []string) decision {
	done, refused := decision{then: s}, func(err error) decision { return decision{then: s, refusal: err} }
	switch h {
	case dials:
		if s.key == unknown {
			done.then.key = pending
		}
	case isApproved:
		switch {
		case s.key == unknown:
			return refused(ErrUnknownKey)
		case s.name == ownHost:
			return refused(&HostInUseError{fmt.Sprintf("%s is the name of the controller's own host, which has no key; give the other agent another name", host)})
		case s.name == otherKeys:
			done.ends = agentprotocol.Replaced
		}
		done.then = standing{thisKeys, approved}
	case isRejected:
		if s.key == approved {
			return refused(ErrUnknownKey)
		}
		done.then.key = unknown
	case isRemoved:
		switch {
		case s.name == ownHost:
			return refused(&HostInUseError{fmt.Sprintf("%s is the controller's own host and cannot be removed", host)})
		case len(workspaces) > 0:
			return refused(&HostInUseError{fmt.Sprintf("host %s has the workspaces %s; delete them first", host, strings.Join(workspaces, ", "))})
		case s.name != noHost:
			done.ends = agentprotocol.HostRemoved
		}
		if done.then.name = noHost; s.key == approved {
			done.then.key = unknown
		}
	}
	return done
}

// enroll is the one place where a key or a host gets another standing, and where it is decided
// what an agent that dials is. The decision and what it allows are in one transaction, and
// nobody decides anything else until all that follows from it is done.
func (c *Controller) enroll(ctx context.Context, h enrolling, key PendingKey) (keyState, error) {
	e := &c.enrollment
	e.mu.Lock()
	defer e.mu.Unlock()
	at := e.find(key.Name, key.Fingerprint)
	var d decision
	if err := c.opts.Data.Update(ctx, func(tx *store.Tx) error {
		host, found, err := tx.Enrolled(key.Name)
		if err != nil {
			return err
		}
		is := standing{noHost, unknown}
		switch {
		case !found:
		case host.Own && !c.opts.Alone:
			is.name = ownHost
		case key.Fingerprint != "" && host.Key == key.Fingerprint:
			is = standing{thisKeys, approved}
		default:
			is.name = otherKeys
		}
		if at >= 0 && is.key == unknown {
			is.key = pending
		}
		workspaces, err := tx.WorkspacesOf(key.Name)
		if err != nil {
			return err
		}
		switch d = is.after(h, key.Name, workspaces); {
		case d.refusal != nil:
			return d.refusal
		case h == isApproved && is.key != approved:
			if c.opts.Alone {
				if err := tx.EndOwn(key.Name); err != nil {
					return err
				}
			}
			return tx.SetKey(key.Name, key.Fingerprint)
		case h == isRemoved && found:
			if err := hasNoMove(tx, key.Name); err != nil {
				return err
			}
			// In this transaction, so that no other host gets a workspace of such a name
			// meanwhile.
			return errors.Join(tx.RemoveHost(key.Name), c.policies.forgetGone(tx))
		}
		return nil
	}); err != nil {
		return "", err
	}
	if at >= 0 {
		e.pending = slices.Delete(e.pending, at, at+1)
	}
	if d.then.key == pending {
		if len(e.pending) == pendingLimit {
			e.pending = slices.Delete(e.pending, 0, 1)
		}
		e.pending = append(e.pending, key)
	}
	if d.ends != "" {
		// Whoever dials from here on is asked again, and is refused.
		c.sessions.End(key.Name, d.ends)
		c.forgets(key.Name, d.ends == agentprotocol.HostRemoved)
	}
	return d.then.key, nil
}

// forgets drops what the controller has in memory of the agent whose sessions with a host
// have ended; the package's documentation says what that is.
func (c *Controller) forgets(host string, removed bool) {
	c.credentialsMu.Lock()
	delete(c.lastCredentials, host)
	c.credentialsMu.Unlock()
	c.reports.forget(host)
	if removed {
		c.leave(host)
	}
}

// approved says whether an agent that dials has the key of its host. Any other key is
// pending from then on.
func (c *Controller) approved(ctx context.Context, peer agentsession.Peer) (bool, error) {
	is, err := c.enroll(ctx, dials, PendingKey{Name: peer.Name, Fingerprint: peer.Fingerprint, Address: peer.Address})
	return is == approved, err
}

// Approve makes a pending key that of the host with its name, which is a new host when
// there is none. An earlier key of the host is retired: its session ends, and it is unknown
// from then on. A key that is not pending is ErrUnknownKey, unless the host has it already.
// The host of the agent in the controller's process takes none, which is a *HostInUseError. Once
// the process has no agent, it does, and is an own host no more.
func (c *Controller) Approve(ctx context.Context, name, fingerprint string) error {
	_, err := c.enroll(ctx, isApproved, PendingKey{Name: name, Fingerprint: fingerprint})
	return err
}

// Reject has a pending key be unknown. An agent that goes on dialing is pending again. It does
// nothing for a key that is not pending, and is ErrUnknownKey for the one that the host has.
func (c *Controller) Reject(ctx context.Context, name, fingerprint string) error {
	_, err := c.enroll(ctx, isRejected, PendingKey{Name: name, Fingerprint: fingerprint})
	return err
}

// RemoveHost removes a host, connected or not. Its session ends, and its key is unknown from
// then on. A host with a workspace, one that is being created included, with a copy or with a part
// in a move, and that of the agent in the controller's process are a *HostInUseError. It does nothing when there is no such host.
func (c *Controller) RemoveHost(ctx context.Context, name string) error {
	_, err := c.enroll(ctx, isRemoved, PendingKey{Name: name})
	return err
}

// leave has the controller forget the jobs of a host that was removed and that had not ended.
// None comes into the list again until the host is approved and has a session. The session
// that it had has ended by then, so one that begins right now does not take that back.
func (c *Controller) leave(host string) {
	c.mu.Lock()
	c.removed[host] = true
	c.mu.Unlock()
	for _, job := range c.those(func(job *Job) bool { return job.host == host }) {
		c.happen(job, happened{h: losesHost})
	}
}

// HostKey is the fingerprint of the key that agents pin, "" for a controller without one.
func (c *Controller) HostKey() string {
	if c.opts.HostKey == nil {
		return ""
	}
	return ssh.FingerprintSHA256(c.opts.HostKey.PublicKey())
}

// EnrolledHost is a host as managers see it.
type EnrolledHost struct {
	store.Host
	// Connected says that it has a session.
	Connected bool
	// UpdateNeeded says that its agent was last refused because it speaks another version
	// of the protocol than this controller.
	UpdateNeeded bool
	// Credentials are those that it offers, as it last answered, nil while this controller
	// has not heard.
	Credentials *agentprotocol.CredentialsResult
	// Workspaces are those that it has, those that are being created there included, and
	// NamesTaken the folders there whose name a workspace of another host has. Each is in
	// name order.
	Workspaces, NamesTaken []string
	// Copies are what moves left there, in name order.
	Copies []store.HostReport
	// Takeover is what became of what it had registered as an install of its own, nil for a host
	// that was none.
	Takeover *HostTakeover
}

// Enrolled are the hosts, and the keys that are pending, both in the order of the hosts' names.
func (c *Controller) Enrolled(ctx context.Context) (hosts []EnrolledHost, waiting []PendingKey, err error) {
	c.enrollment.mu.Lock()
	defer c.enrollment.mu.Unlock()
	if err := c.opts.Data.Update(ctx, func(tx *store.Tx) error {
		hosts = nil
		all, err := tx.AllEnrolled()
		if err != nil {
			return err
		}
		for _, h := range all {
			host := EnrolledHost{Host: h, UpdateNeeded: h.Protocol != 0 && h.Protocol != agentprotocol.Version}
			if host.Workspaces, err = tx.WorkspacesOf(h.Name); err != nil {
				return err
			}
			if host.NamesTaken, err = tx.NamesTaken(h.Name); err != nil {
				return err
			}
			if host.Copies, err = tx.CopiesOn(h.Name); err != nil {
				return err
			}
			if host.Takeover, err = takeoverOf(tx, h.Name); err != nil {
				return err
			}
			hosts = append(hosts, host)
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	for i, h := range hosts {
		_, hosts[i].Connected = c.sessions.Session(h.Name)
		if last, known := c.LastCredentials(h.Name); known {
			hosts[i].Credentials = &last
		}
	}
	waiting = slices.Clone(c.enrollment.pending)
	for i, p := range waiting {
		waiting[i].Replaces = slices.ContainsFunc(hosts, func(h EnrolledHost) bool { return h.Name == p.Name })
	}
	slices.SortStableFunc(waiting, func(a, b PendingKey) int { return strings.Compare(a.Name, b.Name) })
	return hosts, waiting, nil
}

// protocolDiffers records that a host's agent was refused for the version of the protocol that
// it speaks. A session of the host, and another key, take that back. What comes later is
// recorded later, as the reports of the host are.
func (c *Controller) protocolDiffers(_ context.Context, peer agentsession.Peer, version int) {
	c.reports.said(peer.Name, peer.Fingerprint, &report{
		what:   fmt.Sprintf("recording that host %s needs an update", peer.Name),
		record: func(tx *store.Tx) error { return tx.SetProtocol(peer.Name, version) },
	})
}
