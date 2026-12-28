// ---
// relationships:
//   implements: controller-and-agents
//   references: controller-commands-every-host
// ---

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Host is what the data have of a host.
type Host struct {
	Name string
	// Own says that it is the one of the agent in the controller's own process, or was when
	// the process still had one, and has no key.
	Own bool
	// WasOwn says that it was the own one until a key was approved for it: it has an agent of its
	// own since, and is never the own one again.
	WasOwn bool
	// Key is the fingerprint of the key that was approved for it, "" for its own host.
	Key string
	// Protocol is the version of the protocol that its agent spoke when it was last
	// refused for that, 0 since a session or another key.
	Protocol int
	// Described is what it last said that it is, nil before it has.
	Described *Described
	// ReportedAt is when it last reported something, zero before it has.
	ReportedAt time.Time
}

// Described is what a host last said that it is.
type Described struct {
	MenagerieVersion string `json:"menagerieVersion"`
	Architecture     string `json:"architecture"`
	FreeBytes        int64  `json:"freeBytes"`
}

// Enrolled is a host, and false for a name that none has.
func (t *Tx) Enrolled(name string) (Host, bool, error) {
	hosts, err := t.enrolled(`name = ?`, name)
	if err != nil || len(hosts) == 0 {
		return Host{}, false, err
	}
	return hosts[0], true, nil
}

// AllEnrolled are the hosts, in name order.
func (t *Tx) AllEnrolled() ([]Host, error) { return t.enrolled(`1`) }

func (t *Tx) enrolled(which string, args ...any) (hosts []Host, err error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT name, own, was_own, coalesce(key, ''), coalesce(protocol, 0), described, reported_at FROM hosts WHERE `+which+` ORDER BY name`, args...)
	if err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var h Host
		var described, reported sql.NullString
		if err := rows.Scan(&h.Name, &h.Own, &h.WasOwn, &h.Key, &h.Protocol, &described, &reported); err != nil {
			return nil, fmt.Errorf("Menagerie's data: %w", err)
		}
		if described.Valid {
			if err := json.Unmarshal([]byte(described.String), &h.Described); err != nil {
				return nil, fmt.Errorf("Menagerie's data: what host %s is: %w", h.Name, err)
			}
		}
		if reported.Valid {
			if h.ReportedAt, err = time.Parse(time.RFC3339Nano, reported.String); err != nil {
				return nil, fmt.Errorf("Menagerie's data: when host %s reported: %w", h.Name, err)
			}
		}
		hosts = append(hosts, h)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	return hosts, nil
}

// SetKey makes a key that of a host, which gets its data when there is none of the name. The
// one that it had before is not its key any more. It fails for the controller's own host.
func (t *Tx) SetKey(name, key string) error {
	_, err := t.exec(`INSERT INTO hosts (name, key) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET key = excluded.key, protocol = NULL`, name, key)
	return err
}

// EndOwn has the host of the agent in the controller's own process be one as any other, of which
// it keeps that it was the own one. A controller without an agent does so in the transaction that
// gives the host a key. It does nothing for a host that is not the own one.
func (t *Tx) EndOwn(name string) error {
	_, err := t.exec(`UPDATE hosts SET own = 0, was_own = 1 WHERE name = ? AND own = 1`, name)
	return err
}

// RemoveHost removes a host with what it reported and what is recorded of its jobs. It fails
// while the host has a workspace.
func (t *Tx) RemoveHost(name string) error {
	_, err := t.exec(`DELETE FROM hosts WHERE name = ?`, name)
	return err
}

// Speaks says that an agent speaks for a host: the one that dialed with the key that is the
// host's now, or, with "", the one in the controller's own process.
func (t *Tx) Speaks(host, key string) (bool, error) {
	name, err := t.holder(`SELECT name FROM hosts WHERE name = ? AND coalesce(key, '') = ?`, host, key)
	return name != "", err
}

// Describe records what a host says that it is, in a session, whose version of the protocol
// is therefore the controller's.
func (t *Tx) Describe(host string, d Described) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = t.exec(`UPDATE hosts SET described = ?, protocol = NULL WHERE name = ?`, string(raw), host)
	return err
}

// SetReportedAt records when a host reported something.
func (t *Tx) SetReportedAt(host string, at time.Time) error {
	_, err := t.exec(`UPDATE hosts SET reported_at = ? WHERE name = ?`, at.UTC().Format(time.RFC3339Nano), host)
	return err
}

// SetProtocol records the version of the protocol for which a host's agent was refused.
func (t *Tx) SetProtocol(host string, version int) error {
	_, err := t.exec(`UPDATE hosts SET protocol = ? WHERE name = ?`, version, host)
	return err
}

// ErrRetired means that a change relied on the answer of an agent that does not speak for its
// host any more: another key was approved for the host, or it was removed.
var ErrRetired = errors.New("a host whose answer this needs was removed or got another key")

// answers are those on which what is stored with a context relies.
type answers struct {
	mu sync.Mutex
	of map[answerer]bool
}

type answerer struct{ host, key string }

type answersKey struct{}

// Relying returns a context for work that asks agents and then stores what follows from what
// they say. Each answer is noted with Rely, and a transaction with this context that changes
// something checks that all who answered still speak for their hosts. So nothing that an
// agent said is stored once its key was taken back, whatever is stored and by whom.
func Relying(ctx context.Context) context.Context {
	return context.WithValue(ctx, answersKey{}, &answers{of: map[answerer]bool{}})
}

// Rely notes that what is stored with ctx from now on relies on the answer of the agent that
// has this key of a host, "" in the controller's own process.
func Rely(ctx context.Context, host, key string) {
	if a, ok := ctx.Value(answersKey{}).(*answers); ok {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.of[answerer{host, key}] = true
	}
}

func (t *Tx) relied() error {
	a, ok := t.ctx.Value(answersKey{}).(*answers)
	if !ok {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for by := range a.of {
		if speaks, err := t.Speaks(by.host, by.key); err != nil {
			return err
		} else if !speaks {
			return fmt.Errorf("%w: %s", ErrRetired, by.host)
		}
	}
	return nil
}
