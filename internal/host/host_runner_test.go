package host

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The catch-up actor runs its sweep once and then keeps running: an
// actor that returned would end the daemon. Its interrupt ends the
// sweep's context and then its run.
func TestCatchUpActor_SweepsOnceAndRunsUntilInterrupted(t *testing.T) {
	sweeps := make(chan context.Context, 2)
	a := catchUpActor(context.Background(), func(ctx context.Context) { sweeps <- ctx })
	ran := make(chan error, 1)
	go func() { ran <- a.Run() }()

	var sweepCtx context.Context
	select {
	case sweepCtx = <-sweeps:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep never ran")
	}
	assert.Never(t, func() bool { return len(ran) > 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"the actor returned once its sweep was done")

	a.Interrupt(nil)
	select {
	case err := <-ran:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the actor kept running after its interrupt")
	}
	assert.Error(t, sweepCtx.Err(), "the interrupt ends the sweep's context")
	assert.Empty(t, sweeps, "the sweep ran once")
}
