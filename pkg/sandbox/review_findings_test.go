package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/restuhaqza/swarmcracker/pkg/agent"
	"github.com/restuhaqza/swarmcracker/pkg/sandbox/pool"
	"github.com/restuhaqza/swarmcracker/pkg/vminstance"
)

// Regression tests for the 2026-12-23 review findings. Each test drives the production
// manager and (where the finding is about the seam) the real pool, not a counting fake.

// gatedFiller is a pool Filler that blocks inside Fill, so a test can observe the node
// while a warm fill is in flight before the member exists in the pool.
type gatedFiller struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	gate    chan struct{}
}

func (g *gatedFiller) Fill(ctx context.Context, _ pool.Key, _ pool.Tier) (pool.Member, error) {
	g.mu.Lock()
	g.calls++
	n := g.calls
	g.mu.Unlock()
	if g.entered != nil {
		select {
		case g.entered <- struct{}{}:
		default:
		}
	}
	if g.gate != nil {
		select {
		case <-g.gate:
		case <-ctx.Done():
			return pool.Member{}, ctx.Err()
		}
	}
	return pool.Member{
		ID:         fmt.Sprintf("warm-%d", n),
		InstanceID: fmt.Sprintf("inst-%d", n),
		NetNS:      fmt.Sprintf("/var/run/netns/sbx-inst-%d", n),
		Disk:       fmt.Sprintf("/disks/inst-%d.ext4", n),
	}, nil
}

func (g *gatedFiller) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

// fixedFiller hands back the same prepared member every time, which lets a test build
// the real pool around a member whose instance it has already seeded.
type fixedFiller struct {
	member pool.Member
}

func (f fixedFiller) Fill(context.Context, pool.Key, pool.Tier) (pool.Member, error) {
	return f.member, nil
}

// noopAdopter is for tests that only refill and never claim.
type noopAdopter struct{}

func (noopAdopter) Adopt(_ context.Context, m pool.Member, req pool.ClaimRequest) (pool.Member, error) {
	m.ID = req.SandboxID
	return m, nil
}

// recordingDiscarder records every member the pool asked it to free.
type recordingDiscarder struct {
	mu       sync.Mutex
	freed    []pool.Member
	failWith error
}

func (d *recordingDiscarder) Discard(_ context.Context, m pool.Member) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failWith != nil {
		return d.failWith
	}
	d.freed = append(d.freed, m)
	return nil
}

func (d *recordingDiscarder) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.freed)
}

// memberIDPool is a WarmPool whose member identities are set by a test, so ID
// allocation can be checked against a pool member without a real filler.
type memberIDPool struct {
	countingPool
	ids []string
}

func (p *memberIDPool) MemberIDs() []string { return p.ids }

// Finding 1: a fill in flight reserves its memory before it boots, so neither a create
// nor a second fill can be promised the same RAM.
func TestWarmFillReservationIsHeldDuringBoot(t *testing.T) {
	key := pool.Key{Template: "base@1.0.0", VCPUs: 1, MemoryMB: 512}
	gate := make(chan struct{})
	filler := &gatedFiller{entered: make(chan struct{}, 4), gate: gate}
	discarder := &recordingDiscarder{}

	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
	})
	p, err := pool.New(pool.Config{
		Filler:    filler,
		Adopter:   noopAdopter{},
		Discarder: discarder,
		Reserver:  f.manager.AdmitWarmPool(),
	}, pool.Spec{Key: key, Running: 1})
	require.NoError(t, err)
	f.manager.cfg.WarmPool = p

	done := make(chan struct{})
	var built, failed int
	var refillErr error
	go func() {
		defer close(done)
		built, failed, refillErr = p.Refill(context.Background())
	}()

	select {
	case <-filler.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the fill never started")
	}

	assert.Equal(t, int64(512), p.HeldMemoryMB(),
		"a running fill is counted from Reserve, before its member exists in the pool")
	held, err := f.manager.heldNow()
	require.NoError(t, err)
	assert.Equal(t, int64(512), held.memoryMB, "admission sees the in-flight fill")
	assert.Equal(t, int64(512), held.warmMB)

	// A create that would otherwise fit exactly is refused while the fill is in flight.
	_, err = f.manager.Create(context.Background(), CreateRequest{
		Template: "base", ID: "sbx-while-fill", MemoryMB: 512,
	})
	require.Error(t, err, "the in-flight fill spends the node's memory")
	assert.ErrorIs(t, err, ErrQuota)

	close(gate)
	<-done
	require.NoError(t, refillErr)
	assert.Equal(t, 1, built)
	assert.Equal(t, 0, failed)

	// Once admitted, the member is the pool's count and the fill hold is released: the
	// memory is counted once, not twice.
	assert.Equal(t, int64(512), p.HeldMemoryMB())
	held, err = f.manager.heldNow()
	require.NoError(t, err)
	assert.Equal(t, int64(512), held.memoryMB)
}

