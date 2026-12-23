package pool

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Finding 9: a failed cleanup is reported and retained for retry, and the ledger keeps
// the lease until the discard actually succeeds.
func TestReleaseKeepsTheLeaseUntilDiscardSucceeds(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	lease, err := fillAndClaim(t, h, "sbx-1")
	require.NoError(t, err)

	h.discarder.failWith = errors.New("the namespace is still busy")
	err = h.pool.Release(context.Background(), lease)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "still busy")

	_, stillHeld := h.pool.Lease("sbx-1")
	assert.True(t, stillHeld, "the lease is retained while its cleanup is outstanding")

	// The retry is the same Release call, and now it succeeds because the transient
	// failure is gone.
	h.discarder.failWith = nil
	require.NoError(t, h.pool.Release(context.Background(), lease))
	_, stillHeld = h.pool.Lease("sbx-1")
	assert.False(t, stillHeld)
	assert.Len(t, h.discarder.all(), 1, "the member is freed exactly once")
}

func TestFailedReleaseCleanupIsRetriedByRefill(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	lease, err := fillAndClaim(t, h, "sbx-1")
	require.NoError(t, err)

	h.discarder.failWith = errors.New("the disk is still busy")
	require.Error(t, h.pool.Release(context.Background(), lease))

	// No caller retries the lease: the background pass still finds and finishes the
	// cleanup it retained.
	h.discarder.failWith = nil
	_, _, err = h.pool.Refill(context.Background())
	require.NoError(t, err)
	_, stillHeld := h.pool.Lease("sbx-1")
	assert.False(t, stillHeld, "the retried cleanup releases the retained lease")
	assert.Len(t, h.discarder.all(), 1)
}

// Finding 9: the Adopt failure path discards before releasing the lease, reports a failed
// discard instead of swallowing it, and retries it later.
func TestClaimAdoptFailureReportsAndRetriesAFailedDiscard(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	require.NoError(t, fill(t, h, baseKey, TierPaused))
	h.adopter.failWith = errors.New("adopt boom")
	h.discarder.failWith = errors.New("discard boom")

	_, err := h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: "sbx-1"})
	require.Error(t, err)
	assert.ErrorContains(t, err, "adopt boom")
	assert.ErrorContains(t, err, "discard boom",
		"the failed discard is part of the error the caller sees")

	_, stillHeld := h.pool.Lease("sbx-1")
	assert.True(t, stillHeld, "the reservation stays until the member is really freed")

	h.discarder.failWith = nil
	_, _, err = h.pool.Refill(context.Background())
	require.NoError(t, err)
	_, stillHeld = h.pool.Lease("sbx-1")
	assert.False(t, stillHeld, "the retried cleanup releases the reservation")
	assert.Len(t, h.discarder.all(), 1)
}

// Finding 9: the Reserve failure path also reports a failed discard rather than dropping
// the healthy member's cleanup error.
func TestClaimReserveFailureReportsAFailedDiscard(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 2})
	lease1, err := fillAndClaim(t, h, "sbx-1")
	require.NoError(t, err)

	h.pool.mu.Lock()
	h.pool.pools[baseKey].paused = append(h.pool.pools[baseKey].paused, Member{
		Key: baseKey, Tier: TierPaused, ID: "warm-dup", InstanceID: lease1.Member.InstanceID,
	})
	h.pool.mu.Unlock()
	h.discarder.failWith = errors.New("discard boom")

	_, err = h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: "sbx-2"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrLeased)
	assert.ErrorContains(t, err, "discard boom")

	h.discarder.failWith = nil
	_, _, err = h.pool.Refill(context.Background())
	require.NoError(t, err)
	freed := h.discarder.all()
	require.Len(t, freed, 1)
	assert.Equal(t, "warm-dup", freed[0].ID)
}

// revertingAdopter is a fake adopter that records whether the pool rolled back the
// sandbox record after a Commit that could not finish.
type revertingAdopter struct {
	*fakeAdopter
	mu        sync.Mutex
	reverted  []string
	revertErr error
}

func (a *revertingAdopter) Revert(_ context.Context, _ Member, req ClaimRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reverted = append(a.reverted, req.SandboxID)
	return a.revertErr
}

// Finding 9: a Commit failure after Adopt wrote the ready record rolls that record back,
// instead of discarding the VM and leaving a ready record pointing at it.
func TestCommitFailureRevertsTheAdoptedSandbox(t *testing.T) {
	fake := &fakeAdopter{rekeyTo: "inst-already-held"}
	h := newHarnessWith(t, func(cfg *Config) {
		cfg.Adopter = &revertingAdopter{fakeAdopter: fake}
	}, Spec{Key: baseKey, Paused: 1})

	h.pool.leases.mu.Lock()
	h.pool.leases.bySandbox["other"] = Lease{Member: Member{ID: "other", InstanceID: "inst-already-held"}}
	h.pool.leases.byInstance["inst-already-held"] = "other"
	h.pool.leases.mu.Unlock()

	require.NoError(t, fill(t, h, baseKey, TierPaused))
	_, err := h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: "sbx-1"})
	require.ErrorIs(t, err, ErrLeased)

	adopter := h.pool.cfg.Adopter.(*revertingAdopter)
	adopter.mu.Lock()
	reverted := append([]string(nil), adopter.reverted...)
	adopter.mu.Unlock()
	assert.Equal(t, []string{"sbx-1"}, reverted,
		"the pool rolls back the sandbox record after a failed commit")
	assert.Len(t, h.discarder.all(), 1, "and the member is still freed")
}
