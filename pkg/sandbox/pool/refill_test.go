package pool

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The async half of refill: the loop that turns "a claim took a member" into "a
// replacement is being built" without the claim waiting for it, and the first pass that
// fills an empty pool before a caller has to be told ErrEmpty.

// TestRefillEveryFillsAtStart is the first pass: a daemon that starts on empty pools
// fills them before the loop settles, so the first create after a restart is warm.
func TestRefillEveryFillsAtStart(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 2})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- h.pool.RefillEvery(ctx, time.Hour) }()

	// The first pass is immediate, whatever the interval; a long one proves the fill did
	// not come from the ticker.
	require.Eventually(t, func() bool { return h.pool.Available(baseKey)[TierPaused] == 2 },
		2*time.Second, time.Millisecond, "the loop filled the pool on its first pass")

	cancel()
	require.NoError(t, <-done, "the loop stops with its context")
}

// TestRefillEveryReactsToAClaim is the wake path: a claim that empties a pool triggers a
// refill without waiting for the interval. The interval is long enough that only the
// wake can explain the replacement.
func TestRefillEveryReactsToAClaim(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- h.pool.RefillEvery(ctx, time.Hour) }()
	require.Eventually(t, func() bool { return h.pool.Available(baseKey)[TierPaused] == 1 }, 2*time.Second, time.Millisecond)

	if _, err := h.pool.Claim(ctx, ClaimRequest{Key: baseKey, SandboxID: "sbx-1"}); err != nil {
		require.NoError(t, err)
	}
	assert.Equal(t, 0, h.pool.Available(baseKey)[TierPaused], "the claim took the one member")

	require.Eventually(t, func() bool { return h.pool.Available(baseKey)[TierPaused] == 1 },
		2*time.Second, time.Millisecond, "the wake refilled the hole without waiting an hour")

	cancel()
	require.NoError(t, <-done)
}

// TestRefillEveryRefusesANonPositiveInterval: a loop with no interval would spin, so it
// is refused rather than run.
func TestRefillEveryRefusesANonPositiveInterval(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	err := h.pool.RefillEvery(context.Background(), 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not positive")
}

// TestRefillStopsOnACancelledContext: a pass whose context is cancelled stops queueing
// work and returns the cancellation, without wedging a worker or waiting out the fills
// it has not started.
func TestRefillStopsOnACancelledContext(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 8})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	built, failed, err := h.pool.Refill(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 0, built)
	assert.Equal(t, 0, failed)
	assert.Empty(t, h.filler.calls(), "a cancelled pass queues no work")
}
