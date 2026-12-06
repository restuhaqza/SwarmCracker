package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/restuhaqza/swarmcracker/pkg/sandbox/pool"
	"github.com/restuhaqza/swarmcracker/pkg/snapshot"
	"github.com/restuhaqza/swarmcracker/pkg/vminstance"
)

// The real Adopter (SBX-062, commit 2): a warm pool member becomes one caller's sandbox.
//
// The weak form of the rekey is the whole subject of these tests, so they are written
// around the two identities it leaves behind — the sandbox's ID and the instance's slot
// ID — and around what must be true of each. Every test drives the real *Manager, wired
// exactly as the daemon wires it, with the three fakes the rest of the package uses.

// leasedMember is a member as the pool would hand it over: booted under the slot's ID,
// with the namespace, disk and jail that name implies.
func leasedMember(t *testing.T) pool.Member {
	t.Helper()
	return pool.Member{
		ID:         "slot-1",
		Key:        pool.Key{Template: "base@1.0.0", VCPUs: 1, MemoryMB: 256},
		Tier:       pool.TierRunning,
		InstanceID: "slot-1",
		NetNS:      "/var/run/netns/sbx-slot-1",
		Disk:       "/var/lib/rootfs/sandboxes/slot-1.ext4",
		JailRoot:   "/var/lib/jailer/slot-1",
	}
}

// seedPoolInstance puts the member's VM in the node's registry, as the launcher would.
func seedPoolInstance(t *testing.T, f *fixture, m pool.Member) vminstance.Instance {
	t.Helper()
	inst := vminstance.Instance{
		ID:        m.InstanceID,
		Kind:      vminstance.KindPool,
		PID:       4242,
		APISocket: "/run/firecracker/slot-1.sock",
		VsockPath: "/run/firecracker/slot-1.vsock",
		NetNS:     m.NetNS,
		Disk:      m.Disk,
		TAP:       "tap0",
		GuestIP:   "10.63.0.2",
		MAC:       "02:00:00:00:00:02",
	}
	require.NoError(t, f.instances.Put(inst))
	return inst
}

// TestAdoptReownsTheInstanceAndRecordsTheSandbox is the ordinary path: the instance stops
// being a pool member and becomes a sandbox's, and the sandbox gets a record under its own
// ID that names both identities.
func TestAdoptReownsTheInstanceAndRecordsTheSandbox(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)

	rec, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased", Owner: "ci",
	})
	require.NoError(t, err)

	// The instance keeps the slot's ID — nothing renames a running VM in this slice — but
	// it is no longer a pool member.
	inst, found, err := f.instances.Peek("slot-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, vminstance.KindSandbox, inst.Kind, "the instance belongs to a sandbox now")
	assert.Equal(t, "ci", inst.OwnerID)

	// The sandbox is recorded under its own ID, and it names the instance it really is.
	stored, err := f.manager.Get("sbx-leased")
	require.NoError(t, err)
	assert.Equal(t, StateReady, stored.State)
	assert.Equal(t, "slot-1", stored.PoolInstanceID, "the record bridges the two identities")
	assert.Equal(t, "slot-1", stored.InstanceID(), "teardown reads the instance by this")
	assert.Equal(t, "base@1.0.0", stored.Template)
	assert.Equal(t, "ci", stored.Owner)
	assert.Equal(t, "/var/run/netns/sbx-slot-1", stored.NetNS, "the namespace is the one the member already had")
	assert.Equal(t, "/var/lib/rootfs/sandboxes/slot-1.ext4", stored.Disk)
	assert.Equal(t, "/run/firecracker/slot-1.vsock", stored.VsockPath)
	assert.Equal(t, "/var/lib/jailer/slot-1", stored.JailRoot)
	assert.Equal(t, "10.63.0.2", stored.GuestIP)
	assert.False(t, stored.ReadyAt.IsZero(), "a leased sandbox is ready when the guest already answered")

	// The pool is told what the member became, so the lease it holds names the sandbox.
	assert.Equal(t, "sbx-leased", rec.ID)
}

// TestAdoptRefusesASandboxIDThatAlreadyExists: a lease cannot take a name an existing
// sandbox holds, for the same reason a create cannot — two sandboxes would share a record
// file and one would silently overwrite the other.
func TestAdoptRefusesASandboxIDThatAlreadyExists(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)

	_, err := f.manager.Create(context.Background(), CreateRequest{Template: "base", ID: "taken"})
	require.NoError(t, err)

	_, err = f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "taken",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrExists)

	// And the existing sandbox is untouched: no half-rekeyed instance left behind.
	stored, err := f.manager.Get("taken")
	require.NoError(t, err)
	assert.Empty(t, stored.PoolInstanceID)
}

// TestAdoptRefusesAnInstanceThisNodeDoesNotHave: a lease on a VM nobody can find is worse
// than no lease, so it is refused rather than recorded.
func TestAdoptRefusesAnInstanceThisNodeDoesNotHave(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t) // deliberately not seeded

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in this node's registry")

	_, found, err := f.store.Get("sbx-leased")
	require.NoError(t, err)
	assert.False(t, found, "a refused adoption writes no sandbox record")
}

