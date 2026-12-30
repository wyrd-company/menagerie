// ---
// relationships:
//   implements: controller-and-agents
//   references: agent-protocol
// ---

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/applied"
)

// AddHost gives a host its data, unless it has some.
func (s *Store) AddHost(ctx context.Context, name string) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`INSERT INTO hosts (name) VALUES (?) ON CONFLICT DO NOTHING`, name)
		return err
	})
}

// LocalHost is the name of the host of the agent in the controller's own process while
// no other is known.
const LocalHost = "local"

// NameOwnHost gives the host of the agent in the controller's own process its name, and
// returns the name it has then. The data knows that host by a mark, so a host that
// was renamed keeps all that refers to it. A name that another host has is not taken:
// the host keeps the one it had, which the caller sees by the answer.
func (s *Store) NameOwnHost(ctx context.Context, name string) (has string, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		if has, err = t.holder(`SELECT name FROM hosts WHERE own = 1`); err != nil || has == name {
			return err
		}
		for _, name := range []string{name, LocalHost} {
			other, err := t.holder(`SELECT name FROM hosts WHERE name = ?`, name)
			if err != nil {
				return err
			}
			switch {
			case has != "" && other != "":
				return nil
			case has != "":
				_, err = t.exec(`UPDATE hosts SET name = ? WHERE own = 1`, name)
			case other != "":
				continue
			default:
				_, err = t.exec(`INSERT INTO hosts (name, own) VALUES (?, 1)`, name)
			}
			has = name
			return err
		}
		return fmt.Errorf("Menagerie's data: other hosts have the names %s and %s, so the host of this process has none", name, LocalHost)
	})
	return has, err
}

// OwnHost is the name of the host of the agent in the controller's own process, which gets
// one while it has none.
func (s *Store) OwnHost(ctx context.Context) (name string, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		if name, err = t.holder(`SELECT name FROM hosts WHERE own = 1`); err != nil || name != "" {
			return err
		}
		name = LocalHost
		_, err = t.exec(`INSERT INTO hosts (name, own) VALUES (?, 1)`, name)
		return err
	})
	return name, err
}

// OwnFolders are the workspaces of the host of the agent in the controller's own process,
// but for those whose folder it last reported as gone.
func (s *Store) OwnFolders(ctx context.Context) (names []string, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		names = nil
		own, err := t.holder(`SELECT name FROM hosts WHERE own = 1`)
		if err != nil {
			return err
		}
		all, err := t.WorkspacesOf(own)
		if err != nil {
			return err
		}
		for _, name := range all {
			if report, found, err := t.Report(own, name); err != nil {
				return err
			} else if !found || report.HasFolder() {
				names = append(names, name)
			}
		}
		return nil
	})
	return names, err
}

// Hosts lists the hosts in name order.
func (t *Tx) Hosts() ([]string, error) { return t.names(`SELECT name FROM hosts ORDER BY name`) }

// NextRevision numbers the next assignments of a host: above those numbered before and
// above the one that its agent has, which can be of a database that was lost since.
func (t *Tx) NextRevision(host string, above int64) (revision int64, err error) {
	err = t.tx.QueryRowContext(t.ctx, `UPDATE hosts SET assignment_revision = max(assignment_revision, ?) + 1 WHERE name = ? RETURNING assignment_revision`, above, host).Scan(&revision)
	if err != nil {
		return 0, fmt.Errorf("Menagerie's data: number the assignments of host %s: %w", host, err)
	}
	return revision, nil
}

// RootProblem is why a host's workspace root cannot be used, "" while it can.
func (t *Tx) RootProblem(host string) (string, error) {
	return t.holder(`SELECT coalesce(root_problem, '') FROM hosts WHERE name = ?`, host)
}

// SetRootProblem records why a host's workspace root cannot be used, "" when it can.
func (t *Tx) SetRootProblem(host, problem string) error {
	_, err := t.exec(`UPDATE hosts SET root_problem = ? WHERE name = ?`, nullable(problem), host)
	return err
}

