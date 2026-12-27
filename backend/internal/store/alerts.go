// ---
// relationships:
//   implements: controller-and-agents
// ---

package store

import (
	"context"
	"slices"
)

// AlertSent says that the delivery of the alert event was attempted for a job of a
// host.
func (s *Store) AlertSent(ctx context.Context, host, job, event string) (sent bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		found, err := t.names(`SELECT event FROM job_alerts WHERE host = ? AND job = ? AND event = ?`, host, job, event)
		sent = len(found) > 0
		return err
	})
	return sent, err
}

// RecordAlert records that the delivery of the alert event was attempted for a
// job of a host.
func (s *Store) RecordAlert(ctx context.Context, host, job, event string) error {
	return s.Update(ctx, func(t *Tx) error {
		_, err := t.exec(`INSERT INTO job_alerts (host, job, event) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, host, job, event)
		return err
	})
}

// KeepAlerts forgets the alerts of a host's jobs but for those named, which its
// agent still knows. No event of another comes again.
func (s *Store) KeepAlerts(ctx context.Context, host string, jobs []string) error {
	return s.Update(ctx, func(t *Tx) error {
		alerted, err := t.names(`SELECT DISTINCT job FROM job_alerts WHERE host = ?`, host)
		if err != nil {
			return err
		}
		for _, job := range alerted {
			if slices.Contains(jobs, job) {
				continue
			}
			if _, err := t.exec(`DELETE FROM job_alerts WHERE host = ? AND job = ?`, host, job); err != nil {
				return err
			}
		}
		return nil
	})
}
