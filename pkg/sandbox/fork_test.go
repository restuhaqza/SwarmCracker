package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/restuhaqza/swarmcracker/pkg/agent"
	"github.com/restuhaqza/swarmcracker/pkg/checkpoint"
	"github.com/restuhaqza/swarmcracker/pkg/sandbox/netpolicy"
	"github.com/restuhaqza/swarmcracker/pkg/snapshot"
	"github.com/restuhaqza/swarmcracker/pkg/vminstance"
)

// fakeSnapshots is the snapshot manager as a test sees it: it produces the three files
// a checkpoint is made of, records that it did, and can be told to fail. It also proves
// the jail root it was handed, because a jailed create that is not told the jail takes
// the VM's files from the host's own disk.
type fakeSnapshots struct {
	dir      string
	jailRoot string
	copies   int
	created  []string
	deleted  []string
	err      error
	// omitDisk makes the working copy name a disk it never wrote: the publication
	// failure a checkpoint meets when the snapshot manager's copy is gone.
	omitDisk bool
	// omitState and omitMemory do the same for the other two files, so a publish that
	// cannot read what it was handed is reachable without a failing disk.
	omitState  bool
	omitMemory bool
	// deleteErr refuses the removal of the snapshot's own record: the working copy a
	// published checkpoint tries to forget.
	deleteErr error
	// paused is the VM state the fake reports, and the two slices are the sockets it was
	// asked to pause or resume — the order a caller drove them in.
	paused    bool
	pausedAt  []string
	resumedAt []string
	// onResume runs inside Resume before it returns, so a test can observe the
	// node's memory accounting at the moment a paused member is awake but its
	// sandbox record is not written yet.
	onResume func()
}

func (f *fakeSnapshots) CreateSnapshot(_ context.Context, instanceID, socketPath string, opts snapshot.CreateOptions) (*snapshot.SnapshotInfo, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.created = append(f.created, instanceID)
	f.jailRoot = opts.JailRoot

	id := fmt.Sprintf("snap-%04d", len(f.created))
	dir := filepath.Join(f.dir, id)
	require.NoError(nil, os.MkdirAll(dir, 0o700)) //nolint:errcheck // the fixture directory is the test's
	state := filepath.Join(dir, "vm.state")
	memory := filepath.Join(dir, "vm.mem")
	disk := filepath.Join(dir, "rootfs.ext4")
	for path, body := range map[string][]byte{
		state:  []byte(`{"devices":{"block":["/drives/rootfs.ext4"]}}`),
		memory: make([]byte, 5*checkpoint.ChunkSize+17),
	} {
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return nil, err
		}
	}
	if f.omitDisk {
		disk = filepath.Join(dir, "absent.ext4")
	}
	if opts.RootfsPath != "" && !f.omitDisk {
		source, err := os.ReadFile(opts.RootfsPath)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(disk, source, 0o600); err != nil {
			return nil, err
		}
	}
	f.copies++
	// The manager is handed paths for the files it should read back, which may name
	// files this fixture never wrote.
	statePath, memoryPath := state, memory
	if f.omitState {
		statePath = filepath.Join(dir, "absent.state")
	}
	if f.omitMemory {
		memoryPath = filepath.Join(dir, "absent.mem")
	}
	return &snapshot.SnapshotInfo{
		ID: id, TaskID: instanceID, CreatedAt: time.Now().UTC(),
		StatePath: statePath, MemoryPath: memoryPath, DiskPath: disk,
		RootfsPath: opts.RootfsPath, Jailed: opts.JailRoot != "",
		SizeBytes: int64(5*checkpoint.ChunkSize + 17),
	}, nil
}

func (f *fakeSnapshots) DeleteSnapshot(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return os.RemoveAll(filepath.Join(f.dir, id))
}

// The run-state half of the seam. A fake has no VM, so it records what it was asked to do
// and reports the state a test set, which is all a caller can observe anyway.
func (f *fakeSnapshots) Pause(_ context.Context, socketPath string) error {
	f.pausedAt = append(f.pausedAt, socketPath)
	if f.err != nil {
		return f.err
	}
	f.paused = true
	return nil
}

func (f *fakeSnapshots) Resume(_ context.Context, socketPath string) error {
	f.resumedAt = append(f.resumedAt, socketPath)
	if f.err != nil {
		return f.err
	}
	f.paused = false
	if f.onResume != nil {
		f.onResume()
	}
	return nil
}

func (f *fakeSnapshots) Paused(_ context.Context, _ string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return f.paused, nil
}

// forkNetwork is the node's sandbox networking as a test sees it: every sandbox gets a
// namespace, a tap, an address and a MAC of its own, which is the property a fork is
// judged on.
type forkNetwork struct {
	attached []string
	detached []string
	// err refuses every attach: the node's networking as a resource it cannot get.
	err error
}

