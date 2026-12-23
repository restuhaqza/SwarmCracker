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
// a filler that returns the same instance twice, an adopter that rekeys onto an instance
// somebody already holds, two claims for one sandbox ID, an instance with no identity, a
// rekeyed instance that must not leave its old key behind, and a stale release that must
// not take an instance from its new owner.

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

// TestLedgerRefusesAMemberWithNoInstance: an instance the ledger cannot name has no key
// to exclude a second lease with, so it is refused rather than leased. Otherwise the
// guarantee would be true only for members that happened to carry an identity.
func TestLedgerRefusesAMemberWithNoInstance(t *testing.T) {
	l := NewLedger()
	err := l.Reserve(Member{ID: "warm-1"}, ClaimRequest{SandboxID: "sbx-1"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "no instance ID")
	assert.Equal(t, 0, l.Len(), "the refused reservation holds nothing")

	// An Adopter cannot smuggle in an identity-less instance through Commit either.
	require.NoError(t, l.Reserve(Member{ID: "warm-2", InstanceID: "inst-2"}, ClaimRequest{SandboxID: "sbx-2"}))
	err = l.Commit("sbx-2", Lease{Member: Member{ID: "warm-2"}, Request: ClaimRequest{SandboxID: "sbx-2"}})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalid)
}

// TestLedgerCommitRefusesAnAdopterThatRekeysOntoATakenInstance is H3's first half: the
// Adopter may rekey, so Commit must re-check the instance it was given. An adopter that
// moves "b" onto the instance "a" holds would otherwise create the second lease the
// ledger exists to refuse.
func TestLedgerCommitRefusesAnAdopterThatRekeysOntoATakenInstance(t *testing.T) {
	l := NewLedger()
	require.NoError(t, l.Reserve(Member{ID: "w-a", InstanceID: "inst-a"}, ClaimRequest{SandboxID: "sbx-a"}))
	require.NoError(t, l.Commit("sbx-a", Lease{Member: Member{ID: "sbx-a", InstanceID: "inst-a"}, Request: ClaimRequest{SandboxID: "sbx-a"}}))

	require.NoError(t, l.Reserve(Member{ID: "w-b", InstanceID: "inst-b"}, ClaimRequest{SandboxID: "sbx-b"}))
	err := l.Commit("sbx-b", Lease{Member: Member{ID: "sbx-b", InstanceID: "inst-a"}, Request: ClaimRequest{SandboxID: "sbx-b"}})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrLeased)

	// And the refusal left nothing half-written: "a" still owns inst-a, "b" still holds
	// its own reservation on inst-b.
	a, ok := l.Lookup("sbx-a")
	require.True(t, ok)
	assert.Equal(t, "inst-a", a.Member.InstanceID)
	b, ok := l.Lookup("sbx-b")
	require.True(t, ok)
	assert.Equal(t, "inst-b", b.Member.InstanceID)
}

// TestLedgerCommitDropsTheReservedInstanceWhenTheAdopterRekeys is H3's third part: an
// Adopter that rekeys the instance must not leave the reservation's old instance key
// behind, or that instance would look held forever.
func TestLedgerCommitDropsTheReservedInstanceWhenTheAdopterRekeys(t *testing.T) {
	l := NewLedger()
	require.NoError(t, l.Reserve(Member{ID: "warm-1", InstanceID: "provisional"}, ClaimRequest{SandboxID: "sbx-1"}))
	require.NoError(t, l.Commit("sbx-1", Lease{Member: Member{ID: "sbx-1", InstanceID: "rekeyed"}, Request: ClaimRequest{SandboxID: "sbx-1"}}))

	l.mu.Lock()
	_, staleHeld := l.byInstance["provisional"]
	l.mu.Unlock()
	assert.False(t, staleHeld, "the provisional instance key is gone once the adopter rekeyed")

	// So a new claim may take the provisional instance ID, while the rekeyed one stays held.
	require.NoError(t, l.Reserve(Member{ID: "warm-2", InstanceID: "provisional"}, ClaimRequest{SandboxID: "sbx-2"}))
	err := l.Reserve(Member{ID: "warm-3", InstanceID: "rekeyed"}, ClaimRequest{SandboxID: "sbx-3"})
	require.Error(t, err, "the instance the lease actually holds is still excluded")
	assert.ErrorIs(t, err, ErrLeased)
}