// The states of a workspace's container, and of a workspace whose folder is gone.
const (
	StateRunning     = "running"
	StateStopped     = "stopped"
	StateNoContainer = "no-container"
	StateNoFolder    = "no-folder"
)

// Report is what a host last reported of a workspace.
type Report struct {
	// WorkspaceID is the workspace that the host says the folder is, "" while it does not
	// know, and Ended the one that its assignments give the name and whose folder it has
	// found gone.
	WorkspaceID string `json:"workspaceId,omitempty"`
	Ended       string `json:"endedWorkspaceId,omitempty"`
	// State is that of its container, or StateNoFolder. It is "" while Docker Engine
	// has not said it yet.
	State       string `json:"state"`
	ContainerID string `json:"containerId,omitempty"`
	// Silent says that Docker Engine did not answer the last look. State is what it
	// said before.
	Silent bool `json:"silent,omitempty"`
	// Record is the folder's applied record, nil for none that can be read.
	Record *applied.Record `json:"record,omitempty"`
	// BoundNames are the container names bound for it, and XolotlKey its key's name.
	BoundNames []string          `json:"boundNames,omitempty"`
	XolotlKey  string            `json:"xolotlKey,omitempty"`
	Values     map[string]string `json:"values,omitempty"`
	// AppliedRevision is the selection revision its binding has, nil for none known.
	// Failure is why FailedRevision could not be applied.
	AppliedRevision *int64        `json:"appliedRevision,omitempty"`
	Failure         *ApplyFailure `json:"failure,omitempty"`
	FailedRevision  *int64        `json:"failedRevision,omitempty"`
	// Binding is what the binding of its current name holds, while the controller does
	// not have its selection.
	Binding  *Binding `json:"binding,omitempty"`
	Removing bool     `json:"removing,omitempty"`
	// HeldFor is the move for which its source holds the workspace.
	HeldFor string `json:"heldFor,omitempty"`
	// Copy says that the folder is what a move left or is making, and no workspace.
	Copy *Copy `json:"copy,omitempty"`
}

// The states of a Copy.
const (
	CopyOld        = "old"
	CopyIncomplete = "incomplete"
)

// Copy is a folder that a move left on its source, or that it has on its destination until that
// has the workspace.
type Copy struct {
	State   string    `json:"state"`
	Bytes   int64     `json:"bytes"`
	Volumes []string  `json:"volumes"`
	At      time.Time `json:"at"`
}

// Binding is what a workspace's binding holds.
type Binding struct {
	Policies []string          `json:"policies"`
	Values   map[string]string `json:"values"`
}

// HasFolder says that the workspace's folder is on the host.
func (r Report) HasFolder() bool { return r.State != StateNoFolder }

// Report is what a host last reported of a workspace, and false when it reported
// nothing or that it has nothing of it.
func (t *Tx) Report(host, workspace string) (Report, bool, error) {
	reports, err := t.reports(`host = ? AND workspace = ?`, host, workspace)
	if err != nil || len(reports) == 0 {
		return Report{}, false, err
	}
	return reports[0].Report, true, nil
}

// HostReport is a report with whose it is.
type HostReport struct {
	Host, Workspace string
	Report
}

// ReportsBy are the last reports of a host, in name order.
func (t *Tx) ReportsBy(host string) ([]HostReport, error) { return t.reports(`host = ?`, host) }

// ReportsOf are the last reports of a name, in the order of the hosts' names.
func (t *Tx) ReportsOf(workspace string) ([]HostReport, error) {
	return t.reports(`workspace = ?`, workspace)
}