func (n *forkNetwork) Attach(_ context.Context, id string, _ []string) (netpolicy.Network, error) {
	if n.err != nil {
		return netpolicy.Network{}, n.err
	}
	n.attached = append(n.attached, id)
	octet := len(n.attached)
	return netpolicy.Network{
		ID: id, Name: "sbx-" + id, NetNS: "/var/run/netns/sbx-" + id, Tap: "tap0",
		CIDR:    netip.MustParsePrefix(fmt.Sprintf("10.63.%d.0/30", octet)),
		Gateway: netip.MustParseAddr(fmt.Sprintf("10.63.%d.1", octet)),
		GuestIP: netip.MustParseAddr(fmt.Sprintf("10.63.%d.2", octet)),
		MAC:     fmt.Sprintf("02:00:00:00:%02x:01", octet),
	}, nil
}

func (n *forkNetwork) Detach(_ context.Context, id string) error {
	n.detached = append(n.detached, id)
	return nil
}

// SetInbound is the exposure half of the policy, which a fork never reaches: the ports a
// clone exposes are its own, opened by Expose on the clone.
func (n *forkNetwork) SetInbound(context.Context, string, string, []uint16) error { return nil }

// checkpointFixture is the fixture with the checkpoint halves wired: a record store, the
// D11 chunk store and a snapshot manager that produces files instead of a VM.
type checkpointFixture struct {
	*fixture
	snapshots *fakeSnapshots
	network   *forkNetwork
	blobs     *checkpoint.Local
}

func newCheckpointFixture(t *testing.T) *checkpointFixture {
	t.Helper()

	f := newFixture(t)
	snapshots := &fakeSnapshots{dir: filepath.Join(t.TempDir(), "snapshots")}
	require.NoError(t, os.MkdirAll(snapshots.dir, 0o755))
	network := &forkNetwork{}

	store, err := NewCheckpointStore(filepath.Join(t.TempDir(), DirNameCheckpoints))
	require.NoError(t, err)
	blobs, err := checkpoint.NewLocal(checkpoint.LocalConfig{Root: checkpoint.Dir(t.TempDir())})
	require.NoError(t, err)

	f.manager.cfg.Checkpoints = store
	f.manager.cfg.CheckpointBlobs = blobs
	f.manager.cfg.Snapshots = snapshots
	f.manager.cfg.Network = network
	return &checkpointFixture{fixture: f, snapshots: snapshots, network: network, blobs: blobs}
}

// readySandbox puts a sandbox in the state a checkpoint needs: ready, with a guest agent
// to ask, a running VMM to pause, a disk to copy and a credential to carry.
func (c *checkpointFixture) readySandbox(t *testing.T, id string) Record {
	t.Helper()

	disk := filepath.Join(t.TempDir(), id+".ext4")
	require.NoError(t, os.WriteFile(disk, []byte("the guest's disk, as it was"), 0o600))
	tokenFile := filepath.Join(t.TempDir(), id+".agent-token")
	require.NoError(t, agent.WriteTokenFile(tokenFile, "0123456789abcdef0123456789abcdef"))

	rec := testRecord(id)
	rec.State = StateReady
	rec.Disk, rec.AgentTokenFile = disk, tokenFile
	rec.JailRoot = filepath.Join(t.TempDir(), "jailer", id)
	rec.VsockPath = filepath.Join(t.TempDir(), id+".vsock")
	rec.NetNS, rec.TAP = "/var/run/netns/sbx-"+id, "tap0"
	rec.VCPUs, rec.MemoryMB = 2, 512
	rec.Kernel = c.manager.cfg.KernelPath
	rec.Egress = []string{"example.com:443"}
	require.NoError(t, c.store.Put(rec))
	require.NoError(t, c.instances.Put(vminstance.Instance{
		ID: id, Kind: vminstance.KindSandbox, PID: os.Getpid(),
		APISocket: filepath.Join(t.TempDir(), id+".sock"), NetNS: rec.NetNS, TAP: "tap0", Disk: disk,
	}))
	return rec
}

// stubQuiesce replaces the guest conversation with one that records the actions it was
// asked for, and can refuse.
func stubQuiesce(t *testing.T, refuse error) *[]string {
	t.Helper()

	var actions []string
	original := askGuestToQuiesce
	askGuestToQuiesce = func(_ context.Context, _ Record, action string) (agent.QuiesceReport, error) {
		actions = append(actions, action)
		if action == agent.QuiesceFreeze && refuse != nil {
			return agent.QuiesceReport{}, refuse
		}
		return agent.QuiesceReport{
			Action: action, Mode: agent.QuiesceModeFreeze, Mounts: []string{"/"},
		}, nil
	}
	t.Cleanup(func() { askGuestToQuiesce = original })
	return &actions
}