// Finding 1, second half: two fill workers cannot both pass admission for one node's
// budget, because the first reservation is held before the second asks.
func TestConcurrentWarmFillsDoNotOvercommit(t *testing.T) {
	key := pool.Key{Template: "base@1.0.0", VCPUs: 1, MemoryMB: 512}
	gate := make(chan struct{})
	filler := &gatedFiller{entered: make(chan struct{}, 4), gate: gate}
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
	})
	p, err := pool.New(pool.Config{
		Filler:    filler,
		Adopter:   noopAdopter{},
		Discarder: &recordingDiscarder{},
		Reserver:  f.manager.AdmitWarmPool(),
		MaxFills:  2,
	}, pool.Spec{Key: key, Running: 2})
	require.NoError(t, err)
	f.manager.cfg.WarmPool = p

	type refillResult struct {
		built, failed int
		err           error
	}
	result := make(chan refillResult, 1)
	go func() {
		built, failed, err := p.Refill(context.Background())
		result <- refillResult{built, failed, err}
	}()

	select {
	case <-filler.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the first fill never started")
	}
	// Give the second worker time to reach Reserve; with no held reservation it would
	// pass and start a second boot.
	time.Sleep(75 * time.Millisecond)
	assert.Equal(t, 1, filler.count(),
		"a second fill is refused before it reaches the Filler")

	close(gate)
	r := <-result
	require.NoError(t, r.err)
	assert.Equal(t, 1, r.built)
	assert.Equal(t, 1, r.failed, "the over-budget fill is reported as refused")
	assert.Equal(t, int64(512), p.HeldMemoryMB())
}

// Finding 2: Claim/Adopt goes through admission, so owner, memory and disk quotas cannot
// be bypassed by leasing a warm member.
func TestAdoptIsSubjectToAdmission(t *testing.T) {
	t.Run("owner quota", func(t *testing.T) {
		f := newFixtureWith(t, func(cfg *Config) { cfg.Quota.MaxPerOwner = 1 })
		_, err := f.manager.Create(context.Background(), CreateRequest{Template: "base", ID: "sbx-1", Owner: "ci"})
		require.NoError(t, err)
		member := leasedMember(t)
		seedPoolInstance(t, f, member)

		_, err = f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
			Key: member.Key, SandboxID: "sbx-leased", Owner: "ci",
		})
		require.Error(t, err)
		var quota *QuotaError
		require.ErrorAs(t, err, &quota)
		assert.Equal(t, QuotaResourceOwnerSandboxes, quota.Resource)

		inst, found, err := f.instances.Peek("slot-1")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, vminstance.KindPool, inst.Kind, "the refusal happened before any mutation")
		_, found, err = f.store.Get("sbx-leased")
		require.NoError(t, err)
		assert.False(t, found)
	})

	t.Run("node memory", func(t *testing.T) {
		f := newFixtureWith(t, func(cfg *Config) { cfg.Quota.MemoryMB = 256 })
		_, err := f.manager.Create(context.Background(), CreateRequest{Template: "base", ID: "sbx-1", Owner: "a"})
		require.NoError(t, err)
		member := leasedMember(t)
		seedPoolInstance(t, f, member)

		_, err = f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
			Key: member.Key, SandboxID: "sbx-leased", Owner: "b",
		})
		require.Error(t, err)
		var quota *QuotaError
		require.ErrorAs(t, err, &quota)
		assert.Equal(t, QuotaResourceNodeMemoryMB, quota.Resource)
		_, found, err := f.store.Get("sbx-leased")
		require.NoError(t, err)
		assert.False(t, found)
	})

	t.Run("node disk", func(t *testing.T) {
		f := newFixtureWith(t, func(cfg *Config) { cfg.Quota.DiskMB = 8 })
		_, err := f.manager.Create(context.Background(), CreateRequest{Template: "base", ID: "sbx-1", Owner: "a"})
		require.NoError(t, err)

		member := leasedMember(t)
		member.Disk = filepath.Join(t.TempDir(), "slot-1.ext4")
		require.NoError(t, os.WriteFile(member.Disk, []byte("a leased disk"), 0o600))
		seedPoolInstance(t, f, member)

		_, err = f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
			Key: member.Key, SandboxID: "sbx-leased", Owner: "b",
		})
		require.Error(t, err)
		var quota *QuotaError
		require.ErrorAs(t, err, &quota)
		assert.Equal(t, QuotaResourceNodeDiskMB, quota.Resource)
		_, found, err := f.store.Get("sbx-leased")
		require.NoError(t, err)
		assert.False(t, found)
	})
}

