package sandbox

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/restuhaqza/swarmcracker/pkg/sandbox/pool"
)

// SBX-063: the node's warm pool is memory the scheduler must not be promised twice.
//
// The bug this closes is a double-booking that only shows up on a busy node: the pool
// boots members nobody has leased, admission counts only the sandboxes it can see in the
// record store, so the pool and a create are both told the same RAM is theirs. The node
// then runs out under the sum of two promises, and it happens exactly when the node is
// near capacity — the case the limit exists for.
//
// The tests below are written as the same node twice, differing only in whether it has a
// pool, so the pool's share is the only variable: the pool-less node admits the create,
// the pooled node refuses it, and the refusal says which part is the pool's.

// countingPool is a WarmPool whose memory a test sets, so admission is tested without a
// real pool (which would need a Filler, an Adopter and a Discarder).
type countingPool struct {
	mu  sync.Mutex
	mib int64
}

func (p *countingPool) HeldMemoryMB() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mib
}

func (p *countingPool) set(mib int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mib = mib
}

// TestWarmPoolMemoryIsCountedAgainstTheNode is the fix: a create that would fit an empty
// node is refused when the pool is holding the memory, and refused for the pool's reason.
func TestWarmPoolMemoryIsCountedAgainstTheNode(t *testing.T) {
	// The fixture's sandboxes are 256 MiB each and the node's limit below is 512 MiB.
	pool := &countingPool{mib: 256}
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
		cfg.WarmPool = pool
	})
	ctx := context.Background()

	// 256 MiB of pool plus this 256 MiB create fits 512 exactly, so it is admitted.
	first, err := f.manager.Create(ctx, CreateRequest{Template: "base", ID: "sbx-1", Owner: "a"})
	require.NoError(t, err, "the pool's 256 MiB and this 256 MiB sandbox exactly fill the node")
	require.Equal(t, StateReady, first.State)

	// Now the node is holding 256 (pool) + 256 (sbx-1) = 512, so the next create does not
	// fit even though the pool is the only other holder and no sandbox is the reason.
	_, err = f.manager.Create(ctx, CreateRequest{Template: "base", ID: "sbx-2", Owner: "b"})
	require.Error(t, err, "the pool's memory is spent, so a second sandbox does not fit")

	var quota *QuotaError
	require.ErrorAs(t, err, &quota)
	assert.ErrorIs(t, err, ErrQuota)
	assert.Equal(t, QuotaResourceNodeMemoryMB, quota.Resource)
	assert.Equal(t, int64(512), quota.Used, "used is the pool plus the sandbox, not the sandbox alone")
	assert.Equal(t, int64(256), quota.Warm, "the refusal knows how much of used is the pool's")
	assert.Equal(t, int64(256), quota.Requested)
	assert.Contains(t, quota.Error(), "warm pool", "the message says the pool is why the node is full")

	// The minter leaves nothing behind: no record for the refused sandbox, and the pool
	// was not touched by the admission decision.
	_, found, err := f.store.Get("sbx-2")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Equal(t, int64(256), pool.HeldMemoryMB())
}

// TestTheSameNodeWithoutAPoolAdmitsTheCreate is the control: the difference above is the
// pool and nothing else. Without it, the identical sequence admits both sandboxes.
func TestTheSameNodeWithoutAPoolAdmitsTheCreate(t *testing.T) {
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
		// No cfg.WarmPool: a node that runs no pool.
	})
	ctx := context.Background()

	_, err := f.manager.Create(ctx, CreateRequest{Template: "base", ID: "sbx-1", Owner: "a"})
	require.NoError(t, err)
	// 256 + 256 = 512 exactly, and with no pool that is all that is held, so this fits.
	_, err = f.manager.Create(ctx, CreateRequest{Template: "base", ID: "sbx-2", Owner: "b"})
	require.NoError(t, err, "without a pool the same two sandboxes fit")
}

// TestWarmPoolMemoryIsFreedWhenTheMemberIsLeased: the pool's share shrinks as members are
// taken, so a claim returns the memory to the node rather than leaving it reserved to a
// member that is gone. This is the other half of "counted once" — the pool stops counting
// a member the moment it stops holding it.
func TestWarmPoolMemoryIsFreedWhenTheMemberIsLeased(t *testing.T) {
	pool := &countingPool{mib: 512}
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
		cfg.WarmPool = pool
	})

	_, err := f.manager.Create(context.Background(), CreateRequest{Template: "base", ID: "sbx-1", Owner: "a"})
	require.Error(t, err, "with the whole node in the pool, nothing else fits")

	// A member is leased: the pool's share drops by that member's memory, and the same
	// create now fits against what the pool released.
	pool.set(256)
	_, err = f.manager.Create(context.Background(), CreateRequest{Template: "base", ID: "sbx-1", Owner: "a"})
	require.NoError(t, err, "the memory a claim took out of the pool is available to the sandbox")
}