// TestCheckpointFreezesTakesTheImagesAndReleasesTheGuest pins the order that makes a
// checkpoint consistent: the guest is stopped before the snapshot manager is asked for
// anything, and it is released afterwards — including when the snapshot fails.
func TestCheckpointFreezesTakesTheImagesAndReleasesTheGuest(t *testing.T) {
	c := newCheckpointFixture(t)
	actions := stubQuiesce(t, nil)
	rec := c.readySandbox(t, "sbx-1")

	chk, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.NoError(t, err)

	assert.Equal(t, []string{agent.QuiesceFreeze, agent.QuiesceThaw}, *actions,
		"the guest is frozen first and released last")
	assert.Equal(t, []string{"sbx-1"}, c.snapshots.created)
	assert.Equal(t, rec.JailRoot, c.snapshots.jailRoot, "a jailed sandbox's checkpoint is taken with its jail")

	assert.Equal(t, "c1", chk.Name)
	assert.Equal(t, "sbx-1", chk.Sandbox)
	assert.Equal(t, rec.Template, chk.Template)
	assert.Equal(t, []string{"example.com:443"}, chk.Egress)
	assert.Equal(t, agent.QuiesceModeFreeze, chk.Quiesce.Mode)
	assert.Equal(t, []string{"/"}, chk.Quiesce.Mounts)
	assert.Equal(t, "0123456789abcdef0123456789abcdef", chk.Token,
		"a resumed guest still requires the credential it was booted with")
	assert.Greater(t, chk.SizeBytes, int64(0))

	// The images are the checkpoint's own files, and the memory image is stored in the
	// D11 format: chunks with a manifest, not one blob.
	state, err := os.ReadFile(chk.State)
	require.NoError(t, err)
	assert.Contains(t, string(state), "/drives/rootfs.ext4")
	require.NoError(t, chk.Mem.Validate())
	assert.GreaterOrEqual(t, len(chk.Mem.Chunks), 5, "5 MiB of memory is at least five 4 MiB chunks")
	assert.NotEmpty(t, chk.Mem.State.SHA256)
	_, err = os.Stat(chk.Disk)
	assert.NoError(t, err, "the checkpoint owns a disk copy")

	// The published record is what a fork reads, and the snapshot manager's working copy
	// is not a second thing: a fork must not be able to see the same checkpoint twice.
	stored, found, err := c.manager.cfg.Checkpoints.Get("c1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, chk.Mem.ID, stored.Mem.ID)
	assert.Len(t, c.snapshots.deleted, 1, "the snapshot manager's working copy is not a second index of the same checkpoint")
}

// TestCheckpointRefusesAGuestThatWillNotFreeze pins that consistency is a condition, not
// a best effort: an image of unknown consistency is not taken, and nothing is left
// behind for a fork to find.
func TestCheckpointRefusesAGuestThatWillNotFreeze(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, errors.New("the guest agent is gone"))
	c.readySandbox(t, "sbx-1")

	_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stop its writers")
	assert.Empty(t, c.snapshots.created, "no image is taken for a guest that is still writing")

	_, found, getErr := c.manager.cfg.Checkpoints.Get("c1")
	require.NoError(t, getErr)
	assert.False(t, found)
}

// TestCheckpointRefusesANameThatExists pins the identity rule: a checkpoint name names
// one checkpoint, and a second one under the same name would silently replace the image
// a fork may be about to use.
func TestCheckpointRefusesANameThatExists(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "sbx-1")

	_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.NoError(t, err)
	_, err = c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.ErrorIs(t, err, ErrExists)
}

// TestForkGivesEveryCloneAnIdentityOfItsOwnAndLeavesTheCheckpointAlone is the property
// acceptance #6 names: three independent sandboxes, each with its own namespace, address,
// MAC and disk — and the images they came from are read, never written.
func TestForkGivesEveryCloneAnIdentityOfItsOwnAndLeavesTheCheckpointAlone(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "sbx-1")

	chk, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.NoError(t, err)
	checkpointDisk, err := os.ReadFile(chk.Disk)
	require.NoError(t, err)

	forks, err := c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1", Count: 2})
	require.NoError(t, err)
	require.Len(t, forks, 2)

	seen := map[string]bool{}
	for _, rec := range forks {
		assert.Equal(t, StateReady, rec.State)
		assert.Equal(t, "c1", rec.ForkedFrom)
		assert.Equal(t, chk.Template, rec.Template)
		assert.Equal(t, chk.Egress, rec.Egress)
		assert.Equal(t, chk.VCPUs, rec.VCPUs)
		assert.NotEmpty(t, rec.NetNS)
		assert.True(t, seen[rec.MAC] == false, "a clone must not wear another clone's MAC")
		seen[rec.MAC] = true

		// Its own disk, with the checkpoint's bytes in it, and not the checkpoint's file.
		copied, err := os.ReadFile(rec.Disk)
		require.NoError(t, err)
		assert.True(t, string(copied) == string(checkpointDisk), "the clone resumes the checkpoint's disk")
		assert.NotEqual(t, chk.Disk, rec.Disk)
	}
	assert.Len(t, seen, 2, "two clones, two MACs")

	// The guest was asked for nothing: a fork resumes an image, it does not freeze a
	// running sandbox.
	require.Len(t, c.launcher.requests, 2)
	for _, req := range c.launcher.requests {
		assert.Equal(t, snapshot.ModeFork, req.Mode)
		assert.NotEmpty(t, req.State)
		assert.NotEmpty(t, req.Mem)
		assert.Equal(t, chk.Token, req.AgentToken, "a resumed guest is presented the credential it knows")
	}

	// The checkpoint is exactly as it was: a fork reads what it came from.
	stored, found, err := c.manager.cfg.Checkpoints.Get("c1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, chk.Mem.ID, stored.Mem.ID)
	after, err := os.ReadFile(chk.Disk)
	require.NoError(t, err)
	assert.Equal(t, checkpointDisk, after, "a fork must not write the checkpoint it came from")
}

