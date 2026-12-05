package pool

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SBX-061: the lease protocol and its one hard guarantee. These tests attack the
// guarantee directly rather than trusting that taking a member out of a slice is enough:
// a filler that returns the same instance twice, two claims for one sandbox ID, and a
// released lease that has to let its keys go again.

// TestLedgerRefusesTwoLeasesOnOneInstance is the promise in isolation: the second claim
// on an instance the first already holds is refused, whatever sandbox it names.
func TestLedgerRefusesTwoLeasesOnOneInstance(t *testing.T) {
	l := NewLedger()
	m := Member{ID: "warm-1", InstanceID: "inst-1"}

	require.NoError(t, l.Reserve(m, ClaimRequest{SandboxID: "sbx-1"}))
	err := l.Reserve(m, ClaimRequest{SandboxID: "sbx-2"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrLeased)
	assert.Contains(t, err.Error(), "inst-1")
	assert.Contains(t, err.Error(), "sbx-1", "the refusal names the sandbox that holds it")

	assert.Equal(t, 1, l.Len())
}

// TestLedgerRefusesASandboxASecondLease is the other key: one sandbox has one lease, so
// two claims for one ID cannot rekey two instances to the same owner.
func TestLedgerRefusesASandboxASecondLease(t *testing.T) {
	l := NewLedger()
	require.NoError(t, l.Reserve(Member{ID: "warm-1", InstanceID: "inst-1"}, ClaimRequest{SandboxID: "sbx-1"}))

	err := l.Reserve(Member{ID: "warm-2", InstanceID: "inst-2"}, ClaimRequest{SandboxID: "sbx-1"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrLeased)
	assert.Contains(t, err.Error(), "sbx-1")
}

// TestLedgerReleaseFreesBothKeys checks that a lease that ends lets its sandbox and its
// instance be leased again, and that a release is idempotent.
func TestLedgerReleaseFreesBothKeys(t *testing.T) {
	l := NewLedger()
	m := Member{ID: "warm-1", InstanceID: "inst-1"}
	require.NoError(t, l.Reserve(m, ClaimRequest{SandboxID: "sbx-1"}))
	require.NoError(t, l.Commit("sbx-1", Lease{Member: m, Request: ClaimRequest{SandboxID: "sbx-1"}}))

	l.Release("sbx-1")
	l.Release("sbx-1") // idempotent: the cleanup path must not error on a double cleanup
	assert.Equal(t, 0, l.Len())

	// The instance is free again, under a different sandbox — and the old sandbox ID is
	// free again, under a different instance.
	require.NoError(t, l.Reserve(Member{ID: "warm-2", InstanceID: "inst-1"}, ClaimRequest{SandboxID: "sbx-2"}))
	require.NoError(t, l.Reserve(Member{ID: "warm-3", InstanceID: "inst-3"}, ClaimRequest{SandboxID: "sbx-1"}))
}

// TestLedgerCommitRequiresAReservation: a commit is the second half of a reserve, and a
// commit with no reservation is a caller that skipped the protocol.
func TestLedgerCommitRequiresAReservation(t *testing.T) {
	l := NewLedger()
	err := l.Commit("sbx-1", Lease{Member: Member{ID: "warm-1", InstanceID: "inst-1"}})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrLeased)
}

// TestClaimRefusesAMisbehavingFiller is the guarantee through the pool: a filler that
// hands the same instance to two members must not produce two leases on it. The second
// claim is refused and the duplicate member goes back to the pool rather than being
// silently dropped.
func TestClaimRefusesAMisbehavingFiller(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 2})
	ctx := context.Background()

	lease1, err := fillAndClaim(t, h, "sbx-1")
	require.NoError(t, err)

	// Force the next fill to reuse instance 1's identity, however the fake produced it.
	h.filler.mu.Lock()
	reused := Member{ID: "warm-dup", InstanceID: lease1.Member.InstanceID, NetNS: "netns-dup", Disk: "/disks/dup.ext4"}
	h.pool.mu.Lock()
	h.pool.pools[baseKey].paused = append(h.pool.pools[baseKey].paused, Member{
		Key: baseKey, Tier: TierPaused, ID: reused.ID, InstanceID: reused.InstanceID, NetNS: reused.NetNS, Disk: reused.Disk,
	})
	h.pool.mu.Unlock()
	h.filler.mu.Unlock()

	_, err = h.pool.Claim(ctx, ClaimRequest{Key: baseKey, SandboxID: "sbx-2"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrLeased, "the same instance cannot be on two leases")

	_, held := h.pool.Lease("sbx-2")
	assert.False(t, held, "a refused claim holds no lease")
	lease, held := h.pool.Lease("sbx-1")
	require.True(t, held)
	assert.Equal(t, lease1.Member.InstanceID, lease.Member.InstanceID)
	assert.Equal(t, 1, h.pool.Available(baseKey)[TierPaused], "the duplicate member went back, it was not adopted")
}

