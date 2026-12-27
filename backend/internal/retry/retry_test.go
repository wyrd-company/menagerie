package retry_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/retry"
)

func TestUntilItSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		busy := errors.New("the database is locked")
		var told []error
		var tries []time.Duration
		began := time.Now()
		if err := retry.Until(t.Context(), func(err error) { told = append(told, err) }, func(context.Context) error {
			tries = append(tries, time.Since(began))
			if len(tries) < 9 {
				return busy
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
		if len(told) != 1 || !errors.Is(told[0], busy) {
			t.Errorf("told %v", told)
		}
		if len(tries) != 9 || tries[0] != 0 || tries[1] != 100*time.Millisecond || tries[2] != 300*time.Millisecond || tries[8]-tries[7] != 5*time.Second {
			t.Errorf("tried after %v", tries)
		}
	})
}

func TestUntilItsContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for name, do := range map[string]func(context.Context) error{
			"between two tries": func(context.Context) error { return errors.New("busy") },
			"in a try":          func(ctx context.Context) error { <-ctx.Done(); return errors.New("interrupted") },
		} {
			ctx, end := context.WithTimeout(t.Context(), time.Minute)
			began := time.Now()
			if err := retry.Until(ctx, func(error) {}, do); !errors.Is(err, context.DeadlineExceeded) || time.Since(began) != time.Minute {
				t.Errorf("%s: %v after %s", name, err, time.Since(began))
			}
			end()
		}
	})
}