// TestForkMaterializesTheImageFromTheChunkStore pins that a fork can be taken from a
// checkpoint other than the one the parent left behind: the state document and the memory
// image are read back out of the D11 store, verified against the manifest, and staged for
// the launcher as files, because a VMM cannot read a chunk index.
func TestForkStagesTheImagesFromTheChunkStore(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "sbx-1")
	_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.NoError(t, err)

	// The parent is gone: a checkpoint is an image, not a child of a record.
	require.NoError(t, c.store.Delete("sbx-1"))

	// What the launcher is handed is measured at the launch: the staging is the fork
	// call's, and it is gone once the call returns.
	var memorySize, stateSize int64
	c.launcher.onStart = func() {
		request := c.launcher.requests[len(c.launcher.requests)-1]
		if info, err := os.Stat(request.Mem); err == nil {
			memorySize = info.Size()
		}
		if info, err := os.Stat(request.State); err == nil {
			stateSize = info.Size()
		}
	}

	forks, err := c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1"})
	require.NoError(t, err)
	require.Len(t, forks, 1)

	assert.Equal(t, int64(5*checkpoint.ChunkSize+17), memorySize,
		"the staged memory image is the image the manifest describes, read back out of the chunk store")
	assert.Greater(t, stateSize, int64(0), "the state document is staged beside it")
	_, err = os.Stat(filepath.Dir(c.launcher.requests[0].Mem))
	assert.True(t, os.IsNotExist(err), "a fork call stages its images for itself and leaves none behind")
}

// TestForkRefusesAnImageThisNodeWasNotBuiltFor pins the pin check D11 requires: a
// checkpoint captured on another Firecracker or another kernel is refused before a byte
// of it is materialized, because resuming it would boot the node's own software against
// a guest that never ran there.
func TestForkRefusesAnImageThisNodeWasNotBuiltFor(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "sbx-1")
	chk, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.NoError(t, err)

	// A manifest whose pin names other software: the record is what a fork reads, so the
	// tampering is visible exactly where it would be in the world.
	chk.Mem.Pin.Kernel = "0000000000000000000000000000000000000000000000000000000000000000"
	require.NoError(t, c.manager.cfg.Checkpoints.Put(chk))

	_, err = c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1"})
	require.Error(t, err)
	assert.ErrorIs(t, err, checkpoint.ErrPinMismatch)
	assert.Empty(t, c.network.attached, "nothing is allocated for an image this node cannot resume")
}

// TestForkRefusesWhatItCannotDo pins the cheap refusals: a checkpoint that is not there,
// an id count that does not match, and a node with no checkpoint store at all.
func TestForkRefusesWhatItCannotDo(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "sbx-1")
	_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.NoError(t, err)

	_, err = c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "absent"})
	require.ErrorIs(t, err, ErrNotFound)

	_, err = c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1", Count: 2, IDs: []string{"one"}})
	require.ErrorIs(t, err, ErrInvalid)

	_, err = c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1", Count: -1})
	require.ErrorIs(t, err, ErrInvalid)

	bare := newFixture(t)
	_, err = bare.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1"})
	assert.ErrorIs(t, err, ErrNotImplemented)
	_, err = bare.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	assert.ErrorIs(t, err, ErrNotImplemented)
}

// TestAFailedForkLeavesNothing pins the failure path the create path already promises: a
// clone that cannot be resumed holds nothing — its network is detached with the record
// fail() frees, and no second clone is attempted under its name.
func TestAFailedForkLeavesNothing(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "sbx-1")
	_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.NoError(t, err)

	c.launcher.err = errors.New("the guest never answered")

	forks, err := c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1", IDs: []string{"clone-1"}})
	require.Error(t, err)
	t.Logf("fork error: %v", err)
	assert.Empty(t, forks)

	rec, getErr := c.manager.Get("clone-1")
	require.NoError(t, getErr)
	assert.Equal(t, StateFailed, rec.State)
	assert.Contains(t, rec.Reason, "never answered")
	assert.Empty(t, rec.Disk, "a failed clone holds no disk")
	assert.Equal(t, []string{"clone-1"}, c.network.detached, "its namespace is released with it")
	_, statErr := os.Stat(filepath.Join(c.manager.cfg.RootfsDir, DirName, "clone-1.ext4"))
	assert.True(t, os.IsNotExist(statErr))
}