// TestTheRealPoolReservesOnlyItsRunningTier is the seam checked against the real pool,
// not a counting fake: what admission subtracts is what pkg/sandbox/pool actually holds.
// A running member costs its guest memory; a paused one costs nothing, so a node with a
// large paused tier can still admit the sandboxes it has the RAM for.
func TestTheRealPoolReservesOnlyItsRunningTier(t *testing.T) {
	p, err := pool.New(pool.Config{
		Filler:    fillOne{},
		Adopter:   adoptOne{},
		Discarder: discardOne{},
	},
		pool.Spec{Key: pool.Key{Template: "base", VCPUs: 1, MemoryMB: 256}, Paused: 3},
		pool.Spec{Key: pool.Key{Template: "base", VCPUs: 1, MemoryMB: 1024}, Running: 1},
	)
	require.NoError(t, err)

	// Fill both pools: three paused 256 MiB members and one running 1 GiB member.
	_, _, err = p.Refill(context.Background())
	require.NoError(t, err)

	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 1536
		cfg.WarmPool = p
	})
	held, err := f.manager.heldNow()
	require.NoError(t, err)
	assert.Equal(t, int64(1024), held.warmMB, "the running member's memory, and not the paused members'")
	assert.Equal(t, int64(1024), held.memoryMB, "the paused tier reserves nothing, so the ledger is the running member alone")
}

// The three seams the pool above needs, as the smallest possible implementations: they
// are never asked to do anything but hand back a member, because this test is about the
// memory the pool reports, not about a lease.
type fillOne struct{}

func (fillOne) Fill(_ context.Context, key pool.Key, tier pool.Tier) (pool.Member, error) {
	seqMu.Lock()
	seq++
	n := seq
	seqMu.Unlock()
	return pool.Member{ID: fmt.Sprintf("warm-%d", n), InstanceID: fmt.Sprintf("inst-%d", n)}, nil
}

type adoptOne struct{}

func (adoptOne) Adopt(_ context.Context, m pool.Member, req pool.ClaimRequest) (pool.Member, error) {
	m.ID = req.SandboxID
	return m, nil
}

type discardOne struct{}

func (discardOne) Discard(context.Context, pool.Member) error { return nil }

// seqMu guards seq: refill runs fills concurrently, so an unguarded counter would be a
// race the pool test is not about.
var (
	seqMu sync.Mutex
	seq   int
)

// TestTheRefusalSaysWhenThePoolIsHoldingTheNode pins the message a caller reads: a
// memory refusal that the pool caused has to say so, or the caller retries a request
// that cannot fit. One without a pool share must not mention one.
func TestTheRefusalSaysWhenThePoolIsHoldingTheNode(t *testing.T) {
	withPool := (&QuotaError{Resource: QuotaResourceNodeMemoryMB, Limit: 512, Used: 512, Requested: 256, Warm: 384})
	assert.Contains(t, withPool.Error(), "384 MiB of it is held by the warm pool")

	without := (&QuotaError{Resource: QuotaResourceNodeMemoryMB, Limit: 512, Used: 512, Requested: 256})
	assert.NotContains(t, without.Error(), "warm pool", "a refusal that is not the pool's must not blame it")
}

// TestAForkIsAdmittedAgainstThePoolToo: a clone copies a checkpoint's memory image, so it
// is a sandbox by every measure admission uses. A fork reaches the same admitOne a create
// does, so it is counted against the pool's share the same way — the pool must not be
// invisible to one of the two doors that add memory to the node.
//
// The measurement is the ledger the two doors both build: heldNow (which adds the pool)
// and then the clone's admission against it. A fork that fits an unpolled node and does
// not fit the same node with a warm pool is the double-booking, seen through the clone.
func TestAForkIsAdmittedAgainstThePoolToo(t *testing.T) {
	pool := &countingPool{mib: 512}
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
		cfg.WarmPool = pool
	})

	// What a clone would be admitted against, with the pool holding the whole node.
	held, err := f.manager.heldNow()
	require.NoError(t, err)
	assert.Equal(t, int64(512), held.memoryMB, "the pool's memory is in the ledger a fork is admitted against")

	const cloneDisk = int64(8)
	err = f.manager.admitOne(held, sandboxSize{vcpus: 1, memoryMB: 256}, cloneDisk, "a")
	require.Error(t, err, "a clone cannot fit a node whose memory the pool holds")
	var quota *QuotaError
	require.ErrorAs(t, err, &quota)
	assert.Equal(t, QuotaResourceNodeMemoryMB, quota.Resource)
	assert.Equal(t, int64(512), quota.Warm)

	// And the same ledger without the pool admits it, so the pool is the only difference.
	pool.set(0)
	held, err = f.manager.heldNow()
	require.NoError(t, err)
	require.NoError(t, f.manager.admitOne(held, sandboxSize{vcpus: 1, memoryMB: 256}, cloneDisk, "a"))
}
