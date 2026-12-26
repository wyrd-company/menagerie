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

// RecordAlert records that the alert event is sent for a job of a host, and
// says whether it was not before.
func (s *Store) RecordAlert(ctx context.Context, host, job, event string) (first bool, err error) {
	err = s.Update(ctx, func(t *Tx) error {
		result, err := t.exec(`INSERT INTO job_alerts (host, job, event) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, host, job, event)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("Menagerie's data: %w", err)
		}
		first = n > 0
		return nil
	})
	return first && err == nil, err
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