// Finding 3: a paused member's memory is counted from the moment it is resumed, before
// the ready record is written.
func TestPausedLeaseMemoryIsHeldFromResumeUntilRecorded(t *testing.T) {
	snaps := &fakeSnapshots{dir: t.TempDir()}
	var f *fixture
	var during int64
	snaps.onResume = func() {
		held, err := f.manager.heldNow()
		if err != nil {
			t.Errorf("heldNow in Resume: %v", err)
			return
		}
		during = held.memoryMB
	}
	f = newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
		cfg.Snapshots = snaps
	})
	member := leasedMember(t)
	member.Tier = pool.TierPaused
	member.Key.MemoryMB = 512
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased", Owner: "a",
	})
	require.NoError(t, err)

	assert.Equal(t, int64(512), during,
		"the resumed member's memory is counted while the record does not exist yet")
	held, err := f.manager.heldNow()
	require.NoError(t, err)
	assert.Equal(t, int64(512), held.memoryMB, "and it is counted once after the record exists")
}

// Finding 4: the network policy is applied to the instance's real namespace, named by
// InstanceID, not the pool member's provisional ID.
func TestAdoptAppliesEgressToThePoolInstanceNamespace(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	member.ID = "warm-provisional"
	member.InstanceID = "slot-1"
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased", Allow: []string{"example.com:443"},
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"slot-1"}, f.network.attached,
		"the namespace is named by the instance ID the VM was booted with")
}

// Finding 5: validation happens before Adopt resumes or mutates anything, and a failure
// after it does mutate rolls those changes back.
func TestAdoptValidatesBeforeItMutates(t *testing.T) {
	snaps := &fakeSnapshots{dir: t.TempDir()}
	f := newFixtureWith(t, func(cfg *Config) { cfg.Snapshots = snaps })
	member := leasedMember(t)
	member.Tier = pool.TierPaused
	seedPoolInstance(t, f, member)
	require.NoError(t, f.store.Put(testRecord("taken")))

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "taken",
	})
	require.ErrorIs(t, err, ErrExists)

	assert.Empty(t, snaps.resumedAt, "a refused lease does not wake the paused VM")
	inst, found, err := f.instances.Peek("slot-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, vminstance.KindPool, inst.Kind, "the instance is still the pool's")
	assert.Empty(t, inst.OwnerID)
}

func TestAdoptRollsBackAfterRecordingTheSandboxFails(t *testing.T) {
	snaps := &fakeSnapshots{dir: t.TempDir()}
	f := newFixtureWith(t, func(cfg *Config) { cfg.Snapshots = snaps })
	member := leasedMember(t)
	member.Tier = pool.TierPaused
	// A relative disk path passes Adopt's cheap checks and is refused by the record
	// store's validation, which is a failure after resume, instance re-owning and
	// network policy are already done.
	member.Disk = "relative/slot-1.ext4"
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased", Allow: []string{"example.com:443"},
	})
	require.Error(t, err)

	inst, found, err := f.instances.Peek("slot-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, vminstance.KindPool, inst.Kind, "the instance is restored to the pool")
	assert.Empty(t, inst.OwnerID)

	require.Len(t, snaps.resumedAt, 1)
	assert.Equal(t, []string{"/run/firecracker/slot-1.sock"}, snaps.pausedAt,
		"the resumed VM is paused again")
	assert.Equal(t, []string{"slot-1", "slot-1"}, f.network.attached,
		"the caller's policy is replaced by the member's empty policy")
	require.Len(t, f.network.allows, 2)
	assert.Equal(t, []string{"example.com:443"}, f.network.allows[0])
	assert.Empty(t, f.network.allows[1])

	_, found, err = f.store.Get("sbx-leased")
	require.NoError(t, err)
	assert.False(t, found, "no sandbox record is left behind")
}

// Finding 5 also covers an invalid sandbox ID: it is refused before the VMM is touched.
func TestAdoptRefusesAnInvalidSandboxIDBeforeMutation(t *testing.T) {
	snaps := &fakeSnapshots{dir: t.TempDir()}
	f := newFixtureWith(t, func(cfg *Config) { cfg.Snapshots = snaps })
	member := leasedMember(t)
	member.Tier = pool.TierPaused
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "bad/id",
	})
	require.ErrorIs(t, err, ErrInvalid)
	assert.Empty(t, snaps.resumedAt)
}

