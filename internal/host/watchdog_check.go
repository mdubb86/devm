package host

import (
	"context"
)

// Check is one structured check the state watchdog performs on each
// pass. Read expected state from cache, observe ground truth,
// compare, on drift apply the check's repair policy (which may be
// no-op), then update the cache with the final observed state.
//
// A failure about one project is logged where it happens, with that
// project, and the check goes on to the next; err is a failure of the
// whole pass, which the watchdog logs. So each failure is one record.
type Check interface {
	Name() string
	Run(ctx context.Context, cache *StateCache, gt GroundTruth) (drifted bool, err error)
}