// TestAdoptResumesAPausedMember is the tier rule made real: a paused member's VM is not
// running, so a lease must resume it before the sandbox is recorded ready. A ready sandbox
// whose guest is not running would break the one promise "ready" makes.
func TestAdoptResumesAPausedMember(t *testing.T) {
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Snapshots = &fakeSnapshots{dir: t.TempDir()}
	})
	member := leasedMember(t)
	member.Tier = pool.TierPaused
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.NoError(t, err)

	snaps := f.manager.cfg.Snapshots.(*fakeSnapshots)
	assert.Equal(t, []string{"/run/firecracker/slot-1.sock"}, snaps.resumedAt,
		"the paused member's VM is woken before the sandbox is recorded")
}

// TestAdoptDoesNotResumeARunningMember: a running member is already awake, and resuming it
// would be a wasted API call on every lease.
func TestAdoptDoesNotResumeARunningMember(t *testing.T) {
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.Snapshots = &fakeSnapshots{dir: t.TempDir()}
	})
	member := leasedMember(t) // TierRunning
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.NoError(t, err)
	assert.Empty(t, f.manager.cfg.Snapshots.(*fakeSnapshots).resumedAt,
		"a running member is not resumed again")
}

// TestAdoptRefusesAPausedMemberWithNoSnapshotManager: a node that cannot resume cannot
// lease a paused member, and saying so is better than recording a ready sandbox whose VM
// is asleep.
func TestAdoptRefusesAPausedMemberWithNoSnapshotManager(t *testing.T) {
	f := newFixture(t) // no cfg.Snapshots
	member := leasedMember(t)
	member.Tier = pool.TierPaused
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNotImplemented)

	_, found, err := f.store.Get("sbx-leased")
	require.NoError(t, err)
	assert.False(t, found, "and no sandbox record is written for it")
}

// TestTeardownOfALeasedSandboxStopsTheInstanceItReallyIs is why PoolInstanceID exists: a
// teardown keyed on the sandbox ID would look up "sbx-leased" in a registry that only
// knows "slot-1" and leave the VMM running. This is the failure the weak form of the
// rekey can cause, so it is the one worth a test.
func TestTeardownOfALeasedSandboxStopsTheInstanceItReallyIs(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.NoError(t, err)

	// The record can find its instance, which is the whole point of the field.
	stored, err := f.manager.Get("sbx-leased")
	require.NoError(t, err)
	inst, found, err := f.instances.Peek(stored.InstanceID())
	require.NoError(t, err)
	require.True(t, found, "the leased sandbox resolves to the instance it was booted as")
	assert.Equal(t, 4242, inst.PID)
	assert.Equal(t, "slot-1", inst.ID)

	// Deriving the ID instead — what a teardown that ignored PoolInstanceID would do —
	// finds nothing, which is precisely the leak.
	_, foundBySandboxID, err := f.instances.Peek(stored.ID)
	require.NoError(t, err)
	assert.False(t, foundBySandboxID, "the registry does not know the sandbox ID, only the slot")
}

// TestAdoptAppliesTheEgressPolicyToTheMembersNamespace: a leased sandbox gets the caller's
// allowlist applied to the namespace it already has, because the pool built that namespace
// for the member's own (empty) policy.
func TestAdoptAppliesTheEgressPolicyToTheMembersNamespace(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased", Allow: []string{"example.com:443"},
	})
	require.NoError(t, err)

	assert.Contains(t, f.network.attached, "slot-1",
		"the allowlist is attached under the member's slot ID, which names the real namespace")
}

// TestAdoptGivesALeasedSandboxTheNodesIdleTTL: a leased sandbox is reaped exactly like a
// created one, or a lease would be a way to hold a VM forever.
func TestAdoptGivesALeasedSandboxTheNodesIdleTTL(t *testing.T) {
	f := newFixtureWith(t, func(cfg *Config) {
		cfg.DefaultTTL = 90 * time.Minute
	})
	member := leasedMember(t)
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.NoError(t, err)

	stored, err := f.manager.Get("sbx-leased")
	require.NoError(t, err)
	assert.Equal(t, time.Duration(90*time.Minute), stored.TTL(), "the node's default idle TTL applies")
}

// TestAdoptPublishesACreatedChange: a leased sandbox appears on the node's event stream
// like any other created sandbox, or a watcher would miss it.
func TestAdoptPublishesACreatedChange(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)

	events := NewEvents()
	f.manager.cfg.Events = events
	ch, stop := events.Subscribe()
	defer stop()

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.NoError(t, err)

	select {
	case change := <-ch:
		assert.Equal(t, ChangeCreated, change.Kind)
		assert.Equal(t, "sbx-leased", change.ID)
	case <-time.After(time.Second):
		t.Fatal("a lease published no change")
	}
}

// TestAdoptFailsWhenTheInstanceCannotBeWritten: the instance record is re-owned first, so
// a registry that refuses the write fails the lease rather than leaving a sandbox recorded
// against an instance that still says "pool".
func TestAdoptFailsWhenTheInstanceCannotBeWritten(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)
	f.instances.writeErr = errors.New("the registry is read-only")

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read-only")

	_, found, err := f.store.Get("sbx-leased")
	require.NoError(t, err)
	assert.False(t, found, "no sandbox record is written when the instance cannot be re-owned")
}