// Finding 6: checkpointing and forking a leased sandbox works against the instance it
// really is, with the kernel it was booted with and the slot's frozen vsock path.
func TestCheckpointAndForkOfALeasedSandbox(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)

	member := leasedMember(t)
	member.Key = pool.Key{Template: "base@1.0.0", VCPUs: 2, MemoryMB: 512}
	disk := filepath.Join(t.TempDir(), "slot-1.ext4")
	require.NoError(t, os.WriteFile(disk, []byte("slot disk"), 0o600))
	vsock := filepath.Join(t.TempDir(), "slot-1.vsock")
	require.NoError(t, agent.WriteTokenFile(agent.TokenFilePath(vsock),
		"0123456789abcdef0123456789abcdef"))

	require.NoError(t, c.instances.Put(vminstance.Instance{
		ID: "slot-1", Kind: vminstance.KindPool, PID: os.Getpid(),
		APISocket: filepath.Join(t.TempDir(), "slot-1.sock"),
		VsockPath: vsock, NetNS: member.NetNS, Disk: disk, TAP: "tap0",
		GuestIP: "10.63.0.2", MAC: "02:00:00:00:00:02",
	}))
	member.Disk = disk

	_, err := c.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased", Owner: "ci",
	})
	require.NoError(t, err)
	rec, err := c.manager.Get("sbx-leased")
	require.NoError(t, err)
	assert.Equal(t, c.manager.cfg.KernelPath, rec.Kernel, "a leased record carries its kernel")

	chk, err := c.manager.Checkpoint(context.Background(), "sbx-leased", "c1")
	require.NoError(t, err)
	assert.Equal(t, []string{"slot-1"}, c.snapshots.created,
		"the snapshot is taken from the VM registered under the slot's ID")
	assert.Equal(t, c.manager.cfg.KernelPath, chk.Kernel)
	assert.Equal(t, "/run/firecracker/slot-1.vsock", chk.VsockPath,
		"the frozen vsock path is the slot instance's, not the sandbox ID's")

	forks, err := c.manager.Fork(context.Background(), ForkRequest{
		Checkpoint: "c1", IDs: []string{"clone-1"},
	})
	require.NoError(t, err, "a leased sandbox's checkpoint can be forked")
	require.Len(t, forks, 1)
	assert.Equal(t, StateReady, forks[0].State)
}

// Finding 7: List reconciles a leased sandbox against the instance it really is, so it
// is not marked failed (and later reaped) while its slot VMM is alive.
func TestListKeepsALeasedSandboxReady(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.NoError(t, err)

	records, _, err := f.manager.List()
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, StateReady, records[0].State, "the slot VMM is alive, so the sandbox is ready")
	assert.Empty(t, records[0].Reason)

	// Once the slot instance is really gone, reconciliation marks it failed.
	require.NoError(t, f.instances.Delete("slot-1"))
	records, _, err = f.manager.List()
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, StateFailed, records[0].State)
	assert.Contains(t, records[0].Reason, "VMM is gone")
}

// Finding 8: adoption requires a pool-owned instance and no other sandbox already
// holding the instance, namespace or disk, and ID allocation avoids live instances.
func TestAdoptRefusesIdentityCollisions(t *testing.T) {
	t.Run("instance that is not a pool member", func(t *testing.T) {
		f := newFixture(t)
		member := leasedMember(t)
		seedPoolInstance(t, f, member)
		require.NoError(t, f.instances.Put(vminstance.Instance{
			ID: "slot-1", Kind: vminstance.KindSandbox, PID: 4242,
		}))
		_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
			Key: member.Key, SandboxID: "sbx-leased",
		})
		require.Error(t, err)
		_, found, getErr := f.store.Get("sbx-leased")
		require.NoError(t, getErr)
		assert.False(t, found)
	})

	t.Run("instance already owned by another sandbox record", func(t *testing.T) {
		f := newFixture(t)
		member := leasedMember(t)
		seedPoolInstance(t, f, member)
		other := testRecord("sbx-other")
		other.PoolInstanceID = "slot-1"
		require.NoError(t, f.store.Put(other))
		_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
			Key: member.Key, SandboxID: "sbx-leased",
		})
		require.Error(t, err)
		_, found, getErr := f.store.Get("sbx-leased")
		require.NoError(t, getErr)
		assert.False(t, found)
	})

	t.Run("namespace or disk shared with another sandbox", func(t *testing.T) {
		f := newFixture(t)
		member := leasedMember(t)
		seedPoolInstance(t, f, member)
		other := testRecord("sbx-other")
		other.NetNS = member.NetNS
		require.NoError(t, f.store.Put(other))
		_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
			Key: member.Key, SandboxID: "sbx-leased",
		})
		require.Error(t, err)
	})

	t.Run("create refuses an ID a live instance already uses", func(t *testing.T) {
		f := newFixture(t)
		require.NoError(t, f.instances.Put(vminstance.Instance{
			ID: "slot-1", Kind: vminstance.KindPool, PID: 4242,
		}))
		_, err := f.manager.Create(context.Background(), CreateRequest{
			Template: "base", ID: "slot-1",
		})
		require.ErrorIs(t, err, ErrExists)
		assert.Empty(t, f.network.attached, "the refused create allocates nothing")
	})
}