// TestLedgerReleaseFreesBothKeys checks that a live release frees its sandbox and its
// instance, and that the IDs can be leased again afterwards.
func TestLedgerReleaseFreesBothKeys(t *testing.T) {
	l := NewLedger()
	m := Member{ID: "warm-1", InstanceID: "inst-1"}
	require.NoError(t, l.Reserve(m, ClaimRequest{SandboxID: "sbx-1"}))
	require.NoError(t, l.Commit("sbx-1", Lease{Member: m, Request: ClaimRequest{SandboxID: "sbx-1"}}))

	assert.True(t, l.Release("sbx-1", "inst-1"), "the holder's release ends the lease")
	assert.Equal(t, 0, l.Len())

	// The instance is free again, under a different sandbox — and the old sandbox ID is
	// free again, under a different instance.
	require.NoError(t, l.Reserve(Member{ID: "warm-2", InstanceID: "inst-1"}, ClaimRequest{SandboxID: "sbx-2"}))
	require.NoError(t, l.Reserve(Member{ID: "warm-3", InstanceID: "inst-3"}, ClaimRequest{SandboxID: "sbx-1"}))
}

// TestLedgerStaleReleaseDoesNotFreeTheNewLease is H3's fourth part: a sandbox ID may be
// leased again, so a late release of the *old* lease must be refused rather than taking
// the new holder's instance away.
func TestLedgerStaleReleaseDoesNotFreeTheNewLease(t *testing.T) {
	l := NewLedger()
	old := Member{ID: "warm-old", InstanceID: "inst-old"}
	require.NoError(t, l.Reserve(old, ClaimRequest{SandboxID: "sbx-1"}))
	require.NoError(t, l.Commit("sbx-1", Lease{Member: old, Request: ClaimRequest{SandboxID: "sbx-1"}}))
	require.True(t, l.Release("sbx-1", "inst-old"))

	// The ID is leased again, to a different instance.
	fresh := Member{ID: "warm-new", InstanceID: "inst-new"}
	require.NoError(t, l.Reserve(fresh, ClaimRequest{SandboxID: "sbx-1"}))
	require.NoError(t, l.Commit("sbx-1", Lease{Member: fresh, Request: ClaimRequest{SandboxID: "sbx-1"}}))

	// The stale release names the old instance, so it must be refused and free nothing.
	assert.False(t, l.Release("sbx-1", "inst-old"), "an old lease cannot release the new one")
	lease, ok := l.Lookup("sbx-1")
	require.True(t, ok, "the new lease is still live")
	assert.Equal(t, "inst-new", lease.Member.InstanceID)

	// Releasing the same live lease twice frees it once and then reports the second as stale.
	assert.True(t, l.Release("sbx-1", "inst-new"))
	assert.False(t, l.Release("sbx-1", "inst-new"), "a second release is stale, not a silent success")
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
// hands the same instance to two members must not produce two leases on it.
//
// The duplicate is DISCARDED, not put back. Putting it back would be worse than the bug
// it was meant to fix: the pool is a stack, so the next claim would take the same
// unleaseable member, be refused for the same reason, and never return ErrEmpty — a
// caller would never learn to fall back to a cold create.
func TestClaimRefusesAMisbehavingFiller(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 2})
	ctx := context.Background()

	lease1, err := fillAndClaim(t, h, "sbx-1")
	require.NoError(t, err)

	// Put a member in the pool that carries instance 1's identity, as a filler reusing an
	// instance ID would.
	h.pool.mu.Lock()
	h.pool.pools[baseKey].paused = append(h.pool.pools[baseKey].paused, Member{
		Key: baseKey, Tier: TierPaused, ID: "warm-dup", InstanceID: lease1.Member.InstanceID,
		NetNS: "netns-dup", Disk: "/disks/dup.ext4",
	})
	h.pool.mu.Unlock()

	_, err = h.pool.Claim(ctx, ClaimRequest{Key: baseKey, SandboxID: "sbx-2"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrLeased, "the same instance cannot be on two leases")

	_, held := h.pool.Lease("sbx-2")
	assert.False(t, held, "a refused claim holds no lease")
	lease, held := h.pool.Lease("sbx-1")
	require.True(t, held)
	assert.Equal(t, lease1.Member.InstanceID, lease.Member.InstanceID)

	// The duplicate left the pool AND was freed, rather than being parked where the next
	// claim would hit it again.
	assert.Equal(t, 0, h.pool.Available(baseKey)[TierPaused], "the refused member is not back in the pool")
	freed := h.discarder.all()
	require.Len(t, freed, 1, "the refused member is freed, not dropped")
	assert.Equal(t, "warm-dup", freed[0].ID)

	// And the pool now answers ErrEmpty, which is what lets a caller fall back to a cold
	// create. This is the half the old test got wrong.
	_, err = h.pool.Claim(ctx, ClaimRequest{Key: baseKey, SandboxID: "sbx-3"})
	assert.ErrorIs(t, err, ErrEmpty)
}

