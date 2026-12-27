// ---
// relationships:
//   implements: controller-and-agents
// ---

package store

import (
	"context"
	"fmt"
	"slices"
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

// RecordAlert records that the delivery of an alert was attempted.
func (s *Store) RecordAlert(ctx context.Context, a Alert) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`INSERT INTO job_alerts (host, job, event) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, a.Host, a.Job, a.Event)
		return err
	})
}

// KeepJobs forgets what is recorded of a host's jobs but for those named, which its
// agent still knows: their alerts, and what became of their requests. No event and no
// request of another comes again.
func (s *Store) KeepJobs(ctx context.Context, host string, jobs []string) error {
	return s.Update(ctx, func(t *Tx) error {
		recorded, err := t.names(`SELECT job FROM job_alerts WHERE host = ? UNION SELECT job FROM recorded_jobs WHERE host = ?`, host, host)
		if err != nil {
			return err
		}
		for _, job := range recorded {
			if slices.Contains(jobs, job) {
				continue
			}
			for _, table := range []string{"job_alerts", "recorded_jobs"} {
				if _, err := t.exec(`DELETE FROM `+table+` WHERE host = ? AND job = ?`, host, job); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