// TestCheckpointStoreRoundTripAndRules pins the store a checkpoint lives in: one record
// per name, the validation a fork depends on, a listing that survives one bad record, and
// a delete that takes the whole directory.
func TestCheckpointStoreRoundTripAndRules(t *testing.T) {
	store, err := NewCheckpointStore(filepath.Join(t.TempDir(), DirNameCheckpoints))
	require.NoError(t, err)

	record := func(name string) CheckpointRecord {
		return CheckpointRecord{
			Name: name, Sandbox: "sbx-1", Template: "base@1", Kernel: "/boot/vmlinux",
			State: "/var/lib/x/state", Disk: "/var/lib/x/disk.ext4", Token: "0123456789abcdef",
			VsockPath: "/run/firecracker/sbx-1.vsock",
			Mem: checkpoint.Manifest{
				FormatVersion: checkpoint.FormatVersion, ID: name, TotalSize: 4,
				State:     checkpoint.State{Size: 2, SHA256: strings.Repeat("a", 64)},
				ChunkSize: checkpoint.ChunkSize, Chunks: []checkpoint.Digest{checkpoint.Digest(strings.Repeat("b", 64))},
				Pin: checkpoint.Pin{Firecracker: "vTEST", Kernel: strings.Repeat("c", 64)},
			},
		}
	}

	require.NoError(t, store.Put(record("c1")))
	got, found, err := store.Get("c1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "sbx-1", got.Sandbox)

	// A record a fork could not use is refused on write and on read alike.
	broken := record("c2")
	broken.Token = ""
	assert.Error(t, store.Put(broken))

	require.NoError(t, store.Put(record("c2")))
	require.NoError(t, os.WriteFile(filepath.Join(store.Path("c2"), "checkpoint.json"), []byte("{"), 0o600))
	list, skipped, err := store.List()
	require.NoError(t, err)
	assert.Len(t, list, 1, "one unreadable record must not hide the node's other checkpoints")
	assert.Len(t, skipped, 1)

	require.NoError(t, store.Delete("c1"))
	_, found, err = store.Get("c1")
	require.NoError(t, err)
	assert.False(t, found)
	_, statErr := os.Stat(store.Path("c1"))
	assert.True(t, os.IsNotExist(statErr))
}

// chunkFiles counts the memory-image chunks a node is holding: the shard directories the
// local store keeps them in, one file per chunk.
func chunkFiles(t *testing.T, root string) int {
	t.Helper()

	count := 0
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	for _, entry := range entries {
		if !entry.IsDir() || len(entry.Name()) != 2 {
			continue
		}
		shard, err := os.ReadDir(filepath.Join(root, entry.Name()))
		require.NoError(t, err)
		count += len(shard)
	}
	return count
}

// TestDeletingACheckpointFreesOnlyWhatNothingElseUses is the rule that keeps a shared
// memory image from being a leak or a corruption: two checkpoints of one sandbox are almost
// the same chunks, so deleting one frees its own files and no chunk the other still names —
// and deleting the last one takes the image with it. A delete that reported success while
// leaving 512 MiB unreachable would be the leak this test exists to prevent.
func TestDeletingACheckpointFreesOnlyWhatNothingElseUses(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "sbx-1")

	first, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.NoError(t, err)
	second, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c2")
	require.NoError(t, err)
	require.Equal(t, first.Mem.Chunks, second.Mem.Chunks, "the fixture's two images share their chunks")

	shared := chunkFiles(t, c.blobs.Root())
	require.NotZero(t, shared)

	released, err := c.manager.DeleteCheckpoint(context.Background(), "c1")
	require.NoError(t, err)

	assert.Positive(t, released.StateBytes, "the checkpoint's own state document is freed")
	assert.Positive(t, released.DiskBytes, "its own disk copy is freed")
	assert.Zero(t, released.ChunkBytes, "no chunk is freed while another checkpoint names it")
	assert.Zero(t, released.Chunks)
	assert.Positive(t, released.RetainedBytes, "the surviving image is reported as still referenced")
	assert.Equal(t, 1, released.Retained)
	assert.Equal(t, released.StateBytes+released.DiskBytes, released.FreedBytes)
	assert.Equal(t, shared, chunkFiles(t, c.blobs.Root()), "the shared chunks are still there for c2")

	// The record is gone, so nothing can fork what was deleted.
	_, found, err := c.manager.cfg.Checkpoints.Get("c1")
	require.NoError(t, err)
	assert.False(t, found)

	// The last checkpoint of that image takes it with it.
	released, err = c.manager.DeleteCheckpoint(context.Background(), "c2")
	require.NoError(t, err)
	assert.Positive(t, released.ChunkBytes, "the chunks nothing references are reclaimed")
	assert.Positive(t, released.Chunks)
	assert.Zero(t, released.Retained)
	assert.Zero(t, released.RetainedBytes)
	assert.Zero(t, chunkFiles(t, c.blobs.Root()), "nothing of the memory image is left")
	assert.Equal(t, released.StateBytes+released.DiskBytes+released.ChunkBytes, released.FreedBytes)

	// And a checkpoint that is not there is a refusal, not a silent success.
	_, err = c.manager.DeleteCheckpoint(context.Background(), "c2")
	assert.ErrorIs(t, err, ErrNotFound)
}

// TestCheckpointRefusesATemplateWhoseAgentCannotFreeze pins the per-call refusal: taking a
// checkpoint needs a guest that can stop its writers, so an agent that does not advertise
// quiesce fails this checkpoint — naming the capability — rather than being checkpointed
// unfrozen.
func TestCheckpointRefusesATemplateWhoseAgentCannotFreeze(t *testing.T) {
	c := newCheckpointFixture(t)
	original := askGuestToQuiesce
	askGuestToQuiesce = func(context.Context, Record, string) (agent.QuiesceReport, error) {
		return agent.QuiesceReport{}, &agent.Error{
			Code:    agent.CodeUnsupportedOp,
			Message: `quiesce: guest agent does not advertise op "quiesce" (caps: hello,exec,prepare)`,
		}
	}
	t.Cleanup(func() { askGuestToQuiesce = original })
	c.readySandbox(t, "sbx-1")

	_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "quiesce")
	assert.Contains(t, err.Error(), "caps:")
	assert.Empty(t, c.snapshots.created, "no image is taken of a guest that cannot be stopped")
}

