// ---
// relationships:
//   implements: controller-and-agents
// ---

package store

import (
	"context"
	"fmt"
)

// Alert is an alert whose delivery was attempted: that of an event for a job of a host.
type Alert struct{ Host, Job, Event string }

// Alerts are those whose attempt is recorded.
func (s *Store) Alerts(ctx context.Context) (alerts []Alert, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		alerts = nil
		rows, err := t.tx.QueryContext(ctx, `SELECT host, job, event FROM job_alerts`)
		if err != nil {
			return fmt.Errorf("Menagerie's data: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var a Alert
			if err := rows.Scan(&a.Host, &a.Job, &a.Event); err != nil {
				return fmt.Errorf("Menagerie's data: %w", err)
			}
			alerts = append(alerts, a)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("Menagerie's data: %w", err)
		}
		return nil
	})
	return alerts, err
}

// RecordAlert records that the delivery of an alert was attempted, for a job of this process of
// the host's agent. Of a host that was removed meanwhile nothing is recorded: no agent brings
// the job again.
func (s *Store) RecordAlert(ctx context.Context, a Alert, process string) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`INSERT INTO job_alerts (host, job, process, event) SELECT name, ?, ?, ? FROM hosts WHERE name = ? ON CONFLICT DO NOTHING`, a.Job, process, a.Event, a.Host)
		return err
	})
}

// KeepJobs forgets what is recorded of a host's jobs but for those of this process of its agent,
// which knows them until it ends: their alerts, and what became of their requests. No event and
// no request of another comes again. The jobs of moves are the controller's, and their alerts stay
// as long as they do. It changes nothing for an agent whose key is not the host's
// any more.
func (s *Store) KeepJobs(ctx context.Context, host, key, process string) error {
	return s.Update(ctx, func(t *Tx) error {
		if speaks, err := t.Speaks(host, key); err != nil || !speaks {
			return err
		}
		for _, table := range []string{"job_alerts", "recorded_jobs"} {
			if _, err := t.exec(`DELETE FROM `+table+` WHERE host = ? AND process != ? AND job NOT IN (SELECT id FROM moves)`, host, process); err != nil {
				return err
			}
		}
		return nil
	})
}