// The pool interface is what the daemon would wire; this asserts the manager satisfies it,
// so a change to either side that breaks the pairing is a compile error rather than a
// surprise at run time.
var _ pool.Adopter = (*WarmPoolAdopter)(nil)

// And the Snapshotter seam the adopter resumes through is satisfied by the real manager.
var _ Snapshotter = (*snapshot.Manager)(nil)

// TestRemovingALeasedSandboxStopsTheSlotInstance drives the whole teardown, not just the
// lookup: Remove must find the VM the lease actually left behind and stop it. Without
// PoolInstanceID the registry is searched under the sandbox's own ID, finds nothing, and
// the VMM keeps running — a leak that leaves the /30, the disk and the cgroup behind it.
func TestRemovingALeasedSandboxStopsTheSlotInstance(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.NoError(t, err)

	var stopped []int
	original := stopVMM
	stopVMM = func(pid int, _ time.Duration) error {
		stopped = append(stopped, pid)
		return nil
	}
	t.Cleanup(func() { stopVMM = original })
	// The stub does not really kill anything, so the registry has to be told the process
	// is gone: teardown now reaches the instance record by the instance's own ID, and its
	// own guard refuses to free an instance it still believes is running.
	f.instances.alive = func(int) bool { return false }

	freed, err := f.manager.Remove(context.Background(), "sbx-leased")
	require.NoError(t, err)
	assert.Contains(t, stopped, 4242, "the leased sandbox's real VMM is stopped")
	assert.Equal(t, 4242, freed.PID)

	_, found, err := f.store.Get("sbx-leased")
	require.NoError(t, err)
	assert.False(t, found, "and its record is gone")
}

// TestRemovingALeasedSandboxFreesTheSlotResources is the other half of the teardown, and
// the half that is easy to get wrong: stopping the VMM is only step one. The namespace,
// the cgroup and the instance record are all named after the ID the member was *booted*
// with, and every one of those operations treats "nothing there" as success. So a teardown
// that derived those names from the sandbox ID would report a clean removal while the real
// namespace (with its tap0, /30 and nftables table), the real cgroup and the real instance
// record stayed alive — with the sandbox record deleted, nothing would name them again.
//
// Each assertion here fails on a teardown that uses rec.ID for the three: the fake network
// records the ID it was asked to detach, the cgroup is charted and reported in Freed, and
// the registry is checked afterwards.
func TestRemovingALeasedSandboxFreesTheSlotResources(t *testing.T) {
	f := newFixture(t)
	member := leasedMember(t)
	seedPoolInstance(t, f, member)

	_, err := f.manager.AdoptWarmPool().Adopt(context.Background(), member, pool.ClaimRequest{
		Key: member.Key, SandboxID: "sbx-leased",
	})
	require.NoError(t, err)

	original := stopVMM
	stopVMM = func(int, time.Duration) error { return nil }
	t.Cleanup(func() { stopVMM = original })
	// The stub does not really kill anything, so the registry must be told the process is
	// gone or its own teardown refuses to free a "live" instance.
	f.instances.alive = func(int) bool { return false }

	// A cgroup tree this test owns, with the instance's cgroup in it and nothing under the
	// sandbox's ID.
	tree := t.TempDir()
	previousBase := cgroupBase
	cgroupBase = tree
	t.Cleanup(func() { cgroupBase = previousBase })
	slotCgroup := filepath.Join(tree, f.manager.cfg.ParentCgroup, "slot-1")
	require.NoError(t, os.MkdirAll(slotCgroup, 0o755))

	freed, err := f.manager.Remove(context.Background(), "sbx-leased")
	require.NoError(t, err)

	// 1. The network is detached under the ID whose namespace exists.
	assert.Equal(t, []string{"slot-1"}, f.network.detached,
		"Detach is called with the instance ID; sbx-<sandbox id> never existed")
	assert.Equal(t, "/var/run/netns/sbx-slot-1", freed.NetNS)

	// 2. The cgroup removed is the instance's. The tree is moved somewhere writable and a
	// directory is created under the slot's name — nothing exists under the sandbox's —
	// so the assertion is about the directory a teardown really deleted, not a string it
	// computed.
	assert.Equal(t, slotCgroup, freed.Cgroup, "the cgroup removed is the one the jailer made for the slot")
	_, statErr := os.Stat(filepath.Join(cgroupBase, f.manager.cfg.ParentCgroup, "sbx-leased"))
	assert.True(t, os.IsNotExist(statErr), "and nothing was ever created under the sandbox ID")

	// 3. The instance record is gone, so the registry does not keep a stale pointer.
	_, found, err := f.instances.Peek("slot-1")
	require.NoError(t, err)
	assert.False(t, found, "the instance record is released")
	assert.True(t, freed.InstanceRecord)

	// And the sandbox's own record, which is keyed by its ID, is deleted as usual.
	_, found, err = f.store.Get("sbx-leased")
	require.NoError(t, err)
	assert.False(t, found)
}