// Finding 10: removing a leased sandbox releases its pool lease, so the sandbox ID can
// be claimed again and the pool does not hold a dead lease until restart.
func TestRemovingALeasedSandboxReleasesItsPoolLease(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	key := member.Key
	seedPoolInstance(t, f, member)
	discarder := &recordingDiscarder{}
	p, err := pool.New(pool.Config{
		Filler:    fixedFiller{member: member},
		Adopter:   f.manager.AdoptWarmPool(),
		Discarder: discarder,
		Reserver:  f.manager.AdmitWarmPool(),
	}, pool.Spec{Key: key, Running: 1})
	require.NoError(t, err)
	f.manager.cfg.WarmPool = p

	_, _, err = p.Refill(context.Background())
	require.NoError(t, err)
	_, err = p.Claim(context.Background(), pool.ClaimRequest{
		Key: key, Tier: pool.TierRunning, SandboxID: "sbx-leased",
	})
	require.NoError(t, err)
	_, held := p.Lease("sbx-leased")
	require.True(t, held)

	original := stopVMM
	stopVMM = func(int, time.Duration) error { return nil }
	t.Cleanup(func() { stopVMM = original })
	f.instances.alive = func(int) bool { return false }
	tree := t.TempDir()
	previousBase := cgroupBase
	cgroupBase = tree
	t.Cleanup(func() { cgroupBase = previousBase })

	_, err = f.manager.Remove(context.Background(), "sbx-leased")
	require.NoError(t, err)

	_, held = p.Lease("sbx-leased")
	assert.False(t, held, "removing the sandbox releases its pool lease")
	assert.Equal(t, 1, discarder.count(), "and the member is handed to the discarder")
}

// Finding 11 through the Adopt boundary: a paused lease does not borrow another
// sandbox's running reservation, so a node over its memory quota refuses it.
func TestAdoptOfAPausedMemberIsNotCreditedForAnotherClaim(t *testing.T) {
	cp := &countingPool{reservedBy: map[string]int64{"sbx-other": 256}}
	snaps := &fakeSnapshots{dir: t.TempDir()}
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
		cfg.WarmPool = cp
		cfg.Snapshots = snaps
	})
	member := leasedMember(t)
	member.Tier = pool.TierPaused
	member.Key.MemoryMB = 512
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-paused", Owner: "a",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrQuota)
	assert.Empty(t, snaps.resumedAt, "the refused lease never wakes the paused VM")
	inst, found, err := f.instances.Peek("slot-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, vminstance.KindPool, inst.Kind)
}

// Finding 9: the pool's rollback hook deletes the ready record, returns the instance to
// the pool, restores the member's empty policy and pauses it again.
func TestRevertDeletesTheReadyRecordAndRestoresThePoolMember(t *testing.T) {
	snaps := &fakeSnapshots{dir: t.TempDir()}
	f := newFixtureWith(t, func(cfg *Config) { cfg.Snapshots = snaps })
	member := leasedMember(t)
	member.Tier = pool.TierPaused
	seedPoolInstance(t, f, member)
	req := pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased", Owner: "ci",
		Allow: []string{"example.com:443"},
	}
	adopted, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, req)
	require.NoError(t, err)

	_, found, err := f.store.Get("sbx-leased")
	require.NoError(t, err)
	require.True(t, found)

	require.NoError(t, f.manager.AdoptWarmPool().Revert(context.Background(), adopted, req))

	_, found, err = f.store.Get("sbx-leased")
	require.NoError(t, err)
	assert.False(t, found, "the ready record is removed by the rollback")

	inst, found, err := f.instances.Peek("slot-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, vminstance.KindPool, inst.Kind)
	assert.Empty(t, inst.OwnerID)

	// Adopt applied the allowlist, Revert restored the member's empty policy.
	require.Len(t, f.network.attached, 2)
	assert.Equal(t, []string{"example.com:443"}, f.network.allows[0])
	assert.Empty(t, f.network.allows[1])
	assert.Equal(t, []string{"/run/firecracker/slot-1.sock"}, snaps.pausedAt)
}

