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
// work, returns the cancellation, and — the part that used to be claimed but not
// measured — does not wedge a worker or hang waiting out fills it never started. The
// hangs are the reason this is a real test rather than a cancelled-before-start one: the
// workers are mid-fill when the cancel lands, which is the only state where a send with
// nobody reading, or a wait on work that is never closed, would deadlock.
func TestRefillStopsOnACancelledContext(t *testing.T) {
	h := newHarnessWith(t, func(cfg *Config) { cfg.MaxFills = 1 }, Spec{Key: baseKey, Paused: 8})
	release := make(chan struct{})
	h.filler.block = release

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var built, failed int
	_ = failed
	var err error
	go func() {
		defer close(done)
		built, failed, err = h.pool.Refill(ctx)
	}()

	// One worker is inside the fill; cancel while it is there, then let it finish. A
	// collector that stopped reading, or a feeder waiting on a closed channel, hangs here.
	require.Eventually(t, func() bool { return len(h.filler.calls()) == 1 }, 2*time.Second, time.Millisecond)
	cancel()
	close(release)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Refill hung after its context was cancelled")
	}

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 0, built, "a cancelled pass builds nothing")
	// The one fill that was already in flight when the cancel landed reports the
	// cancellation; the seven the pass had not reached are never attempted.
	assert.LessOrEqual(t, len(h.filler.calls()), 2, "the pass stopped queueing after the cancel")
	assert.Never(t, func() bool { return len(h.filler.calls()) > 2 }, 200*time.Millisecond, 10*time.Millisecond,
		"no further fills start after the pass returned")
}