// TestClaimRefusesASandboxAlreadyLeased: claiming an ID that already has a lease is
// refused, because the second claim would rekey an instance the first is still using.
// The member it would have taken stays warm in the pool: a repeated claim is not a
// reason to drain and rebuild a healthy member.
func TestClaimRefusesASandboxAlreadyLeased(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 2})
	_, err := fillAndClaim(t, h, "sbx-1")
	require.NoError(t, err)
	require.NoError(t, fill(t, h, baseKey, TierPaused))

	_, err = h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: "sbx-1"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrLeased)
	assert.Equal(t, 1, h.pool.Available(baseKey)[TierPaused], "the healthy member stays in the pool")
	assert.Empty(t, h.discarder.all(), "and is not discarded for a duplicate claim")

	// The same member still serves a claim for a different sandbox.
	lease, err := h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: "sbx-2"})
	require.NoError(t, err)
	assert.Equal(t, TierPaused, lease.Member.Tier)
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

// TestADiscardFailureIsReportedNotSwallowed: a member that could not be freed is a leak
// nothing else names, so the caller that asked for the lease must hear about it rather
// than read a success.
func TestADiscardFailureIsReportedNotSwallowed(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	h.discarder.failWith = errors.New("the namespace is still busy")

	lease, err := fillAndClaim(t, h, "sbx-1")
	require.NoError(t, err, "the lease itself succeeded")

	err = h.pool.Release(context.Background(), lease)
	require.Error(t, err, "the free failed, so the release reports it")
	assert.Contains(t, err.Error(), "still busy")
}

// TestDiscardUsesAContextThatOutlivesTheCaller is H4: the commonest reason an Adopt fails
// is that the caller's context died, and freeing the instance with that same dead context
// would leak the VM, the netns and the disk. The discard must not inherit the cancellation.
func TestDiscardUsesAContextThatOutlivesTheCaller(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	// The discarder refuses to work on a cancelled context, exactly as a real one that
	// dials a socket or shells out to the jailer would.
	h.discarder.refuseCancelled = true

	require.NoError(t, fill(t, h, baseKey, TierPaused))
	ctx, cancel := context.WithCancel(context.Background())

	h.adopter.failWith = errors.New("the network refused the policy")
	cancel() // the caller is gone before the adoption returns

	_, err := h.pool.Claim(ctx, ClaimRequest{Key: baseKey, SandboxID: "sbx-1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the network refused the policy")

	freed := h.discarder.all()
	require.Len(t, freed, 1, "the member was freed despite the caller's context being dead")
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
	var collisions []string
	for i := 0; i < claimants; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sandbox := "sbx-" + itoa(int64(i))
			lease, err := h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: sandbox})
			if err != nil {
				// A loser gets ErrEmpty or ErrLeased; it never shares an instance.
				mu.Lock()
				defer mu.Unlock()
				if !errors.Is(err, ErrEmpty) && !errors.Is(err, ErrLeased) {
					collisions = append(collisions, "unexpected error: "+err.Error())
				}
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if prev, ok := instances[lease.Member.InstanceID]; ok {
				collisions = append(collisions, "instance "+lease.Member.InstanceID+" leased to "+prev+" and "+sandbox)
			}
			instances[lease.Member.InstanceID] = sandbox
		}(i)
	}
	wg.Wait()

	// Collected and asserted here, on the test's own goroutine: require/t.Fatalf inside a
	// goroutine is invalid because FailNow only ends the goroutine that calls it.
	assert.Empty(t, collisions, "no instance was leased twice")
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