// Finding 5: the cheap Adopt validation refusals happen before any mutation.
func TestAdoptValidationRefusals(t *testing.T) {
	f := newFixture(t)
	valid := leasedMember(t)
	seedPoolInstance(t, f, valid)

	t.Run("empty sandbox ID", func(t *testing.T) {
		_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), valid, pool.ClaimRequest{
			Key: valid.Key, SandboxID: "   ",
		})
		assert.ErrorIs(t, err, ErrInvalid)
	})
	t.Run("empty instance ID", func(t *testing.T) {
		member := valid
		member.InstanceID = "  "
		_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
			Key: member.Key, SandboxID: "sbx-check",
		})
		assert.ErrorIs(t, err, ErrInvalid)
	})
	t.Run("missing template", func(t *testing.T) {
		member := valid
		member.Key.Template = "absent@1.0.0"
		_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
			Key: member.Key, SandboxID: "sbx-check",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resolve its template")
	})
	t.Run("invalid size", func(t *testing.T) {
		member := valid
		member.Key.VCPUs = 0
		_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
			Key: member.Key, SandboxID: "sbx-check",
		})
		assert.ErrorIs(t, err, ErrInvalid)
	})
	t.Run("no instance registry", func(t *testing.T) {
		original := f.manager.cfg.Instances
		f.manager.cfg.Instances = nil
		t.Cleanup(func() { f.manager.cfg.Instances = original })
		_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), valid, pool.ClaimRequest{
			Key: valid.Key, SandboxID: "sbx-check",
		})
		assert.ErrorIs(t, err, ErrNotImplemented)
	})
	t.Run("instance ID mismatch", func(t *testing.T) {
		f.instances.records["slot-1"] = vminstance.Instance{ID: "other", Kind: vminstance.KindPool}
		defer seedPoolInstance(t, f, valid)
		_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), valid, pool.ClaimRequest{
			Key: valid.Key, SandboxID: "sbx-check",
		})
		assert.ErrorIs(t, err, ErrInvalid)
	})
}

// Finding 5: a network policy failure after the instance is re-owned rolls the instance
// back, and the rollback reports a network restore failure instead of swallowing it.
func TestAdoptRollsBackWhenNetworkPolicyFails(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)
	f.network.attachErr = errors.New("attach boom")

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased", Allow: []string{"example.com:443"},
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "attach boom")
	inst, found, peekErr := f.instances.Peek("slot-1")
	require.NoError(t, peekErr)
	require.True(t, found)
	assert.Equal(t, vminstance.KindPool, inst.Kind)
	assert.Empty(t, inst.OwnerID)
	_, found, getErr := f.store.Get("sbx-leased")
	require.NoError(t, getErr)
	assert.False(t, found)
}

// Finding 5: when re-owning a resumed paused member fails, the VM is paused again and
// the admission hold is released.
func TestAdoptPausesAgainWhenReowningAFailedPausedMember(t *testing.T) {
	snaps := &fakeSnapshots{dir: t.TempDir()}
	f := newFixtureWith(t, func(cfg *Config) { cfg.Snapshots = snaps })
	member := leasedMember(t)
	member.Tier = pool.TierPaused
	seedPoolInstance(t, f, member)
	f.instances.writeErr = errors.New("registry read-only")

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "registry read-only")
	assert.Equal(t, []string{"/run/firecracker/slot-1.sock"}, snaps.pausedAt)
	held, heldErr := f.manager.heldNow()
	require.NoError(t, heldErr)
	assert.Equal(t, int64(0), held.memoryMB, "the paused handoff hold is released")
}

// Finding 1: for a WarmPool that does not implement HoldFillMemory, the manager's own
// pending counter still makes the fill visible and serializes a second fill.
func TestWarmFillAdmissionFallbackForNonHolderPool(t *testing.T) {
	cp := &countingPool{}
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Quota.MemoryMB = 512
		cfg.WarmPool = cp
	})
	adapter := f.manager.AdmitWarmPool()
	key := pool.Key{Template: "base@1.0.0", VCPUs: 1, MemoryMB: 512}

	release, err := adapter.Reserve(context.Background(), key, pool.TierRunning)
	require.NoError(t, err)
	require.NotNil(t, release)

	held, err := f.manager.heldNow()
	require.NoError(t, err)
	assert.Equal(t, int64(512), held.memoryMB, "the fallback hold counts the in-flight fill")

	_, err = adapter.Reserve(context.Background(), key, pool.TierRunning)
	require.Error(t, err, "a second fill cannot spend the same memory")
	assert.ErrorIs(t, err, ErrQuota)

	release()
	held, err = f.manager.heldNow()
	require.NoError(t, err)
	assert.Equal(t, int64(0), held.memoryMB)

	paused, err := adapter.Reserve(context.Background(), key, pool.TierPaused)
	require.NoError(t, err)
	held, err = f.manager.heldNow()
	require.NoError(t, err)
	assert.Equal(t, int64(0), held.memoryMB, "a paused fill holds no RAM")
	paused()
}