// TestReconcileReclaimsChunksNoCheckpointNames is the leak that a delete never triggers: a
// checkpoint writes its chunks and then the manifest that names them, so a process killed
// in between leaves 4 MiB blocks no manifest references and no record names. The daemon's
// start pass is what reclaims them — and it must not touch a chunk a checkpoint does name.
func TestReconcileReclaimsChunksNoCheckpointNames(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "sbx-1")

	_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.NoError(t, err)
	named := chunkFiles(t, c.blobs.Root())
	require.NotZero(t, named)

	// A chunk written by a checkpoint that died before publishing its manifest: it is in
	// the store, and nothing names it.
	orphan := []byte("a chunk of an image whose manifest was never published")
	sum := sha256.Sum256(orphan)
	digest := checkpoint.Digest(hex.EncodeToString(sum[:]))
	require.NoError(t, c.blobs.PutChunk(context.Background(), digest, bytes.NewReader(orphan)))
	require.Equal(t, named+1, chunkFiles(t, c.blobs.Root()))

	report, err := c.manager.ReconcileCheckpoints(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, report.Blobs, "the chunk nothing named is reclaimed")
	assert.Equal(t, int64(len(orphan)), report.Bytes)
	assert.Equal(t, named, chunkFiles(t, c.blobs.Root()), "the chunk a checkpoint names is kept")

	// The checkpoint it belongs to still forks: the pass removes what nothing names and
	// nothing else.
	_, err = c.blobs.Chunk(context.Background(), digest)
	assert.Error(t, err, "the orphan is gone from the store")
	forks, err := c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1"})
	require.NoError(t, err)
	assert.Len(t, forks, 1)
	assert.Equal(t, "c1", forks[0].ForkedFrom)
}

// TestAFailedCheckpointLeavesNoChunkBehind is the leak a restart would only paper over: the
// memory image is written to the chunk store before the record exists, so a failure after
// that point — a publication step that cannot finish, not a dead process — would leave
// chunks no record names and no delete a caller could run. The failed call cleans up what
// it wrote, so the store is where it was and there is nothing for a sweep to find.
func TestAFailedCheckpointLeavesNoChunkBehind(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "sbx-1")

	_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "good")
	require.NoError(t, err)
	baseline := chunkFiles(t, c.blobs.Root())
	require.NotZero(t, baseline)

	// The snapshot manager's working copy names a disk it never wrote: the publication
	// fails after the memory image is stored and before the record exists, which is the
	// window a crash-free failure opens and a restart would only paper over.
	c.snapshots.omitDisk = true

	_, err = c.manager.Checkpoint(context.Background(), "sbx-1", "failed")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disk copy")

	assert.Equal(t, baseline, chunkFiles(t, c.blobs.Root()),
		"a checkpoint that failed publishes no chunk of its own")
	_, found, getErr := c.manager.cfg.Checkpoints.Get("failed")
	require.NoError(t, getErr)
	assert.False(t, found, "and no record")

	// Nothing was left for a sweep to find: the failed call took its own garbage with it.
	report, err := c.manager.ReconcileCheckpoints(context.Background())
	require.NoError(t, err)
	assert.Zero(t, report.Blobs, "the failed checkpoint left no chunk to reclaim later")
	assert.Zero(t, report.Bytes)

	// The checkpoint that succeeded is untouched and still forks.
	forks, err := c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "good"})
	require.NoError(t, err)
	assert.Len(t, forks, 1)
}

// TestCheckpointReadsTheCredentialBeforeTheImages pins both halves of the ordering: the
// record must carry the token the image's guest holds, so it is read before the images are
// taken (a rotation or rewrite in between would otherwise leave the record naming a
// credential the image never had) — and a sandbox without a usable one fails before it
// spends a gigabyte of images rather than after.
func TestCheckpointReadsTheCredentialBeforeTheImages(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	rec := c.readySandbox(t, "sbx-1")

	// A credential that cannot be read at all: the checkpoint must not reach the snapshot.
	require.NoError(t, os.Remove(rec.AgentTokenFile))
	_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent token")
	assert.Empty(t, c.snapshots.created, "the images are not taken for a sandbox with no credential")
	assert.Empty(t, c.network.attached)
}

// TestForkLaunchesOnTheCheckpointsVsockPath is the class of bug this record field exists
// for: Firecracker freezes a device's configuration in the snapshot state, so a resumed
// guest's muxer appears at the path the image recorded — not at one derived from the
// clone's own ID. Two clones share that string and each resolves it inside its own chroot,
// which is what keeps the second fork from reaching for the first one's socket.
func TestForkLaunchesOnTheCheckpointsVsockPath(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "parent")

	chk, err := c.manager.Checkpoint(context.Background(), "parent", "c1")
	require.NoError(t, err)
	assert.Equal(t, "/run/firecracker/parent.vsock", chk.VsockPath,
		"the checkpoint records the path the image froze, as the instance saw it")

	forks, err := c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1", Count: 2})
	require.NoError(t, err)
	require.Len(t, forks, 2)
	require.Len(t, c.launcher.requests, 2)
	for _, request := range c.launcher.requests {
		assert.Equal(t, chk.VsockPath, request.VsockPath,
			"the fork launches on the image's path, not on one guessed from its own id")
		assert.NotEqual(t, "/run/firecracker/"+request.InstanceID+".vsock", request.VsockPath)
	}
	// The same string twice, because the chroot is what differs: the resolved host path is
	// the clone's own.
	assert.Equal(t, c.launcher.requests[0].VsockPath, c.launcher.requests[1].VsockPath)
	assert.NotEqual(t, forks[0].ID, forks[1].ID)
}