func (t *Tx) reports(which string, args ...any) (out []HostReport, err error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT host, workspace, document FROM reports WHERE `+which+` ORDER BY workspace, host`, args...)
	if err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r HostReport
		var raw string
		if err := rows.Scan(&r.Host, &r.Workspace, &raw); err != nil {
			return nil, fmt.Errorf("Menagerie's data: %w", err)
		}
		if err := json.Unmarshal([]byte(raw), &r.Report); err != nil {
			return nil, fmt.Errorf("Menagerie's data: the report of host %s on workspace %s: %w", r.Host, r.Workspace, err)
		}
		out = append(out, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("Menagerie's data: %w", err)
	}
	return out, nil
}

// SetReport records what a host reports of a workspace.
func (t *Tx) SetReport(host, workspace string, r Report) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = t.exec(`INSERT INTO reports (host, workspace, document) VALUES (?, ?, ?)
		ON CONFLICT (host, workspace) DO UPDATE SET document = excluded.document`, host, workspace, string(raw))
	return err
}

// RemoveReport records that a host has nothing of a workspace.
func (t *Tx) RemoveReport(host, workspace string) error {
	_, err := t.exec(`DELETE FROM reports WHERE host = ? AND workspace = ?`, host, workspace)
	return err
}

// NamesTaken lists the folders of a host whose name a workspace of another host has, in
// name order. They are left as they are. What a move left there, and what its source still holds,
// is none.
func (t *Tx) NamesTaken(host string) (names []string, err error) {
	reports, err := t.ReportsBy(host)
	if err != nil {
		return nil, err
	}
	for _, r := range reports {
		on, err := t.Host(r.Workspace)
		if err != nil {
			return nil, err
		}
		if r.HasFolder() && r.Copy == nil && r.HeldFor == "" && on != "" && on != host {
			names = append(names, r.Workspace)
		}
	}
	return names, nil
}

// CopiesOn lists what moves have on a host that is not the workspace itself, in the order of the
// names.
func (t *Tx) CopiesOn(host string) ([]HostReport, error) { return t.copies(`host = ?`, host) }

// CopiesOf lists them for the name of a workspace, in the order of the hosts' names.
func (t *Tx) CopiesOf(workspace string) ([]HostReport, error) {
	return t.copies(`workspace = ?`, workspace)
}

// copies leaves out what a host that has the workspace since says of it still.
func (t *Tx) copies(which string, args ...any) (copies []HostReport, err error) {
	reports, err := t.reports(which, args...)
	if err != nil {
		return nil, err
	}
	for _, r := range reports {
		if r.Copy == nil {
			continue
		}
		if on, err := t.Host(r.Workspace); err != nil {
			return nil, err
		} else if on != r.Host {
			copies = append(copies, r)
		}
	}
	return copies, nil
}

// JobRecord is what became of a job's request to record another backup repository.
type JobRecord struct {
	Host, Job, Workspace string
	// Process is that of the agent whose job it is.
	Process string
	// Refusal is why it was refused, as JSON, or "" when it is recorded.
	Refusal string
}

// JobRecord is the record of a host's job, and false when it asked for none.
func (t *Tx) JobRecord(host, job string) (r JobRecord, found bool, err error) {
	var refusal sql.NullString
	err = t.tx.QueryRowContext(t.ctx, `SELECT host, job, process, workspace, refusal FROM recorded_jobs WHERE host = ? AND job = ?`, host, job).Scan(&r.Host, &r.Job, &r.Process, &r.Workspace, &refusal)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	if err != nil {
		return r, false, fmt.Errorf("Menagerie's data: %w", err)
	}
	r.Refusal = refusal.String
	return r, true, nil
}

// SetJobRecord records what became of a job's request.
func (t *Tx) SetJobRecord(r JobRecord) error {
	_, err := t.exec(`INSERT INTO recorded_jobs (host, job, process, workspace, refusal) VALUES (?, ?, ?, ?, ?)`, r.Host, r.Job, r.Process, r.Workspace, nullable(r.Refusal))
	return err
}

// JobRecords are those of every host.
func (s *Store) JobRecords(ctx context.Context) (out []JobRecord, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		out = nil
		rows, err := t.tx.QueryContext(ctx, `SELECT host, job, process, workspace, coalesce(refusal, '') FROM recorded_jobs`)
		if err != nil {
			return fmt.Errorf("Menagerie's data: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var r JobRecord
			if err := rows.Scan(&r.Host, &r.Job, &r.Process, &r.Workspace, &r.Refusal); err != nil {
				return fmt.Errorf("Menagerie's data: %w", err)
			}
			out = append(out, r)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("Menagerie's data: %w", err)
		}
		return nil
	})
	return out, err
}