// Finding 8: an ID a warm pool member holds is refused even when no instance or sandbox
// record carries it yet.
func TestCreateRefusesAnIDHeldByAWarmPoolMember(t *testing.T) {
	mp := &memberIDPool{ids: []string{"slot-1"}}
	f := newFixtureWith(t, func(cfg *Config) { cfg.WarmPool = mp })

	_, err := f.manager.Create(context.Background(), CreateRequest{
		Template: "base", ID: "slot-1",
	})
	require.ErrorIs(t, err, ErrExists)
	assert.Empty(t, f.network.attached)
}

// Finding 10: a failed pool release keeps the removal retryable and leaves the record
// as the handle for the retry.
func TestRemoveKeepsRecordWhenPoolLeaseReleaseFails(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	key := member.Key
	seedPoolInstance(t, f, member)
	discarder := &recordingDiscarder{}
	p, err := pool.New(pool.Config{
		Filler:    fixedFiller{member: member},
		Adopter:   f.manager.AdoptWarmPool(),
		Discarder: discarder,
		Reserver:  f.manager.AdmitWarmPool(),
	}, pool.Spec{Key: key, Running: 1})
	require.NoError(t, err)
	f.manager.cfg.WarmPool = p

	_, _, err = p.Refill(context.Background())
	require.NoError(t, err)
	_, err = p.Claim(context.Background(), pool.ClaimRequest{
		Key: key, Tier: pool.TierRunning, SandboxID: "sbx-leased",
	})
	require.NoError(t, err)

	original := stopVMM
	stopVMM = func(int, time.Duration) error { return nil }
	t.Cleanup(func() { stopVMM = original })
	f.instances.alive = func(int) bool { return false }
	tree := t.TempDir()
	previousBase := cgroupBase
	cgroupBase = tree
	t.Cleanup(func() { cgroupBase = previousBase })

	discarder.failWith = errors.New("discard busy")
	_, err = f.manager.Remove(context.Background(), "sbx-leased")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "release its pool lease")
	stored, still, getErr := f.store.Get("sbx-leased")
	require.NoError(t, getErr)
	require.True(t, still)
	assert.Equal(t, StateStopped, stored.State)
	_, leaseHeld := p.Lease("sbx-leased")
	assert.True(t, leaseHeld, "the lease stays held when its discard failed")

	discarder.failWith = nil
	_, err = f.manager.Remove(context.Background(), "sbx-leased")
	require.NoError(t, err)
	_, found, getErr := f.store.Get("sbx-leased")
	require.NoError(t, getErr)
	assert.False(t, found)
	_, leaseHeld = p.Lease("sbx-leased")
	assert.False(t, leaseHeld)
}

// Finding 2 of the second review: Revert serializes with create/remove/fork, so a
// rollback cannot race their record read and delete.
func TestRevertWaitsForTheManagerSlot(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)
	req := pool.ClaimRequest{Key: member.Key, SandboxID: "sbx-leased", Owner: "ci"}
	adopted, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, req)
	require.NoError(t, err)

	f.manager.slots <- struct{}{}
	done := make(chan error, 1)
	go func() {
		done <- f.manager.AdoptWarmPool().Revert(context.Background(), adopted, req)
	}()

	select {
	case err := <-done:
		<-f.manager.slots
		t.Fatalf("Revert ran while the manager slot was held: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	<-f.manager.slots
	require.NoError(t, <-done)
}

// Finding 2: Revert only deletes a record that still belongs to the pool instance it is
// rolling back. A newer sandbox that reused the same ID keeps its record.
func TestRevertKeepsANewerRecordWithTheSameID(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)
	req := pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased", Owner: "ci",
		Allow: []string{"example.com:443"},
	}
	adopted, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, req)
	require.NoError(t, err)

	newer := testRecord("sbx-leased")
	newer.PoolInstanceID = "slot-newer"
	require.NoError(t, f.store.Put(newer))

	require.NoError(t, f.manager.AdoptWarmPool().Revert(context.Background(), adopted, req))
	stored, found, err := f.store.Get("sbx-leased")
	require.NoError(t, err)
	require.True(t, found, "the newer sandbox record is left alone")
	assert.Equal(t, "slot-newer", stored.PoolInstanceID)
}