// TestAForkGivesEachCloneItsOwnCredential pins the fourth frozen identity: the image carries
// the parent's agent token, so a clone must be handed a new one — a token the guest already
// holds leaves `prepare` nothing to rotate, and the launch fails its adoption check. Two
// clones must not end up with one credential between them either.
func TestAForkGivesEachCloneItsOwnCredential(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "parent")

	chk, err := c.manager.Checkpoint(context.Background(), "parent", "c1")
	require.NoError(t, err)
	require.NotEmpty(t, chk.Token)

	forks, err := c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1", Count: 2})
	require.NoError(t, err)
	require.Len(t, forks, 2)

	seen := map[string]bool{}
	for _, rec := range forks {
		require.NotEmpty(t, rec.AgentTokenFile)
		token, found, readErr := agent.ReadTokenFile(rec.AgentTokenFile)
		require.NoError(t, readErr)
		require.True(t, found, "the clone's own credential is on the host, beside its muxer")
		assert.NotEqual(t, chk.Token, token, "a clone must not keep the credential its image carried")
		assert.False(t, seen[token], "two clones, two credentials")
		seen[token] = true

		// And the identity the launcher was given carried it: that is what `prepare`
		// rotates to, and what the guest must end up holding.
		var launched identityFor
		for _, request := range c.launcher.requests {
			if request.InstanceID == rec.ID {
				launched = identityFor{token: request.Identity.Token}
			}
		}
		assert.Equal(t, token, launched.token)
	}
}

// identityFor is just the field these assertions read, so the loop above stays readable.
type identityFor struct{ token string }

// TestTheThawAfterAForkDialsWithTheClonesCredential pins the ordering that makes "ready"
// honest: the host's copy of the clone's credential is written before anything dials with
// it, so the release that runs before markReady is a real authenticated call rather than
// one whose failure is logged as a warning while the sandbox reports ready.
func TestTheThawAfterAForkDialsWithTheClonesCredential(t *testing.T) {
	c := newCheckpointFixture(t)
	c.readySandbox(t, "parent")

	// The stub records what the dial would have presented: the token file beside the muxer
	// at the moment of each call.
	type call struct {
		action    string
		token     string
		vsockPath string
	}
	var calls []call
	original := askGuestToQuiesce
	askGuestToQuiesce = func(_ context.Context, rec Record, action string) (agent.QuiesceReport, error) {
		token, _, _ := agent.ReadTokenFile(rec.AgentTokenFile)
		calls = append(calls, call{action: action, token: token, vsockPath: rec.VsockPath})
		return agent.QuiesceReport{Action: action, Mode: agent.QuiesceModeFreeze, Mounts: []string{"/"}}, nil
	}
	t.Cleanup(func() { askGuestToQuiesce = original })

	chk, err := c.manager.Checkpoint(context.Background(), "parent", "c1")
	require.NoError(t, err)
	forks, err := c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1"})
	require.NoError(t, err)
	require.Len(t, forks, 1)

	require.NotEmpty(t, calls)
	thaw := calls[len(calls)-1]
	assert.Equal(t, agent.QuiesceThaw, thaw.action)
	assert.NotEmpty(t, thaw.token, "the release is authenticated: its token file exists when it dials")
	assert.NotEqual(t, chk.Token, thaw.token, "and it presents the clone's credential, not the checkpoint's")
	// The address, not only the credential: a dial with no path is a call that fails and
	// reads as a warning while the sandbox reports ready.
	assert.NotEmpty(t, thaw.vsockPath, "the release has an address to dial")
	assert.Equal(t, forks[0].VsockPath, thaw.vsockPath, "and it is the clone's own muxer")
	assert.NotEqual(t, "/run/firecracker/parent.vsock", thaw.vsockPath, "not the path the image recorded for the parent's chroot")
}

