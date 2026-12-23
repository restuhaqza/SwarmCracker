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

// Finding 1: the fill hold is what HeldMemoryMB counts while no member exists yet, and
// its release is idempotent and a no-op for the paused tier.
func TestHoldFillMemoryIsCountedInHeldMemoryMB(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Running: 1})
	assert.Equal(t, int64(0), h.pool.HeldMemoryMB())

	release := h.pool.HoldFillMemory(baseKey, TierRunning)
	assert.Equal(t, int64(baseKey.MemoryMB), h.pool.HeldMemoryMB(), "the running fill is counted before it boots")
	release()
	assert.Equal(t, int64(0), h.pool.HeldMemoryMB(), "the hold is released once the member or discard settles")
	release()
	assert.Equal(t, int64(0), h.pool.HeldMemoryMB(), "a second release does not subtract again")

	paused := h.pool.HoldFillMemory(baseKey, TierPaused)
	assert.Equal(t, int64(0), h.pool.HeldMemoryMB(), "a paused fill holds no RAM")
	paused()
}

// Finding 8: pool member identities include both the provisional member ID and the
// instance ID, so ID allocation can refuse either.
func TestPoolMemberIDsListsMemberIdentities(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1, Running: 1})
	require.NoError(t, fill(t, h, baseKey, TierPaused))
	require.NoError(t, fill(t, h, baseKey, TierRunning))
	ids := h.pool.MemberIDs()
	assert.ElementsMatch(t, []string{"warm-1", "inst-1", "warm-2", "inst-2"}, ids)

	assert.Nil(t, memberIDs(Member{}))
	assert.Equal(t, []string{"id-only"}, memberIDs(Member{ID: "id-only"}))
	assert.Equal(t, []string{"inst-only"}, memberIDs(Member{InstanceID: "inst-only"}))
	assert.Equal(t, []string{"same"}, memberIDs(Member{ID: "same", InstanceID: "same"}))
	assert.Equal(t, []string{"id", "inst"}, memberIDs(Member{ID: "id", InstanceID: "inst"}))
}

// Finding 11: reserved memory is looked up by the claim's own sandbox, and a paused
// reservation contributes nothing.
func TestReservedMemoryForIsScopedToItsOwnSandbox(t *testing.T) {
	l := NewLedger()
	running := Member{ID: "run", InstanceID: "inst-run", Key: Key{MemoryMB: 256}, Tier: TierRunning}
	paused := Member{ID: "paused", InstanceID: "inst-paused", Key: Key{MemoryMB: 512}, Tier: TierPaused}
	require.NoError(t, l.Reserve(running, ClaimRequest{SandboxID: "sbx-run"}))
	require.NoError(t, l.Reserve(paused, ClaimRequest{SandboxID: "sbx-paused"}))

	assert.Equal(t, int64(256), l.ReservedMemoryFor("sbx-run"))
	assert.Equal(t, int64(0), l.ReservedMemoryFor("sbx-paused"), "a paused reservation holds no RAM")
	assert.Equal(t, int64(0), l.ReservedMemoryFor("sbx-missing"))

	h := newHarness(t, Spec{Key: baseKey, Running: 1})
	h.pool.leases = l
	assert.Equal(t, int64(256), h.pool.ReservedMemoryFor("sbx-run"))
}

// Finding 10: teardown releases only the lease whose instance matches, and a repeat is
// idempotent.
func TestReleaseSandboxReleasesOnlyMatchingLease(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	lease, err := fillAndClaim(t, h, "sbx-1")
	require.NoError(t, err)

	require.NoError(t, h.pool.ReleaseSandbox(context.Background(), "sbx-1", "inst-wrong"))
	_, still := h.pool.Lease("sbx-1")
	assert.True(t, still, "a different instance identity does not release this lease")
	assert.Empty(t, h.discarder.all())

	require.NoError(t, h.pool.ReleaseSandbox(context.Background(), "sbx-1", lease.Member.InstanceID))
	_, still = h.pool.Lease("sbx-1")
	assert.False(t, still)
	assert.Len(t, h.discarder.all(), 1)

	require.NoError(t, h.pool.ReleaseSandbox(context.Background(), "sbx-1", lease.Member.InstanceID),
		"a retried teardown release is idempotent")
	assert.Len(t, h.discarder.all(), 1)
}

// Finding 9: a failed Revert keeps the cleanup queued and retries the revert before
// discarding the member and releasing the reservation.
func TestCommitFailureRetriesAFailedRevertBeforeDiscarding(t *testing.T) {
	fake := &fakeAdopter{rekeyTo: "inst-already-held"}
	adopter := &revertingAdopter{fakeAdopter: fake, revertErr: errors.New("revert boom")}
	h := newHarnessWith(t, func(cfg *Config) { cfg.Adopter = adopter }, Spec{Key: baseKey, Paused: 1})

	h.pool.leases.mu.Lock()
	h.pool.leases.bySandbox["other"] = Lease{Member: Member{ID: "other", InstanceID: "inst-already-held"}}
	h.pool.leases.byInstance["inst-already-held"] = "other"
	h.pool.leases.mu.Unlock()

	require.NoError(t, fill(t, h, baseKey, TierPaused))
	_, err := h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: "sbx-1"})
	require.Error(t, err)
	assert.ErrorContains(t, err, "revert boom")
	assert.Empty(t, h.discarder.all(), "the member waits for its rollback to succeed")

	adopter.mu.Lock()
	adopter.revertErr = nil
	adopter.mu.Unlock()

	_, _, err = h.pool.Refill(context.Background())
	require.NoError(t, err)
	assert.Len(t, h.discarder.all(), 1, "the retry discards after the revert succeeds")
	_, still := h.pool.Lease("sbx-1")
	assert.False(t, still, "and releases the reservation")
}