// measuringPool is a WarmPool that signals every time admission calls HeldMemoryMB, so
// a test can see whether an operation reached the node measurement while admitMu is held.
type measuringPool struct {
	measured chan struct{}
}

func (p *measuringPool) HeldMemoryMB() int64 {
	select {
	case p.measured <- struct{}{}:
	default:
	}
	return 0
}

func (p *measuringPool) ReservedMemoryMB() int64        { return 0 }
func (p *measuringPool) ReservedMemoryFor(string) int64 { return 0 }

// Finding 3 of the second review: Fork and ForkFromSandbox measure the node under
// admitMu, as Create and Adopt do, so they cannot race another admission between the
// check and the records that reserve its memory.
func TestForkAdmissionIsSerializedWithOtherAdmissions(t *testing.T) {
	assertBlocked := func(t *testing.T, c *checkpointFixture, start func() error) {
		t.Helper()
		pool := &measuringPool{measured: make(chan struct{}, 16)}
		c.manager.cfg.WarmPool = pool

		c.manager.admitMu.Lock()
		done := make(chan error, 1)
		go func() { done <- start() }()
		select {
		case <-pool.measured:
			c.manager.admitMu.Unlock()
			<-done
			t.Fatal("the fork measured the node while admitMu was held")
		case <-time.After(300 * time.Millisecond):
		}
		c.manager.admitMu.Unlock()
		require.NoError(t, <-done)
	}

	t.Run("Fork", func(t *testing.T) {
		c := forkFixture(t, nil)
		c.readySandbox(t, "sbx-1")
		_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
		require.NoError(t, err)

		assertBlocked(t, c, func() error {
			_, err := c.manager.Fork(context.Background(), ForkRequest{
				Checkpoint: "c1", IDs: []string{"clone-1"},
			})
			return err
		})
	})

	t.Run("ForkFromSandbox", func(t *testing.T) {
		c := forkFixture(t, nil)
		c.readySandbox(t, "sbx-1")

		assertBlocked(t, c, func() error {
			_, err := c.manager.ForkFromSandbox(context.Background(), "sbx-1", ForkRequest{
				IDs: []string{"clone-1"},
			})
			return err
		})
	})
}

// Finding 4 of the second review: Create uses the record it just wrote instead of
// rereading it. A record that disappears after Put does not fail the create before the
// build, which then writes its record again.
func TestCreateContinuesWithTheLocalRecordAfterPut(t *testing.T) {
	f := newFixture(t)
	original := createRecordWritten
	createRecordWritten = func(id string) {
		if err := os.Remove(filepath.Join(f.store.Dir(), id+".json")); err != nil {
			t.Errorf("remove the written record: %v", err)
		}
	}
	t.Cleanup(func() { createRecordWritten = original })

	rec, err := f.manager.Create(context.Background(), CreateRequest{Template: "base", ID: "sbx-1"})
	require.NoError(t, err, "the create continues from the record it wrote")
	assert.Equal(t, StateReady, rec.State)
	assert.Len(t, f.launcher.requests, 1, "the build still runs")

	stored, found, err := f.store.Get("sbx-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, StateReady, stored.State)
}

// A fork whose later clone fails withdraws the created records of clones it never
// attempted, while the clone that failed keeps its failed record and the earlier clone
// stands ready.
func TestAFailedForkCloneWithdrawsItsUnbuiltSiblings(t *testing.T) {
	c := forkFixture(t, nil)
	c.readySandbox(t, "sbx-1")
	_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.NoError(t, err)

	starts := 0
	c.launcher.onStart = func() {
		starts++
		if starts == 2 {
			c.launcher.err = errors.New("the second clone cannot boot")
		}
	}
	forks, err := c.manager.Fork(context.Background(), ForkRequest{
		Checkpoint: "c1", Count: 3, IDs: []string{"clone-1", "clone-2", "clone-3"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "second clone cannot boot")
	require.Len(t, forks, 1)
	assert.Equal(t, "clone-1", forks[0].ID)
	assert.Equal(t, StateReady, forks[0].State)

	failed, getErr := c.manager.Get("clone-2")
	require.NoError(t, getErr)
	assert.Equal(t, StateFailed, failed.State)
	_, getErr = c.manager.Get("clone-3")
	assert.ErrorIs(t, getErr, ErrNotFound, "an unbuilt clone's record is withdrawn")
}
