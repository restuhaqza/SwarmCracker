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
// real pool (which would need a Filler, an Adopter and a Discarder). idle is what the pool
// holds unclaimed; reserved is a member already taken by a claim but not yet recorded,
// which the pool still counts. HeldMemoryMB is their sum, exactly as the real pool's is.
type countingPool struct {
	mu         sync.Mutex
	idle       int64
	reservedBy map[string]int64
}

func (p *countingPool) HeldMemoryMB() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	total := p.idle
	for _, mib := range p.reservedBy {
		total += mib
	}
	return total
}

func (p *countingPool) ReservedMemoryMB() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	var total int64
	for _, mib := range p.reservedBy {
		total += mib
	}
	return total
}

func (p *countingPool) ReservedMemoryFor(sandbox string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reservedBy[sandbox]
}

// set makes the pool hold mib of idle members and nothing in flight.
func (p *countingPool) set(mib int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.idle = mib
	p.reservedBy = nil
}

// reserve moves mib of the pool's memory into one sandbox's claim that is not yet
// recorded: the member is taken, but the pool still holds it, which is the real pool's
// behaviour between Reserve and Commit.
func (p *countingPool) reserve(sandbox string, mib int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if mib > p.idle {
		p.idle = 0
	} else {
		p.idle -= mib
	}
	if p.reservedBy == nil {
		p.reservedBy = map[string]int64{}
	}
	p.reservedBy[sandbox] = mib
}

// TestWarmPoolMemoryIsCountedAgainstTheNode is the fix: a create that would fit an empty
// node is refused when the pool is holding the memory, and refused for the pool's reason.
func TestWarmPoolMemoryIsCountedAgainstTheNode(t *testing.T) {
	// The fixture's sandboxes are 256 MiB each and the node's limit below is 512 MiB.
	pool := &countingPool{idle: 256}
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

// TestALeaseFitsWhenTheRunningTierUsesTheWholeBudget is H5's permanent-refusal case, and
// the one the two comments used to disagree about. The pool holds 512 MiB of running
// members on a 512 MiB node, and a create is about to lease one of them: it is asking for
// memory the pool has already spent and will hand over, not for new memory. It must fit.
//
// Counting the member twice — the pool's copy plus the sandbox's — would refuse this until
// the pool were drained, which it can only do by leasing the member this create is
// waiting for. That is a permanent refusal dressed as a transient one, and the refusal
// would tell the caller to wait for a claim that cannot happen.
func TestALeaseFitsWhenTheRunningTierUsesTheWholeBudget(t *testing.T) {
	pool := &countingPool{idle: 512}
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
		cfg.WarmPool = pool
	})

	// No reservation yet: a fresh boot does not fit, because the pool holds the budget.
	require.Error(t, f.manager.admitLease("sbx-new", sandboxSize{vcpus: 1, memoryMB: 256}, 0, "a"),
		"a boot that needs new memory cannot fit a node the pool fills")

	// The claim on a 256 MiB running member is in flight: the pool still counts it, and
	// the create leasing it is credited that exact memory.
	pool.reserve("sbx-new", 256)
	require.NoError(t, f.manager.admitLease("sbx-new", sandboxSize{vcpus: 1, memoryMB: 256}, 0, "a"),
		"the lease takes memory the pool already spent, so it needs no headroom for a second copy")

	// The credit is capped at the sandbox's own size: leasing a 1 GiB member's memory for
	// a 256 MiB sandbox still leaves the 768 MiB the pool holds for the bigger member.
	pool.reserve("sbx-new", 1024)
	require.Error(t, f.manager.admitLease("sbx-new", sandboxSize{vcpus: 1, memoryMB: 256}, 0, "a"),
		"a credit larger than the sandbox is capped, so the member's extra memory is still counted")
}

// TestAReservationInFlightIsStillCounted is H5's under-count half: the pool must keep
// counting a member whose claim is reserved but whose record is not written yet. Otherwise
// a create admitted in that window would be followed by a record that spends the same
// memory, and the node would be overcommitted by exactly one member.
func TestAReservationInFlightIsStillCounted(t *testing.T) {
	pool := &countingPool{idle: 512}
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
		cfg.WarmPool = pool
	})
	held, err := f.manager.heldNow()
	require.NoError(t, err)
	assert.Equal(t, int64(512), held.memoryMB, "an idle running member is counted")

	// Its claim is in flight and no record exists yet: the member is out of the idle set
	// but still the pool's, so the total does not dip. A pool that dropped it here would
	// let a create be admitted against memory that is already spent.
	before := held.memoryMB
	pool.reserve("sbx-lease", 512)
	held, err = f.manager.heldNow()
	require.NoError(t, err)
	assert.Equal(t, before, held.memoryMB, "a reserved member is still counted until its record takes over")
	assert.Equal(t, int64(512), held.warmMB, "and the pool is still the one holding it")

	// A create that is not this lease cannot spend that memory as if it were free: the
	// whole budget is the pool's, and only the leasing create is credited for it.
	tmpl, err := f.manager.resolveTemplate(context.Background(), "base")
	require.NoError(t, err)
	require.Error(t, f.manager.admit(tmpl, sandboxSize{vcpus: 1, memoryMB: 256}, "a"))

	// While the leasing create is admitted, because it is taking the memory over.
	require.NoError(t, f.manager.admitLease("sbx-lease", sandboxSize{vcpus: 1, memoryMB: 512}, 0, "a"))
}

// Finding 11: a paused lease's credit is its own claim's reservation, not another
// sandbox's running reservation. With 256 MiB reserved by sbx-other, a 512 MiB paused
// lease must not be told 256 MiB of it is free for it.
func TestAPausedLeaseIsNotCreditedForAnotherSandboxsReservation(t *testing.T) {
	pool := &countingPool{reservedBy: map[string]int64{"sbx-other": 256}}
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
		cfg.WarmPool = pool
	})

	held, err := f.manager.heldNow()
	require.NoError(t, err)
	assert.Equal(t, int64(256), held.memoryMB, "the other lease's running reservation is counted")

	err = f.manager.admitLease("sbx-paused", sandboxSize{vcpus: 1, memoryMB: 512}, 0, "a")
	require.Error(t, err, "256 MiB used plus 512 MiB asked for does not fit a 512 MiB node")
	assert.ErrorIs(t, err, ErrQuota)

	// The reservation belongs to sbx-other: its own lease is still credited for it.
	require.NoError(t, f.manager.admitLease("sbx-other", sandboxSize{vcpus: 1, memoryMB: 256}, 0, "a"),
		"the reservation's own claim is credited")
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
	pool := &countingPool{idle: 512}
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
	pool := &countingPool{idle: 512}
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