// Finding 9: a retained cleanup that still fails stays queued instead of being dropped.
func TestRetryCleanupsKeepsATaskThatStillFails(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	lease, err := fillAndClaim(t, h, "sbx-1")
	require.NoError(t, err)
	h.discarder.failWith = errors.New("still busy")
	require.Error(t, h.pool.Release(context.Background(), lease))

	_, _, err = h.pool.Refill(context.Background())
	require.NoError(t, err, "a failed retry is logged, not returned as a refill error")
	_, still := h.pool.Lease("sbx-1")
	assert.True(t, still, "the lease stays held while cleanup is still failing")

	h.discarder.failWith = nil
	_, _, err = h.pool.Refill(context.Background())
	require.NoError(t, err)
	_, still = h.pool.Lease("sbx-1")
	assert.False(t, still)
	assert.Len(t, h.discarder.all(), 1)
}

// blockingDiscarder holds every Discard inside the call, so a test can prove only one
// release path reaches it at a time.
type blockingDiscarder struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	gate    chan struct{}
}

func (d *blockingDiscarder) Discard(context.Context, Member) error {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	select {
	case d.entered <- struct{}{}:
	default:
	}
	<-d.gate
	return nil
}

func (d *blockingDiscarder) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

// Finding 1 of the second review: Release, ReleaseSandbox and retained cleanup share one
// release mark, so two concurrent callers for the same lease discard the member once and
// the loser does not free the instance again.
func TestConcurrentReleaseDiscardsAMemberOnce(t *testing.T) {
	cases := []struct {
		name     string
		second   func(*harness, Lease) error
		secondIs error
	}{
		{
			name: "Release twice",
			second: func(h *harness, lease Lease) error {
				return h.pool.Release(context.Background(), lease)
			},
			secondIs: ErrStaleLease,
		},
		{
			name: "ReleaseSandbox racing Release",
			second: func(h *harness, lease Lease) error {
				return h.pool.ReleaseSandbox(context.Background(), "sbx-1", lease.Member.InstanceID)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Spec{Key: baseKey, Paused: 1})
			lease, err := fillAndClaim(t, h, "sbx-1")
			require.NoError(t, err)

			blocker := &blockingDiscarder{entered: make(chan struct{}, 4), gate: make(chan struct{})}
			h.pool.cfg.Discarder = blocker

			firstCh := make(chan error, 1)
			go func() { firstCh <- h.pool.Release(context.Background(), lease) }()
			select {
			case <-blocker.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the first Release never reached Discard")
			}

			secondCh := make(chan error, 1)
			go func() { secondCh <- tc.second(h, lease) }()

			var secondErr error
			duplicate, timedOut := false, false
			select {
			case secondErr = <-secondCh:
			case <-blocker.entered:
				duplicate = true
			case <-time.After(5 * time.Second):
				timedOut = true
			}
			close(blocker.gate)
			firstErr := <-firstCh
			if duplicate || timedOut {
				secondErr = <-secondCh
			}

			assert.False(t, duplicate, "a second release path reached Discard while the first was in flight")
			assert.False(t, timedOut, "the second release path did not finish")
			if tc.secondIs != nil {
				assert.ErrorIs(t, secondErr, tc.secondIs)
			} else {
				assert.NoError(t, secondErr)
			}
			require.NoError(t, firstErr)
			assert.Equal(t, 1, blocker.count(), "the member is discarded exactly once")
			_, held := h.pool.Lease("sbx-1")
			assert.False(t, held)
		})
	}
}

// Finding 5 of the second review: a padded sandbox ID is one identity across the lease,
// the adopter, admission and teardown, so Claim stores the trimmed key and the lease can
// be released and credited under the name its caller later uses.
func TestClaimNormalizesSandboxIDWhitespace(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Running: 1})
	require.NoError(t, fill(t, h, baseKey, TierRunning))

	var reservedDuringClaim int64
	h.adopter.probe = func() {
		reservedDuringClaim = h.pool.ReservedMemoryFor("sbx-padded")
	}
	lease, err := h.pool.Claim(context.Background(), ClaimRequest{
		Key: baseKey, SandboxID: "  sbx-padded  ",
	})
	require.NoError(t, err)
	assert.Equal(t, "sbx-padded", lease.Request.SandboxID)

	_, held := h.pool.Lease("sbx-padded")
	assert.True(t, held, "the lease is stored under the trimmed sandbox ID")
	assert.Equal(t, int64(baseKey.MemoryMB), reservedDuringClaim,
		"the reservation is credited to the same trimmed sandbox ID")

	require.NoError(t, h.pool.ReleaseSandbox(context.Background(), "sbx-padded", lease.Member.InstanceID))
	_, held = h.pool.Lease("sbx-padded")
	assert.False(t, held, "teardown releases the lease under its trimmed ID")
	assert.Len(t, h.discarder.all(), 1)
}
