package pool

import (
	"context"
	"errors"
	"sync"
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

// The H6 tests: a fill is admitted before it runs, and the two tier rules that make the
// admission meaningful. They use a fake Reserver rather than pkg/sandbox's quota, because
// the subject here is the pool's ordering — Reserve before Fill, release on every path
// that does not end with the member counted — not the quota arithmetic, which
// pkg/sandbox's own tests cover.

// fakeReserver admits fills up to a memory budget, like a node's quota does.
type fakeReserver struct {
	mu       sync.Mutex
	budget   int64 // MiB the node has for running fills
	used     int64
	reserved []Key
	released int
}

func (r *fakeReserver) Reserve(_ context.Context, key Key, tier Tier) (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if tier != TierRunning {
		// A paused member holds a memory image on disk, not RAM: nothing to reserve.
		r.reserved = append(r.reserved, key)
		return func() {}, nil
	}
	if r.used+int64(key.MemoryMB) > r.budget {
		return nil, ErrBudget
	}
	r.used += int64(key.MemoryMB)
	r.reserved = append(r.reserved, key)
	return func() {
		r.mu.Lock()
		r.used -= int64(key.MemoryMB)
		r.released++
		r.mu.Unlock()
	}, nil
}

// ErrBudget is the fake's refusal, standing in for a node's quota_exceeded.
var ErrBudget = errors.New("fake: over budget")

// TestAWarmFillIsAdmittedBeforeItRuns is H6: a fill the node cannot afford must not build
// a member. Without Reserve-before-Fill, the member is invisible until it finishes, and a
// create admitted during the boot is followed by the member landing — an overcommit of
// exactly one member.
func TestAWarmFillIsAdmittedBeforeItRuns(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Running: 3})
	h.pool.cfg.Reserver = &fakeReserver{budget: 1024} // two 512 MiB members

	built, failed, err := h.pool.Refill(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, built, "only the members the node can afford are built")
	assert.Equal(t, 1, failed, "the third fill is refused, and reported rather than retried in place")
	assert.Equal(t, 2, h.pool.Available(baseKey)[TierRunning])
	assert.Len(t, h.filler.calls(), 2, "the refused fill never reached the filler: no VM was booted for it")
}

// TestAnAdmittedFillKeepsItsReservation is the other half: a member the pool keeps must
// not release its reservation, because the pool's own count replaces it. Releasing it
// would give the memory back while the member still holds it.
func TestAnAdmittedFillKeepsItsReservation(t *testing.T) {
	r := &fakeReserver{budget: 1024}
	h := newHarness(t, Spec{Key: baseKey, Running: 2})
	h.pool.cfg.Reserver = r

	built, _, err := h.pool.Refill(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, built)
	assert.Equal(t, int64(1024), r.used, "the two admitted members still hold their reservation")
	assert.Equal(t, 0, r.released, "and nothing was given back")
}

// TestADiscardedFillReleasesItsReservation: a member that could not be kept must give its
// reservation back, or the memory it was never allowed to hold stays spent.
func TestADiscardedFillReleasesItsReservation(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Running: 1})
	r := &fakeReserver{budget: 1024}
	h.pool.cfg.Reserver = r
	gate := make(chan struct{})
	h.filler.block = gate

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = h.pool.Refill(context.Background())
	}()
	require.Eventually(t, func() bool { return len(h.filler.calls()) == 1 }, 2*time.Second, time.Millisecond)
	// Fill the slot behind the fill's back, so the member it builds must be discarded.
	h.pool.mu.Lock()
	h.pool.pools[baseKey].running = append(h.pool.pools[baseKey].running, Member{
		Key: baseKey, Tier: TierRunning, ID: "took-the-slot", InstanceID: "inst-slot",
	})
	h.pool.mu.Unlock()
	close(gate)
	<-done

	assert.Equal(t, 1, r.released, "the discarded member's reservation was released")
	assert.Equal(t, int64(0), r.used, "the member was never kept, so the memory it was reserved against is free again")
	assert.Len(t, h.discarder.all(), 1)
}

// TestAPausedFillTakesNoBudget is the tier rule: a paused member is a memory image on
// disk, so a full node still fills its paused pool. A budget of zero admits every paused
// fill, which is what lets the cheap tier exist at all.
func TestAPausedFillTakesNoBudget(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 3})
	r := &fakeReserver{budget: 0}
	h.pool.cfg.Reserver = r

	built, failed, err := h.pool.Refill(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 3, built, "a node with no spare RAM still keeps its paused tier")
	assert.Equal(t, 0, failed)
	assert.Equal(t, int64(0), r.used)
}