// TestAForkWhoseReleaseFailsIsNotReady pins why the release is no longer a warning: a clone
// whose writers are still blocked is not a usable sandbox, so a thaw that fails fails the
// fork and frees it — and a fork that answers ready therefore proves its release ran.
func TestAForkWhoseReleaseFailsIsNotReady(t *testing.T) {
	c := newCheckpointFixture(t)
	stubQuiesce(t, nil)
	c.readySandbox(t, "parent")
	_, err := c.manager.Checkpoint(context.Background(), "parent", "c1")
	require.NoError(t, err)

	original := askGuestToQuiesce
	askGuestToQuiesce = func(_ context.Context, _ Record, action string) (agent.QuiesceReport, error) {
		if action == agent.QuiesceThaw {
			return agent.QuiesceReport{}, &agent.Error{Code: agent.CodeInternal, Message: "the guest refused the release"}
		}
		return agent.QuiesceReport{Action: action, Mode: agent.QuiesceModeFreeze, Mounts: []string{"/"}}, nil
	}
	t.Cleanup(func() { askGuestToQuiesce = original })

	// The node's own budget is what ends the retries, not the caller's: the API sets no
	// deadline on a handler, so a fork that relied on one would never answer a client that
	// kept its connection open. The test shrinks that bound instead of supplying one, so
	// what it proves is the bound production has.
	shrinkReleaseBudget(t)
	forks, err := c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1", IDs: []string{"clone-1"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "release the writers")
	assert.Empty(t, forks)

	rec, getErr := c.manager.Get("clone-1")
	require.NoError(t, getErr)
	assert.Equal(t, StateFailed, rec.State)
	assert.Contains(t, rec.Reason, "release the writers")
}

// shrinkReleaseBudget lowers the release's budget for one test, so a fork whose release never
// succeeds finishes in a test rather than in thirty seconds. It is the production bound the
// code applies; the test only makes it short enough to wait for.
func shrinkReleaseBudget(t *testing.T) {
	t.Helper()
	original := releaseBudget
	releaseBudget = 1500 * time.Millisecond
	t.Cleanup(func() { releaseBudget = original })
}

// TestAForkRetriesTheReleaseOnceBeforeGivingUp pins the retry the resumed channel needs: a
// restore loses roughly one request in three (Firecracker documents the packet loss), and a
// thaw is one request. A clone whose release succeeded on a retry is ready; one that never
// succeeds is not, and the error carries the last attempt.
func TestAForkRetriesTheReleaseOnceBeforeGivingUp(t *testing.T) {
	shrinkReleaseBudget(t)

	releaseWith := func(t *testing.T, failures int) (*Record, error) {
		t.Helper()
		c := newCheckpointFixture(t)
		stubQuiesce(t, nil)
		c.readySandbox(t, "parent")
		_, err := c.manager.Checkpoint(context.Background(), "parent", "c1")
		require.NoError(t, err)

		original := askGuestToQuiesce
		refusals := 0
		askGuestToQuiesce = func(_ context.Context, _ Record, action string) (agent.QuiesceReport, error) {
			if action == agent.QuiesceThaw && refusals < failures {
				refusals++
				return agent.QuiesceReport{}, &agent.Error{Code: agent.CodeInternal, Message: "a lost packet"}
			}
			return agent.QuiesceReport{Action: action, Mode: agent.QuiesceModeFreeze, Mounts: []string{"/"}}, nil
		}
		t.Cleanup(func() { askGuestToQuiesce = original })

		forks, err := c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1"})
		if err != nil {
			return nil, err
		}
		require.Len(t, forks, 1)
		return &forks[0], nil
	}

	// One lost packet: the launch retries and the clone is ready.
	ready, err := releaseWith(t, 1)
	require.NoError(t, err)
	require.NotNil(t, ready)
	assert.Equal(t, StateReady, ready.State)

	// A release that never succeeds fails the fork, with the last attempt in the error.
	// A release that never succeeds: the node's budget ends the retries, and the error
	// carries the attempt that was last refused.
	_, err = releaseWith(t, 1000)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "release the writers")
	assert.Contains(t, err.Error(), "a lost packet")
}

// TestForkAdmitsACloneAgainstTheNodesMaximumLifetime is the fork side of the lifetime
// ceiling: a clone is a sandbox, so it is admitted like one — it carries the node's
// ceiling on its own record as its deadline, and a fork asking for a longer life than the
// node grants is refused before an image is staged or a clone exists.
func TestForkAdmitsACloneAgainstTheNodesMaximumLifetime(t *testing.T) {
	c := newCheckpointFixture(t)
	c.manager.cfg.MaxTTL = time.Hour
	stubQuiesce(t, nil)
	c.readySandbox(t, "sbx-1")

	_, err := c.manager.Checkpoint(context.Background(), "sbx-1", "c1")
	require.NoError(t, err)

	// A fork that asks for more life than the node grants leaves nothing behind: no
	// clone, no staged image, and the checkpoint it would have resumed is untouched.
	_, err = c.manager.Fork(context.Background(), ForkRequest{
		Checkpoint: "c1", Count: 2, MaxTTL: 2 * time.Hour,
	})
	require.Error(t, err)
	var tooLong *MaxTTLError
	require.ErrorAs(t, err, &tooLong)
	assert.Equal(t, time.Hour, tooLong.Limit)

	records, _, err := c.store.List()
	require.NoError(t, err)
	assert.Len(t, records, 1, "the fork was refused before a clone's record existed")
	assert.Empty(t, c.network.attached, "a refused fork attaches no namespace")

	// The same fork, inside the ceiling, goes through and every clone carries the
	// ceiling as its own deadline.
	forks, err := c.manager.Fork(context.Background(), ForkRequest{Checkpoint: "c1", Count: 2})
	require.NoError(t, err)
	require.Len(t, forks, 2)
	for _, rec := range forks {
		assert.Equal(t, int64(3600), rec.MaxTTLSeconds)
		assert.Equal(t, rec.Created.Add(time.Hour), rec.MaxDeadline())
	}
}
