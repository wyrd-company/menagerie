// ---
// relationships:
//   implements: controller-and-agents
// ---

// Package retry repeats what its caller cannot go on without.
package retry

import (
	"context"
	"time"
)

// The pauses between two tries.
const (
	firstPause = 100 * time.Millisecond
	lastPause  = 5 * time.Second
)

// Until does something until it succeeds or ctx ends, whose error it then returns. It
// is for a look at the data and a change of it: the database can be busy, and one that
// failed says neither that something is there nor that it is not. The pauses double
// from a tenth of a second to five. failed is told of the first error.
func Until(ctx context.Context, failed func(error), do func(context.Context) error) error {
	for pause := firstPause; ; pause = min(2*pause, lastPause) {
		err := do(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if pause == firstPause {
			failed(err)
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