// TestClaimRefusesASandboxAlreadyLeased: claiming an ID that already has a lease is
// refused, because the second claim would rekey an instance the first is still using.
func TestClaimRefusesASandboxAlreadyLeased(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 2})
	_, err := fillAndClaim(t, h, "sbx-1")
	require.NoError(t, err)
	require.NoError(t, fill(t, h, baseKey, TierPaused))

	_, err = h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: "sbx-1"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrLeased)
	assert.Equal(t, 1, h.pool.Available(baseKey)[TierPaused], "the second member went back to the pool")
}

// TestLedgerSandboxesAreSorted: the live-lease IDs come back in order, so a caller can
// diff two reads instead of comparing sets.
func TestLedgerSandboxesAreSorted(t *testing.T) {
	l := NewLedger()
	for _, id := range []string{"sbx-3", "sbx-1", "sbx-2"} {
		require.NoError(t, l.Reserve(Member{ID: "w-" + id, InstanceID: "i-" + id}, ClaimRequest{SandboxID: id}))
	}
	assert.Equal(t, []string{"sbx-1", "sbx-2", "sbx-3"}, l.Sandboxes())
}

// TestADiscardFailureDoesNotFailTheLease: a member that could not be freed is a leak to
// log, not a second error to hand a caller who has no way to act on it.
func TestADiscardFailureDoesNotFailTheLease(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	h.discarder.failWith = errors.New("the namespace is still busy")

	lease, err := fillAndClaim(t, h, "sbx-1")
	require.NoError(t, err, "the lease succeeded; only the freeing of the old member failed")

	// Releasing the lease reports the discarder's failure to its caller, because there
	// the caller asked for the freeing and can retry it.
	err = h.pool.Release(context.Background(), lease)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "still busy")
}

// TestClaimUnderConcurrencyHoldsOneLeasePerInstance is the same guarantee under load:
// many goroutines claiming at once over a pool of distinct members each get their own
// instance, and the ledger agrees with what the pool handed out.
func TestClaimUnderConcurrencyHoldsOneLeasePerInstance(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 12})
	for i := 0; i < 12; i++ {
		require.NoError(t, fill(t, h, baseKey, TierPaused))
	}

	const claimants = 48
	var wg sync.WaitGroup
	var mu sync.Mutex
	instances := map[string]string{} // instance -> sandbox
	for i := 0; i < claimants; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sandbox := "sbx-" + itoa(int64(i))
			lease, err := h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: sandbox})
			if err != nil {
				require.ErrorIs(t, err, ErrEmpty)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if prev, ok := instances[lease.Member.InstanceID]; ok {
				t.Errorf("instance %s leased to %s and %s", lease.Member.InstanceID, prev, sandbox)
			}
			instances[lease.Member.InstanceID] = sandbox
		}(i)
	}
	wg.Wait()

	assert.Len(t, instances, 12)
	assert.Equal(t, 12, h.pool.leases.Len(), "the ledger holds one lease per instance handed out")
}

// fillAndClaim is the ordinary path through a test: build one member, claim it.
func fillAndClaim(t *testing.T, h *harness, sandbox string) (Lease, error) {
	t.Helper()
	if err := fill(t, h, baseKey, TierPaused); err != nil {
		return Lease{}, err
	}
	return h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: sandbox})
}
