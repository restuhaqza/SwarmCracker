// Package snapshot provides VM snapshot and restore functionality for SwarmCracker.
//
// It manages the lifecycle of Firecracker microVM snapshots, including creation,
// restoration, listing, deletion, and cleanup of old snapshots.
//
// The Firecracker snapshot API works as follows:
//  1. PATCH /vm — pause the VM
//  2. PUT /snapshot/create — write state and memory for the paused VM
//  3. copy the task disk, still paused, so the two images are one instant
//  4. PATCH /vm — resume
//  5. start firecracker --api-sock <socket>
//  6. PUT /snapshot/load — load memory backend into the restored VM
package snapshot

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/restuhaqza/swarmcracker/pkg/config"
	"github.com/restuhaqza/swarmcracker/pkg/runtime"
	"github.com/rs/zerolog/log"
)

// Sentinel errors classify a store failure for callers that must answer a
// stable code rather than inspect an error string. The messages are the leading
// phrase of the wrapped failure, so wrapping with %w both keeps the text
// readable and makes errors.Is work.
var (
	// ErrNotFound means the store holds no snapshot with that ID.
	ErrNotFound = errors.New("snapshot not found")
	// ErrSocketMissing means the task's Firecracker API socket is gone, so the
	// VM a snapshot would need is no longer running.
	ErrSocketMissing = errors.New("firecracker socket not found")
	// ErrSnapshotIncomplete means a snapshot's files (state, memory or rootfs)
	// are missing or unusable.
	ErrSnapshotIncomplete = errors.New("snapshot is incomplete")
	// ErrChecksumMismatch means the state file no longer matches the checksum
	// recorded at snapshot time.
	ErrChecksumMismatch = errors.New("state file checksum mismatch")
	// ErrInvalidSnapshotID means the ID is not one safe path segment in the
	// shape this package generates. It is checked before any filesystem join, so
	// ".", "..", a separator or a Windows-style separator can never address a
	// directory outside the snapshot root.
	ErrInvalidSnapshotID = errors.New("invalid snapshot ID")
	// ErrJailedSnapshot means the snapshot was taken inside a jailer chroot, so the
	// paths it resolves — its block device above all — are the jail's names
	// (/drives/rootfs.ext4) rather than host paths. Such a checkpoint loads in a
	// jail; a VMM started outside one would resolve those names against the host's
	// own root, so the restore refuses instead of starting a VM it cannot feed.
	ErrJailedSnapshot = errors.New("snapshot was taken inside a jail")
	// ErrSharedDisk means a copy's destination already is the source file — the
	// same path, or a hard link to it. Writing it would overwrite the disk being
	// copied, which is the disk a checkpoint recorded or the one another instance
	// is running on, so the copy is refused instead.
	ErrSharedDisk = errors.New("the copy's destination is its source")
	// ErrNoRestoredVM means this manager tracks no restored VM for the task: it
	// was never restored here, it was already stopped, or the daemon that
	// restored it is gone. A restored VM starts outside SwarmKit's task
	// lifecycle, so the in-memory map is the only record this package keeps.
	ErrNoRestoredVM = errors.New("no restored VM")
)

// snapshotIDPattern is the exact shape generateSnapshotID produces. It is
// deliberately narrower than the wire rule in pkg/api/v1: the node is the store,
// so only an ID this package could have written is accepted here.
var snapshotIDPattern = regexp.MustCompile(`^snap-[0-9a-f]{16}$`)

// ValidSnapshotID reports whether id is a well-formed snapshot ID: exactly the
// shape generateSnapshotID writes, one safe path segment. It is the single
// validator for the package and for callers that reject an ID before any
// filesystem join (the CLI does, so a usage error never loads configuration).
func ValidSnapshotID(id string) bool {
	return snapshotIDPattern.MatchString(id)
}

// SnapshotInfo holds metadata about a VM snapshot.
//
//nolint:revive // Stuttering name is acceptable here for package clarity
type SnapshotInfo struct {
	// ID is the unique identifier for this snapshot.
	ID string `json:"id"`

	// TaskID is the SwarmKit task ID this snapshot was created from.
	TaskID string `json:"task_id"`

	// ServiceID is the SwarmKit service ID.
	ServiceID string `json:"service_id"`

	// NodeID is the node where the VM was running.
	NodeID string `json:"node_id"`

	// CreatedAt is when the snapshot was taken.
	CreatedAt time.Time `json:"created_at"`

	// MemoryPath is the absolute path to the memory snapshot file.
	MemoryPath string `json:"memory_path"`

	// StatePath is the absolute path to the VM state snapshot file.
	StatePath string `json:"state_path"`

	// SizeBytes is the total size of the snapshot (memory + state + disk copy).
	SizeBytes int64 `json:"size_bytes"`

	// VCPUCount is the number of vCPUs the VM had at snapshot time.
	VCPUCount int `json:"vcpu_count"`

	// MemoryMB is the memory size in MiB at snapshot time.
	MemoryMB int `json:"memory_mb"`

	// RootfsPath is the path to the rootfs image the VM was using.
	RootfsPath string `json:"rootfs_path"`

	// Jailed records that the checkpoint was taken inside a jailer chroot, so the
	// paths it resolves — the block device, the kernel, the API socket — are the
	// jail's names (/drives/rootfs.ext4 and so on) rather than host paths. Such a
	// checkpoint loads in any jail that stages those names, under any uid and on
	// any node, and cannot be loaded directly: a VMM outside a chroot would
	// resolve them against the host's own root.
	Jailed bool `json:"jailed,omitempty"`

	// DiskPath is the snapshot-owned copy of the task disk, normally
	// <SnapshotDir>/<id>/rootfs.ext4. A Firecracker snapshot captures memory and
	// device state only, so without this copy a restore depends on the executor
	// keeping the original disk. Empty for snapshots taken before disk copies
	// existed; those restore exactly as they did.
	DiskPath string `json:"disk_path,omitempty"`

	// DiskCopy records how the snapshot-owned disk copy (DiskPath) was made: a
	// reflink that shares the source's blocks, a sparse copy that keeps the holes,
	// or a full byte copy. It is what makes a pause duration attributable — a
	// reflink costs no data, and on a filesystem without reflink the same snapshot
	// costs its disk's size — so an operator measuring a slow checkpoint can tell
	// storage from product.
	//
	// It is a pointer on purpose, and the load rule is part of the format:
	//
	//   - nil means unknown: a metadata.json written before this field existed.
	//     Read it as unknown, never as CopyNone. Such a record does have a disk
	//     copy (DiskPath says so); only the mode went unrecorded, and reporting
	//     "no copy was made" for it would be a worse answer than "not recorded".
	//   - non-nil CopyNone means no copy was made, which happens when the create
	//     knows no disk path. That is a fact about this snapshot, not an absence
	//     of information, so it is recorded rather than left nil.
	//
	// A plain CopyMode could not express both: CopyNone is the zero value, so
	// every older record would decode as "no copy was made" — the one answer that
	// is certainly wrong for a snapshot whose DiskPath names a file.
	DiskCopy *CopyMode `json:"disk_copy,omitempty"`

	// Checksum is the SHA-256 checksum of the state file for integrity verification.
	Checksum string `json:"checksum"`

	// Metadata holds arbitrary key-value metadata.
	Metadata map[string]string `json:"metadata,omitempty"`
}

// SnapshotFilter filters snapshot listings.
//
//nolint:revive // Stuttering name is acceptable here for package clarity
type SnapshotFilter struct {
	TaskID    string
	ServiceID string
	NodeID    string
	Since     time.Time // Only snapshots created after this time
	Before    time.Time // Only snapshots created before this time
}

// SnapshotConfig holds snapshot configuration.
//
//nolint:revive // Stuttering name is acceptable here for package clarity
type SnapshotConfig struct {
	Enabled      bool          `yaml:"enabled"`
	SnapshotDir  string        `yaml:"snapshot_dir"`
	MaxSnapshots int           `yaml:"max_snapshots"` // Per service, 0 = unlimited
	MaxAge       time.Duration `yaml:"max_age"`       // 0 = unlimited
	AutoSnapshot bool          `yaml:"auto_snapshot"` // Auto-snapshot on successful start
	Compress     bool          `yaml:"compress"`      // Gzip compress memory snapshots
}

// DefaultSnapshotConfig returns sensible defaults.
func DefaultSnapshotConfig() SnapshotConfig {
	return SnapshotConfig{
		Enabled:      false,
		SnapshotDir:  config.DefaultSnapshotDir,
		MaxSnapshots: 3,
		MaxAge:       168 * time.Hour, // 7 days
		AutoSnapshot: false,
		Compress:     false,
	}
}

type CreateOptions struct {
	ServiceID string
	NodeID    string
	VCPUCount int
	MemoryMB  int

	// RootfsPath is the disk the VM boots or resumes from, as the caller handed
	// it to the launcher that started the VM. A create copies it into the
	// snapshot so the snapshot is a restore point on its own. A jailed create
	// ignores it: the disk the guest has been writing is the copy inside the jail
	// (see JailRoot).
	RootfsPath string

	// JailRoot is the host jail the VM runs in, as JailedLauncher.JailRoot
	// reports it: the chroot is <JailRoot>/root. Empty means the VM runs directly
	// on the host, which is what every caller that does not use the jailer does.
	//
	// When set, the VM's files are the jail's: /snapshot/vm.state,
	// /snapshot/vm.mem and /drives/rootfs.ext4 inside its chroot. Firecracker
	// resolves every path it is given inside the chroot, so the create names those
	// paths — which is what the checkpoint then records, and what lets it load in
	// another jail, under another uid, on another node — and copies the disk the
	// guest actually wrote out of the jail instead of RootfsPath, which is only
	// the pre-boot file this node staged from.
	JailRoot string

	Metadata map[string]string
}

// mkdirTemp, renameDir and removeAll are seams for the failure paths of create
// and delete. Root ignores the directory permission bits a test would otherwise
// rely on, so the tests inject the failure here instead of chmod-ing a directory.
var (
	mkdirTemp = os.MkdirTemp
	renameDir = os.Rename
	removeAll = os.RemoveAll
)

// Manager manages VM snapshot lifecycle.
type Manager struct {
	config SnapshotConfig

	// createMu serializes creates. A create pauses a VM, copies a whole disk and
	// publishes one directory; two of them interleaving on one node would pause a
	// VM twice and race the directory reservation, so this is held for the whole
	// operation.
	createMu sync.Mutex

	// mu guards the short critical sections: a listing, a delete, the
	// restored-process map and the restore/stop lock map. It is deliberately not
	// held across a create's disk copy, which can run for minutes, so a copy does
	// not block ListSnapshots (and therefore the broker's list and delete).
	// Publication is a single rename, so a reader sees either no snapshot or a
	// complete one without the lock.
	mu                sync.Mutex
	restoredProcesses map[string]*restoredVM // taskID -> process and socket
	restoredLocks     map[string]*sync.Mutex // taskID -> restore/stop serialization
}

// restoredVM is one Firecracker process a restore started, together with the API
// socket it owns. The socket travels with the process because the stop path has
// to unlink it under the same per-task lock a restore holds: unlinking outside
// that lock could delete the socket a concurrent restore just created.
type restoredVM struct {
	proc       *os.Process
	socketPath string
}

// TrackRestoredProcess registers a restored VM process for lifecycle tracking.
// socketPath is the API socket the process owns; empty means the caller has none,
// and StopRestored then leaves the filesystem alone.
func (m *Manager) TrackRestoredProcess(taskID string, proc *os.Process, socketPath string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trackRestoredLocked(taskID, proc, socketPath)
}

// trackRestoredLocked records one restored VM. Caller must hold m.mu.
func (m *Manager) trackRestoredLocked(taskID string, proc *os.Process, socketPath string) {
	if m.restoredProcesses == nil {
		m.restoredProcesses = make(map[string]*restoredVM)
	}
	m.restoredProcesses[taskID] = &restoredVM{proc: proc, socketPath: socketPath}
}

// restoredLock returns the mutex that serializes a restore and a stop for one
// task. Both touch the same socket path, so a stop must never run between a
// restore's unlink and its new process. The map is bounded by the tasks this
// daemon has restored, exactly like the process map.
func (m *Manager) restoredLock(taskID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.restoredLocks == nil {
		m.restoredLocks = make(map[string]*sync.Mutex)
	}
	lock, ok := m.restoredLocks[taskID]
	if !ok {
		lock = &sync.Mutex{}
		m.restoredLocks[taskID] = lock
	}
	return lock
}

// restoredStopTimeout is the graceful window a restored VM gets after SIGTERM
// before it is killed. Firecracker has no shutdown handshake, but the guest may
// still flush its filesystems, so the same ten seconds a stopped task gets is
// applied here.
const restoredStopTimeout = 10 * time.Second

// restoredStopPoll is how often the stop loop re-checks whether the process is
// gone. It only bounds how late the SIGKILL can be.
const restoredStopPoll = 50 * time.Millisecond

// StopRestored stops the restored VM tracked for taskID: SIGTERM, wait up to
// restoredStopTimeout for it to exit, then SIGKILL, and only then remove the map
// entry and unlink the VM's own socket. The whole sequence holds the task's
// restore/stop lock, so it can never unlink a socket a concurrent restore just
// created. A failed signal keeps the entry: the process may still be alive, and a
// later stop must be able to retry it.
func (m *Manager) StopRestored(taskID string) error {
	lock := m.restoredLock(taskID)
	lock.Lock()
	defer lock.Unlock()

	m.mu.Lock()
	vm, tracked := m.restoredProcesses[taskID]
	m.mu.Unlock()

	if !tracked || vm == nil || vm.proc == nil {
		return fmt.Errorf("%w: task %q has no restored VM on this node", ErrNoRestoredVM, taskID)
	}

	log.Info().Str("task_id", taskID).Int("pid", vm.proc.Pid).Msg("Stopping restored VM")

	if err := StopProcess(vm.proc); err != nil {
		// The process is still there or its fate is unknown, so the entry stays
		// and the caller can retry. Dropping it here would make the VM
		// unreachable while its PID may still be alive.
		return fmt.Errorf("failed to stop the restored VM for task %q: %w", taskID, err)
	}

	// The process is confirmed gone (StopProcess treats os.ErrProcessDone as
	// gone), so the entry is dropped now and a second stop answers
	// ErrNoRestoredVM instead of signalling a PID the OS may have reused.
	m.mu.Lock()
	delete(m.restoredProcesses, taskID)
	m.mu.Unlock()

	// The socket is this manager's file, so the stop owns its removal while it
	// still holds the restore/stop lock. Best effort: the VM is already stopped.
	if vm.socketPath != "" {
		if err := os.Remove(vm.socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warn().Err(err).Str("socket", vm.socketPath).
				Msg("Failed to remove the restored VM socket")
		}
	}

	log.Info().Str("task_id", taskID).Int("pid", vm.proc.Pid).Msg("Restored VM stopped")
	return nil
}

// signalProcess delivers one signal to a process. It is a variable only so a test
// can force a failed SIGTERM and prove the map entry survives for a retry;
// production never replaces it.
var signalProcess = func(proc *os.Process, sig syscall.Signal) error {
	return proc.Signal(sig)
}

// StopProcess terminates one VM process: SIGTERM, a bounded wait for it to exit,
// then SIGKILL. A process that already exited is success, because the caller
// asked for the end state. It is exported for the CLI's local stop-restored path,
// which resolves the PID itself; both entry points must apply the same signals
// and the same grace window.
func StopProcess(proc *os.Process) error {
	if proc == nil {
		return nil
	}

	if err := signalProcess(proc, syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return fmt.Errorf("signal SIGTERM: %w", err)
	}

	if waitForProcessExit(proc.Pid, restoredStopTimeout) {
		return nil
	}

	log.Warn().Int("pid", proc.Pid).
		Dur("grace", restoredStopTimeout).
		Msg("VM did not exit after SIGTERM; killing it")
	if err := signalProcess(proc, syscall.SIGKILL); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("signal SIGKILL: %w", err)
	}

	// The kill is immediate: a process that ignores SIGKILL because it is stuck
	// in the kernel is not going to answer this call either. The caller drops its
	// map entry only after this returns nil, so a retry is still possible on error.
	return nil
}

// waitForProcessExit polls until pid is gone or timeout expires, reporting
// whether it exited in time.
func waitForProcessExit(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if !processAlive(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(restoredStopPoll)
	}
}

func NewManager(config SnapshotConfig) (*Manager, error) {
	if config.SnapshotDir == "" {
		config.SnapshotDir = DefaultSnapshotConfig().SnapshotDir
	}

	if err := os.MkdirAll(config.SnapshotDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create snapshot directory %s: %w", config.SnapshotDir, err)
	}

	sweepLeftovers(config.SnapshotDir)

	return &Manager{config: config}, nil
}

// stagingPrefix names the directory a create builds in. It is never a snapshot:
// a snapshot directory appears with one rename after its metadata is written, so
// a crash mid-copy leaves only this prefix behind and never a directory that
// looks like a snapshot.
const stagingPrefix = "snapshot-staging-"

// stagingSweepAge bounds how long a leftover directory may sit unused before
// NewManager removes it. The guard matters because a create can be in flight in
// another process — the daemon copying a multi-GB disk while an operator runs a
// CLI command that constructs its own manager — and that create's staging (or
// freshly reserved) directory is only seconds old when the copy starts.
const stagingSweepAge = time.Hour

// sweepLeftovers removes the directories a crashed create left behind, so an
// aborted copy costs at most stagingSweepAge of disk instead of leaking forever.
// Two shapes are leftovers: a staging directory, which never holds metadata, and
// a reserved snap-<16 hex> directory without metadata.json. A published snapshot
// always has metadata.json and is never touched, a directory younger than
// stagingSweepAge may belong to a create running in another process, and a
// directory the store could not have named is never swept. Failures are logged,
// never returned: a leftover directory must not stop a manager (and therefore the
// node's snapshot store) from starting.
func sweepLeftovers(snapshotDir string) {
	entries, err := os.ReadDir(snapshotDir)
	if err != nil {
		return
	}

	cutoff := time.Now().Add(-stagingSweepAge)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()

		switch {
		case strings.HasPrefix(name, stagingPrefix):
			// Always a leftover: a staging directory is renamed away on success.
		case snapshotIDPattern.MatchString(name):
			if _, err := os.Stat(filepath.Join(snapshotDir, name, metadataFile)); err == nil {
				continue // a published snapshot, complete and restorable
			}
		default:
			continue
		}

		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		dir := filepath.Join(snapshotDir, name)
		if err := os.RemoveAll(dir); err != nil {
			log.Warn().Err(err).Str("dir", dir).Msg("Failed to remove a leftover snapshot directory")
			continue
		}
		log.Info().Str("dir", dir).Msg("Removed a leftover snapshot directory")
	}
}

// CreateSnapshot snapshots a running VM via the Firecracker API.
//
// The VM is paused for the whole operation: state and memory are written by
// PUT /snapshot/create, then the task disk is copied, and only then is the VM
// resumed. Copying the disk after a resume would leave the memory image at time
// T and the disk at T+copy, so a restore could flush page-cache data from the
// memory image over newer disk state. The snapshot is built in a staging
// directory and published with one rename, so an interrupted create leaves no
// snapshot-shaped directory and no metadata.
func (m *Manager) CreateSnapshot(
	ctx context.Context,
	taskID, socketPath string,
	opts CreateOptions,
) (*SnapshotInfo, error) {
	m.createMu.Lock()
	defer m.createMu.Unlock()

	if socketPath == "" {
		return nil, fmt.Errorf("socket path is required")
	}

	// Verify socket exists
	if _, err := os.Stat(socketPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("%w: %s", ErrSocketMissing, socketPath)
	}

	// Create a staging directory for the snapshot
	stagingDir, err := mkdirTemp(m.config.SnapshotDir, stagingPrefix)
	if err != nil {
		return nil, fmt.Errorf("failed to create staging directory: %w", err)
	}

	stagingStatePath := filepath.Join(stagingDir, "vm.state")
	stagingMemoryPath := filepath.Join(stagingDir, "vm.mem")
	stagingDiskPath := filepath.Join(stagingDir, diskFileName)

	// published is set once the staging directory has become the snapshot
	// directory. Until then every exit path removes the staging directory, so a
	// failed create leaves nothing behind.
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	// A jailed VM's files are the jail's, not the node's. Resolving them here, before
	// the VM is paused, is what keeps a wrong jail root from costing a pause/resume.
	targets, err := resolveCreateTargets(opts, stagingStatePath, stagingMemoryPath)
	if err != nil {
		return nil, err
	}

	log.Info().
		Str("task_id", taskID).
		Str("socket", socketPath).
		Msg("Creating VM snapshot")

	// Pause for the whole window. The deferred resume is the guarantee that the
	// VM is woken on every exit path, including a cancelled request and a failed
	// copy; the explicit resume below ends the window as soon as the snapshot is
	// published.
	vm, err := pauseForSnapshot(ctx, socketPath)
	if err != nil {
		return nil, err
	}
	defer vm.resume()

	// Call Firecracker snapshot API
	if err := putSnapshotCreate(ctx, socketPath, targets.writeState, targets.writeMem); err != nil {
		return nil, fmt.Errorf("failed to create snapshot via Firecracker API: %w", err)
	}

	// A jailed checkpoint was written inside the chroot; the snapshot owns a copy of
	// it from here on.
	if err := copyCheckpointOutOfJail(ctx, targets, stagingStatePath, stagingMemoryPath); err != nil {
		return nil, err
	}

	// A Firecracker snapshot is memory and device state: the block device still
	// points at the task disk, which the executor deletes with the task. Copy it
	// now, while the VM is still paused, so the snapshot is a restore point on its
	// own and both images describe the same instant. Failure means the snapshot
	// would be unusable after cleanup, so no snapshot is kept at all.
	diskSize, diskCopy, err := copySnapshotDisk(ctx, targets.disk, stagingDiskPath)
	if err != nil {
		return nil, err
	}

	stateSize, memorySize, checksum, err := statCheckpoint(stagingStatePath, stagingMemoryPath)
	if err != nil {
		return nil, err
	}

	// Reserve a final directory with a fresh ID. A directory that is already there
	// belongs to another snapshot and is never reused.
	snapshotID, snapshotDir, err := m.reserveSnapshotDir()
	if err != nil {
		return nil, err
	}

	// From here on the reserved directory belongs to this create; any failure
	// removes it so no reader ever sees a snapshot without metadata.
	keepDir := false
	defer func() {
		if !keepDir {
			_ = os.RemoveAll(snapshotDir)
		}
	}()

	var diskPath string
	if targets.disk != "" {
		diskPath = filepath.Join(snapshotDir, diskFileName)
	}

	info := &SnapshotInfo{
		ID:         snapshotID,
		TaskID:     taskID,
		ServiceID:  opts.ServiceID,
		NodeID:     opts.NodeID,
		CreatedAt:  time.Now().UTC(),
		MemoryPath: filepath.Join(snapshotDir, "vm.mem"),
		StatePath:  filepath.Join(snapshotDir, "vm.state"),
		SizeBytes:  stateSize + memorySize + diskSize,
		VCPUCount:  opts.VCPUCount,
		MemoryMB:   opts.MemoryMB,
		RootfsPath: targets.rootfs,
		Jailed:     targets.jailState != "",
		DiskPath:   diskPath,
		DiskCopy:   &diskCopy,
		Checksum:   checksum,
		Metadata:   opts.Metadata,
	}

	// Metadata is written inside the staging directory but records the final
	// paths, so the rename below publishes a directory that is already complete:
	// the snapshot becomes visible in one step, with its metadata.
	if err := saveMetadata(stagingDir, info); err != nil {
		return nil, fmt.Errorf("failed to save snapshot metadata: %w", err)
	}

	if err := m.publishSnapshot(stagingDir, snapshotDir); err != nil {
		return nil, err
	}
	published = true
	keepDir = true

	// The snapshot exists on disk; the VM does not need to stay paused while old
	// snapshots are swept.
	vm.resume()

	// Enforce max snapshots per service
	if m.config.MaxSnapshots > 0 && info.ServiceID != "" {
		m.enforceMaxSnapshotsLocked(info.ServiceID)
	}

	log.Info().
		Str("snapshot_id", snapshotID).
		Str("task_id", taskID).
		Int64("size_bytes", info.SizeBytes).
		Str("disk_copy", string(diskCopy)).
		Msg("Snapshot created successfully")

	return info, nil
}

// copySnapshotDisk copies the disk a create owns into the snapshot's staging
// directory and reports its size and how the copy was made. An empty source means
// the snapshot holds no disk copy, which is what a create that knows no disk path
// produces — reported as CopyNone, because that is a fact about this snapshot and
// not a missing answer.
//
// The mode comes from the copy itself rather than being inferred afterwards: it is
// a reflink only if the filesystem shared the blocks, and only the call that made
// the copy knows which it got. Re-deriving it here would be a second source of
// truth for the one number an operator uses to tell storage from product.
func copySnapshotDisk(ctx context.Context, source, dest string) (int64, CopyMode, error) {
	if source == "" {
		return 0, CopyNone, nil
	}
	mode, err := copyDiskFile(ctx, source, dest)
	if err != nil {
		return 0, CopyNone, fmt.Errorf("failed to copy task disk %s into the snapshot: %w", source, err)
	}
	size, err := fileSize(dest)
	if err != nil {
		return 0, mode, fmt.Errorf("failed to stat snapshot disk copy: %w", err)
	}
	return size, mode, nil
}

// statCheckpoint reports a completed checkpoint's file sizes and the checksum of its
// state file, which is what the metadata records so a restore can tell a state file
// was modified after the snapshot was published.
func statCheckpoint(statePath, memPath string) (stateSize, memorySize int64, checksum string, err error) {
	if stateSize, err = fileSize(statePath); err != nil {
		return 0, 0, "", fmt.Errorf("failed to stat state file: %w", err)
	}
	if memorySize, err = fileSize(memPath); err != nil {
		return 0, 0, "", fmt.Errorf("failed to stat memory file: %w", err)
	}
	if checksum, err = sha256File(statePath); err != nil {
		return 0, 0, "", fmt.Errorf("failed to checksum state file: %w", err)
	}
	return stateSize, memorySize, checksum, nil
}

// createTargets is how one create names the files it produces. A VM this node
// launched directly writes the checkpoint into the snapshot's own staging directory
// and its disk is the file the caller passed. A VM running in a jail writes the
// jail's paths — so the checkpoint records names another jail can honour, under
// another uid and on another node — and its disk is the copy the guest has been
// writing inside that chroot, not the pre-boot file the caller staged from
// (SBX-022).
type createTargets struct {
	// writeState and writeMem are the paths Firecracker is told to write.
	writeState, writeMem string

	// jailState and jailMem are the host paths that hold the two files after a
	// jailed create, and empty when the VM runs directly: then Firecracker wrote
	// them into the staging directory itself.
	jailState, jailMem string

	// disk is the host path of the disk the snapshot copies.
	disk string

	// rootfs is the block-device path the checkpoint records, and the path a
	// restore has to give the VM.
	rootfs string
}

// resolveCreateTargets maps a create's options onto the paths it writes, reads back
// and copies. The jail root is checked here, before the VM is paused.
func resolveCreateTargets(opts CreateOptions, stagingState, stagingMem string) (createTargets, error) {
	if opts.JailRoot == "" {
		return createTargets{
			writeState: stagingState,
			writeMem:   stagingMem,
			disk:       opts.RootfsPath,
			rootfs:     opts.RootfsPath,
		}, nil
	}

	chroot, err := jailedCreateChroot(opts.JailRoot)
	if err != nil {
		return createTargets{}, err
	}
	return createTargets{
		writeState: jailedStatePath,
		writeMem:   jailedMemPath,
		jailState:  chrootPath(chroot, jailedStatePath),
		jailMem:    chrootPath(chroot, jailedMemPath),
		disk:       chrootPath(chroot, jailedRootfsPath),
		rootfs:     jailedRootfsPath,
	}, nil
}

// copyCheckpointOutOfJail copies a jailed VM's state and memory into the snapshot's
// own files, while the VM is still paused so both images are the same instant, and
// then drops the jail's copies: the snapshot owns the checkpoint, and a second
// memory image per create would otherwise sit in the chroot until the instance
// stops. It is a no-op for a VM that runs directly, which wrote the staging files
// itself.
func copyCheckpointOutOfJail(ctx context.Context, targets createTargets, statePath, memPath string) error {
	if targets.jailState == "" {
		return nil
	}
	for _, file := range []struct{ src, dst string }{
		{src: targets.jailState, dst: statePath},
		{src: targets.jailMem, dst: memPath},
	} {
		if _, err := copyFile(ctx, file.src, file.dst); err != nil {
			return fmt.Errorf("failed to copy %s out of the jail: %w", file.src, err)
		}
		_ = os.Remove(file.src)
	}
	return nil
}

// publishSnapshot makes a fully built staging directory visible as the snapshot
// directory with one rename. The reserved directory is empty, so removing it and
// renaming in its place loses nothing, and a reader (or a crash) sees either no
// snapshot or a complete one — never a directory without metadata.
func (m *Manager) publishSnapshot(stagingDir, snapshotDir string) error {
	if err := os.Remove(snapshotDir); err != nil {
		return fmt.Errorf("failed to prepare snapshot directory: %w", err)
	}
	if err := renameDir(stagingDir, snapshotDir); err != nil {
		return fmt.Errorf("failed to publish snapshot directory: %w", err)
	}
	return nil
}

// reserveSnapshotDir creates and returns a snapshot ID and its directory. The
// directory is created with mkdir, not mkdirall: an ID that already has a
// directory is retried with a new ID rather than reused, because overwriting it
// would silently destroy a valid restore point. Caller must hold m.createMu.
func (m *Manager) reserveSnapshotDir() (id string, dir string, err error) {
	for attempt := 0; attempt < snapshotIDAttempts; attempt++ {
		id = generateSnapshotID()
		dir = filepath.Join(m.config.SnapshotDir, id)
		if mkErr := os.Mkdir(dir, 0o755); mkErr != nil {
			if errors.Is(mkErr, os.ErrExist) {
				continue
			}
			return "", "", fmt.Errorf("failed to create snapshot directory: %w", mkErr)
		}
		return id, dir, nil
	}
	return "", "", fmt.Errorf("failed to allocate a unique snapshot directory after %d attempts", snapshotIDAttempts)
}

// RestoreFromSnapshot restores a VM from a snapshot.
//
// It starts a fresh Firecracker process (no devices configured) and asks it to
// load the snapshot's state and memory via the /snapshot/load API, which also
// restores device config and resumes the VM. Modern Firecracker has no
// `--snapshot` CLI flag, so the state is applied purely through the API.
//
// The restored VM's console is not written anywhere; RestoreFromSnapshotWithLog
// is the variant a task restore uses, because a task's console has to outlive the
// VM for `vm logs` to read it. This wrapper keeps every existing caller unchanged.
func (m *Manager) RestoreFromSnapshot(
	ctx context.Context,
	info *SnapshotInfo,
	socketPath string,
) error {
	return m.RestoreFromSnapshotWithLog(ctx, info, socketPath, "")
}

// RestoreFromSnapshotWithLog is RestoreFromSnapshot with the console log path the
// snapshot's task would have had.
//
// consolePath is where the restored VM's serial console is written, the same
// `<logDir>/<taskID>.log` file a booted VM writes, so a task that was moved is
// readable with `vm logs` like any other task on this node. An empty path keeps
// the console detached, which is what a snapshot restored outside a task (the
// experimental API, a test) wants.
//
// The console file is opened before Firecracker starts and closed when its process
// exits, which is the process's lifetime rather than this call's: the VM outlives
// the restore. A console path that cannot be opened fails the restore before any
// process exists, because a moved task whose logs answer 404 is the failure this
// option exists to prevent.
//
// # What a restore here cannot check
//
// A snapshot carries no pin. SnapshotInfo names the state document, the memory
// image and the disk the source VM recorded, and says nothing about the
// Firecracker version or the kernel that wrote them — the state file records
// them in its own binary form, which is not a pin this package can compare. So
// this restore cannot refuse a checkpoint taken on other host software, and it
// does not pretend to: what it verifies is that its own files are present and
// that the state document still hashes to the checksum the snapshot recorded.
//
// The pin is checked where a node decides what to load, and there are two such
// places, neither of them here: a template is held to the node's software by
// golden.Resolve, which is the only path to a template, and a checkpoint in the
// chunked format that carries a pin (pkg/checkpoint.Manifest.VerifyPin) is held
// to it by whoever reads its manifest before loading it. A caller that hands
// this method a SnapshotInfo assembled outside those paths has skipped the check
// itself; the honest fix there is to check the artifact's pin before calling
// this, not to teach this method a pin that its input does not carry.
func (m *Manager) RestoreFromSnapshotWithLog(
	ctx context.Context,
	info *SnapshotInfo,
	socketPath string,
	consolePath string,
) error {
	if info == nil {
		return fmt.Errorf("snapshot info is required")
	}

	// Verify snapshot files exist
	if _, err := os.Stat(info.StatePath); os.IsNotExist(err) {
		return fmt.Errorf("%w: state file not found: %s", ErrSnapshotIncomplete, info.StatePath)
	}
	if _, err := os.Stat(info.MemoryPath); os.IsNotExist(err) {
		return fmt.Errorf("%w: memory file not found: %s", ErrSnapshotIncomplete, info.MemoryPath)
	}

	// Verify checksum
	if info.Checksum != "" {
		checksum, err := sha256File(info.StatePath)
		if err != nil {
			return fmt.Errorf("failed to verify state checksum: %w", err)
		}
		if checksum != info.Checksum {
			return fmt.Errorf("%w: expected %s, got %s", ErrChecksumMismatch, info.Checksum, checksum)
		}
	}

	// Give the restored VM's block device the disk it expects: a snapshot that
	// owns a copy writes it over the recorded path, a legacy one needs the
	// original still in place.
	if err := ensureRestoredDisk(ctx, info); err != nil {
		return err
	}

	// A restore and a stop share this task's socket path and process entry, so
	// they are serialized from here on: a stop that ran between the unlink below
	// and the new process would unlink the socket the restore had just created.
	restoreLock := m.restoredLock(info.TaskID)
	restoreLock.Lock()
	defer restoreLock.Unlock()

	log.Info().
		Str("snapshot_id", info.ID).
		Str("task_id", info.TaskID).
		Str("socket", socketPath).
		Msg("Restoring VM from snapshot")

	// Clean up the two host-side paths a previous VMM leaves beside this one.
	//
	// The API socket is the path this restore is about to bind. The muxer is the
	// one a restore of the task's own snapshot binds, <socketDir>/<taskID>.vsock
	// (runtime.VsockPath): a VMM that crashed leaves that file behind, and the
	// restored Firecracker cannot bind it again — the restore fails with EADDRINUSE
	// before the guest ever resumes (#159). The task's own VM is not running: both
	// callers refuse that before reaching here, so no live backend owns either path.
	// Removing them here rather than in each caller is what keeps the local CLI's
	// restore and the node broker's from disagreeing about it.
	//
	// A restore that loads another task's VM — a migration — names the source's
	// muxer inside the checkpoint, so this removal is a no-op for it and that path
	// owns the file.
	os.Remove(socketPath)
	staleVsock := runtime.VsockPath(filepath.Dir(socketPath), info.TaskID)
	if err := os.Remove(staleVsock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear the stale vsock muxer %s: %w", staleVsock, err)
	}

	// Start a fresh Firecracker process. The snapshot state (including block
	// devices and kernel) is applied through the API below; do NOT pass a
	// config or the removed --snapshot flag.
	fcBinary, err := exec.LookPath("firecracker")
	if err != nil {
		return fmt.Errorf("firecracker binary not found in PATH: %w", err)
	}

	cmd, err := startRestoredFirecracker(fcBinary, socketPath, consolePath)
	if err != nil {
		return err
	}
	proc := cmd.Process

	// Track the restored VM process and the socket it owns, so a later stop can
	// reach both under this task's lock.
	m.mu.Lock()
	m.trackRestoredLocked(info.TaskID, proc, socketPath)
	m.mu.Unlock()

	// Ensure cleanup on failure
	startErr := false
	defer func() {
		if startErr {
			if killErr := proc.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
				log.Warn().Err(killErr).Msg("Failed to kill firecracker in snapshot cleanup")
			}
			// The process is gone, so its entry must not outlive this attempt: a
			// later stop would resolve the task to a PID the OS may have reused.
			m.mu.Lock()
			delete(m.restoredProcesses, info.TaskID)
			m.mu.Unlock()
			if remErr := os.Remove(socketPath); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
				log.Warn().Err(remErr).Msg("Failed to remove socket in snapshot cleanup")
			}
		}
	}()

	// Wait for API server
	if err := waitForSocket(socketPath, 10*time.Second); err != nil {
		startErr = true
		return fmt.Errorf("firecracker API not ready after restore: %w", err)
	}

	// Load the snapshot state and memory via /snapshot/load. The payload sets
	// resume_vm=true, so the VM is running once this returns.
	if err := callSnapshotLoad(ctx, socketPath, info.StatePath, info.MemoryPath); err != nil {
		startErr = true
		return fmt.Errorf("failed to load snapshot memory: %w", err)
	}

	log.Info().
		Str("snapshot_id", info.ID).
		Msg("VM restored from snapshot successfully")

	return nil
}

// startRestoredFirecracker starts the Firecracker process a restore loads into, with the
// task's console log attached. The caller tracks and reaps the process.
//
// The console file is opened before the start, because Firecracker writes the guest's
// ttyS0 to its stdout from the first byte and a file opened after the fact would miss the
// output `vm logs` is read for. It is closed when the process exits, not when this
// returns: the VM outlives the restore. A console path that cannot be opened fails here,
// before a process exists, so the caller is told the task would have had no logs.
//
// The daemon owns the process, so it reaps it: without a Wait every stop or failed load
// would leave a zombie under the daemon. Wait is also what marks the *os.Process done,
// which makes the stop path's Signal report os.ErrProcessDone — the "already stopped"
// answer it treats as success.
func startRestoredFirecracker(fcBinary, socketPath, consolePath string) (*exec.Cmd, error) {
	console, err := openRestoredConsole(consolePath)
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(fcBinary, "--api-sock", socketPath)
	if console != nil {
		cmd.Stdout = console
	}
	if err := cmd.Start(); err != nil {
		if console != nil {
			_ = console.Close()
		}
		return nil, fmt.Errorf("failed to start firecracker for restore: %w", err)
	}

	proc := cmd.Process
	go func() {
		if waitErr := cmd.Wait(); waitErr != nil {
			log.Debug().Err(waitErr).Int("pid", proc.Pid).
				Msg("Restored firecracker process exited")
		}
		// Closing here is what keeps a since-restored VM's log file from being held
		// open for the life of the daemon.
		if console != nil {
			_ = console.Close()
		}
	}()
	return cmd, nil
}

// openRestoredConsole opens the console log file a restored VM writes to, in the
// same shape the boot path uses (VMMManager.openLogFile): append, 0644, and a
// boundary marker when the file already has output so a task restored twice does
// not look like one continuous run.
//
// An empty path returns (nil, nil): the console is simply not captured. A path that
// cannot be created is an error, not a warning — the caller asked for the task's
// logs and silently getting none is the 404 this option exists to prevent.
func openRestoredConsole(path string) (*os.File, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("failed to create the console log directory for %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("failed to open the console log %s: %w", path, err)
	}
	// Only a file that already has output needs a boundary. Writing the marker is
	// best effort: a failure must not fail the restore over a log nicety.
	if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 {
		_, _ = fmt.Fprintf(f, "\n=== swarmcracker: console restarted at %s (earlier output kept) ===\n",
			time.Now().UTC().Format(time.RFC3339))
	}
	return f, nil
}

// ensureRestoredDisk gives the VM the restore is about to start the disk its
// block device points at.
//
// A snapshot that owns a copy always writes that copy to the recorded path, even
// when a file is already there. Nothing removes a restored VM's disk when it
// stops, so after one restore the path holds the previous VM's writes: reusing it
// would pair this snapshot's memory image with a disk it never saw, and the guest
// could flush stale page-cache data over it. The bytes are copied to a temporary
// file beside the target and renamed over it, so a failure leaves the previous
// disk untouched.
//
// A snapshot with no copy predates disk copies and keeps the old rule: the
// original disk has to still exist, because there is nothing to restore it from.
func ensureRestoredDisk(ctx context.Context, info *SnapshotInfo) error {
	if info.Jailed {
		// Deliberate: this restore starts a VMM outside a chroot, and the
		// checkpoint resolves its block device inside one. Materialising the copy
		// at that name would write it to the host's own root, and Firecracker
		// would open that path rather than the file this restore wrote. A jailed
		// checkpoint loads through the jailed launcher, which stages the disk at
		// the path the checkpoint names inside the instance's own jail.
		return fmt.Errorf("%w: %s resolves its block device to %s, so restore it with the jailed launcher (JailedLauncher), which stages the disk at that path in the instance's own jail",
			ErrJailedSnapshot, info.ID, info.RootfsPath)
	}

	if info.RootfsPath == "" {
		if info.DiskPath == "" {
			// Neither recorded: a snapshot of a VM the executor did not own a
			// disk for. There is nothing to materialise and nothing to check.
			return nil
		}
		return fmt.Errorf("%w: snapshot holds a disk copy at %s but records no path to restore it to",
			ErrSnapshotIncomplete, info.DiskPath)
	}

	if info.DiskPath == "" {
		if _, rootfsErr := os.Stat(info.RootfsPath); rootfsErr != nil {
			return fmt.Errorf("%w: snapshot rootfs not found at %s: %v", ErrSnapshotIncomplete, info.RootfsPath, rootfsErr)
		}
		return nil
	}

	if _, copyErr := os.Stat(info.DiskPath); copyErr != nil {
		return fmt.Errorf("%w: snapshot disk copy %s not found: %v", ErrSnapshotIncomplete, info.DiskPath, copyErr)
	}
	if err := replaceFile(ctx, info.DiskPath, info.RootfsPath); err != nil {
		return fmt.Errorf("failed to restore task disk from snapshot: %w", err)
	}

	log.Info().
		Str("snapshot_id", info.ID).
		Str("rootfs_path", info.RootfsPath).
		Msg("Restored the task disk from the snapshot copy")
	return nil
}

// ListSnapshots lists snapshots matching the given filter.
func (m *Manager) ListSnapshots(filter SnapshotFilter) ([]*SnapshotInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.listSnapshotsUnlocked(filter)
}

// listSnapshotsUnlocked lists snapshots without acquiring the lock.
// Caller must hold m.mu.
func (m *Manager) listSnapshotsUnlocked(filter SnapshotFilter) ([]*SnapshotInfo, error) {
	entries, err := os.ReadDir(m.config.SnapshotDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read snapshot directory: %w", err)
	}

	var snapshots []*SnapshotInfo

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		snapshotDir := filepath.Join(m.config.SnapshotDir, entry.Name())
		info, err := loadMetadata(snapshotDir)
		if err != nil {
			log.Debug().Err(err).Str("dir", snapshotDir).Msg("Skipping invalid snapshot directory")
			continue
		}

		if matchesFilter(info, filter) {
			snapshots = append(snapshots, info)
		}
	}

	// Sort by creation time, newest first
	sort.Slice(snapshots, func(i, j int) bool {
		return snapshots[i].CreatedAt.After(snapshots[j].CreatedAt)
	})

	return snapshots, nil
}

// DeleteSnapshot removes a snapshot by ID.
//
// The ID is validated before the filesystem join: an ID is one directory name,
// and "..", "/" or a Windows-style separator would address something outside
// the snapshot root.
func (m *Manager) DeleteSnapshot(_ context.Context, snapshotID string) error {
	if !ValidSnapshotID(snapshotID) {
		return fmt.Errorf("%w: %q", ErrInvalidSnapshotID, snapshotID)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	snapshotDir := filepath.Join(m.config.SnapshotDir, snapshotID)

	if _, err := os.Stat(snapshotDir); os.IsNotExist(err) {
		return fmt.Errorf("%w: %s", ErrNotFound, snapshotID)
	}

	log.Info().Str("snapshot_id", snapshotID).Msg("Deleting snapshot")

	if err := removeAll(snapshotDir); err != nil {
		return fmt.Errorf("failed to delete snapshot: %w", err)
	}

	return nil
}

// CleanupOldSnapshots removes snapshots older than maxAge.
// Returns the number of snapshots removed and bytes freed.
func (m *Manager) CleanupOldSnapshots(ctx context.Context, maxAge time.Duration) (int, int64, error) {
	if maxAge <= 0 {
		maxAge = m.config.MaxAge
	}
	if maxAge <= 0 {
		return 0, 0, nil
	}

	snapshots, err := m.ListSnapshots(SnapshotFilter{})
	if err != nil {
		return 0, 0, err
	}

	cutoff := time.Now().UTC().Add(-maxAge)
	var removed int
	var freed int64

	for _, snap := range snapshots {
		if snap.CreatedAt.Before(cutoff) {
			if err := m.DeleteSnapshot(ctx, snap.ID); err != nil {
				log.Warn().Err(err).Str("snapshot_id", snap.ID).Msg("Failed to delete old snapshot")
				continue
			}
			removed++
			freed += snap.SizeBytes
		}
	}

	if removed > 0 {
		log.Info().
			Int("removed", removed).
			Int64("bytes_freed", freed).
			Str("max_age", maxAge.String()).
			Msg("Cleaned up old snapshots")
	}

	return removed, freed, nil
}

// enforceMaxSnapshotsLocked applies the per-service limit under m.mu. A create
// calls it after publication, so the new snapshot is visible to the sweep.
func (m *Manager) enforceMaxSnapshotsLocked(serviceID string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.enforceMaxSnapshots(serviceID)
}

// enforceMaxSnapshots removes the oldest snapshots for a service when the limit is exceeded.
// Caller must hold m.mu.
func (m *Manager) enforceMaxSnapshots(serviceID string) {
	snapshots, err := m.listSnapshotsUnlocked(SnapshotFilter{ServiceID: serviceID})
	if err != nil {
		log.Warn().Err(err).Str("service_id", serviceID).Msg("Failed to list snapshots for cleanup")
		return
	}

	maxSnapshots := m.config.MaxSnapshots
	if maxSnapshots <= 0 || len(snapshots) <= maxSnapshots {
		return
	}

	// Remove oldest snapshots (list is sorted newest first)
	toRemove := len(snapshots) - maxSnapshots
	var freed int64
	for i := len(snapshots) - 1; i >= len(snapshots)-toRemove; i-- {
		snap := snapshots[i]
		// A metadata file is node-local data, but it is still the input to a
		// RemoveAll below: an ID that is not one safe directory name must never
		// reach the join, even when the file was written by other software.
		if !ValidSnapshotID(snap.ID) {
			log.Warn().Str("snapshot_id", snap.ID).Msg("Skipping snapshot with an invalid ID")
			continue
		}
		snapshotDir := filepath.Join(m.config.SnapshotDir, snap.ID)
		if err := os.RemoveAll(snapshotDir); err != nil {
			log.Warn().Err(err).Str("snapshot_id", snap.ID).Msg("Failed to remove old snapshot")
			continue
		}
		freed += snap.SizeBytes
	}

	log.Info().
		Str("service_id", serviceID).
		Int("removed", toRemove).
		Int64("bytes_freed", freed).
		Msg("Enforced max snapshot limit")
}

// --- Firecracker API calls ---

// Pause stops a running VM's vCPUs through PATCH /vm (Firecracker v1.14.0+), leaving its
// memory resident and its devices untouched. It is the counterpart of Resume and the
// primitive a warm pool's idle policy is built on; CreateSnapshot uses the same call, so
// there is one implementation of "pause this VM" rather than two that could drift.
//
// It does not stop the VMM process and does not free the guest's memory: a paused VM still
// holds everything it held while running. Freeing that is a snapshot's job, not a pause's.
func (m *Manager) Pause(ctx context.Context, socketPath string) error {
	return pauseVM(ctx, socketPath)
}

// Resume restarts a paused VM's vCPUs through PATCH /vm (Firecracker v1.14.0+).
//
// It is idempotent at the Firecracker API: resuming a VM that is already running succeeds
// and changes nothing, so a caller that is unsure whether its pause landed can resume
// unconditionally rather than guess. Resuming a VM that never existed fails, which is the
// one case worth an error.
func (m *Manager) Resume(ctx context.Context, socketPath string) error {
	return resumeVM(ctx, socketPath)
}

// Paused reports whether the VM behind socketPath is paused, by reading the instance
// state from GET /vm. It exists so a caller that finds a VM — after a restart, or from a
// record another process wrote — can learn its state instead of assuming one: treating a
// running VM as paused wastes a resume, and treating a paused one as running means an
// operation blocks until something wakes it.
func (m *Manager) Paused(ctx context.Context, socketPath string) (bool, error) {
	state, err := readVMState(ctx, socketPath)
	if err != nil {
		return false, err
	}
	return state == "Paused", nil
}

// pauseVM pauses the VM via PATCH /vm endpoint (Firecracker v1.14.0+).
func pauseVM(ctx context.Context, socketPath string) error {
	payload := map[string]interface{}{
		"state": "Paused",
	}
	return patchFirecrackerAPI(ctx, socketPath, "/vm", payload)
}

// resumeVM resumes the VM via PATCH /vm endpoint (Firecracker v1.14.0+).
func resumeVM(ctx context.Context, socketPath string) error {
	payload := map[string]interface{}{
		"state": "Resumed",
	}
	return patchFirecrackerAPI(ctx, socketPath, "/vm", payload)
}

// pausedVM is a VM a create paused and must wake again. resume is idempotent:
// the deferred call is the guarantee, and the explicit call after the disk copy
// is what keeps the pause window to the snapshot itself.
type pausedVM struct {
	ctx        context.Context
	socketPath string
	resumeOnce sync.Once
}

// pauseForSnapshot pauses the VM (required before /snapshot/create in Firecracker
// v1.14.0+) and returns the handle that resumes it.
func pauseForSnapshot(ctx context.Context, socketPath string) (*pausedVM, error) {
	if err := pauseVM(ctx, socketPath); err != nil {
		return nil, fmt.Errorf("failed to pause VM: %w", err)
	}
	return &pausedVM{ctx: ctx, socketPath: socketPath}, nil
}

// resume wakes the VM exactly once. The caller's context may already be done by
// now — a create that timed out mid-copy, or one that was cancelled — and
// resuming on that context would fail immediately, leaving the VM paused
// forever. A fresh bounded context keeps the operation's values but drops its
// cancellation, so the resume always gets a chance to run.
func (p *pausedVM) resume() {
	if p == nil {
		return
	}
	p.resumeOnce.Do(func() {
		resumeCtx, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), resumeTimeout)
		defer cancel()

		if err := resumeVM(resumeCtx, p.socketPath); err != nil {
			log.Warn().Err(err).
				Msg("failed to resume VM after snapshot; the VM is still paused and may need a manual resume")
		}
	})
}

// putSnapshotCreate calls PUT /snapshot/create on the Firecracker API.
// For Firecracker v1.14.0+, the API expects snapshot_type, snapshot_path, and mem_file_path.
// The VM must already be paused: the caller owns the pause window, because it
// also spans the disk copy that follows.
func putSnapshotCreate(ctx context.Context, socketPath, statePath, memoryPath string) error {
	payload := map[string]interface{}{
		"snapshot_type": "Full",
		"snapshot_path": statePath,
		"mem_file_path": memoryPath,
	}

	return putFirecrackerAPI(ctx, socketPath, "/snapshot/create", payload)
}

// callSnapshotLoad calls PUT /snapshot/load on the Firecracker API.
// For Firecracker v1.14.0+, the API expects snapshot_path and mem_file_path.
// The resume_vm flag automatically resumes the VM after loading.
func callSnapshotLoad(ctx context.Context, socketPath, statePath, memoryPath string) error {
	payload := map[string]interface{}{
		"snapshot_path": statePath,
		"mem_file_path": memoryPath,
		"resume_vm":     true,
	}

	return putFirecrackerAPI(ctx, socketPath, "/snapshot/load", payload)
}

// callInstanceStart calls PUT /actions with InstanceStart.
func callInstanceStart(ctx context.Context, socketPath string) error {
	payload := map[string]interface{}{
		"action_type": "InstanceStart",
	}

	return putFirecrackerAPI(ctx, socketPath, "/actions", payload)
}

// putFirecrackerAPI sends a PUT request to the Firecracker API over a Unix socket.
func putFirecrackerAPI(ctx context.Context, socketPath, apiPath string, payload interface{}) error {
	client := firecrackerClientFactory(socketPath, 30*time.Second)
	defer client.CloseIdleConnections()

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		"http://localhost"+apiPath,
		strings.NewReader(string(body)),
	)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("API request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("unexpected status %d for %s: %s", resp.StatusCode, apiPath, string(respBody))
	}

	return nil
}

// readVMState reads a VM's instance state from GET /vm. Firecracker answers with the
// instance's full configuration, of which "state" is what a pause policy needs.
func readVMState(ctx context.Context, socketPath string) (string, error) {
	client := firecrackerClientFactory(socketPath, 30*time.Second)
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/vm", nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("API request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("unexpected status %d for /vm: %s", resp.StatusCode, string(respBody))
	}

	var vm struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&vm); err != nil {
		return "", fmt.Errorf("decode /vm: %w", err)
	}
	if vm.State == "" {
		return "", fmt.Errorf("the VM answered /vm with no state")
	}
	return vm.State, nil
}

// patchFirecrackerAPI sends a PATCH request to the Firecracker API over a Unix socket.
func patchFirecrackerAPI(ctx context.Context, socketPath, apiPath string, payload interface{}) error {
	client := firecrackerClientFactory(socketPath, 30*time.Second)
	defer client.CloseIdleConnections()

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
		"http://localhost"+apiPath,
		strings.NewReader(string(body)),
	)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("API request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("unexpected status %d for %s: %s", resp.StatusCode, apiPath, string(respBody))
	}

	return nil
}

// --- Metadata persistence ---

// resumeTimeout bounds the deferred resume after a snapshot create. It is
// independent of the caller's deadline: a request that timed out still has to
// wake the VM it paused.
const resumeTimeout = 10 * time.Second

const metadataFile = "metadata.json"

func saveMetadata(dir string, info *SnapshotInfo) error {
	path := filepath.Join(dir, metadataFile)
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

func loadMetadata(dir string) (*SnapshotInfo, error) {
	path := filepath.Join(dir, metadataFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var info SnapshotInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, err
	}

	// DiskCopy stays nil when the record predates the field, and nil is read as
	// "unknown" by everything that consults it (see the field's own comment). It is
	// deliberately not defaulted here: a record whose DiskPath names a file did have
	// a copy, so filling in CopyNone would report "no copy was made" for a snapshot
	// that has one. Only a record written with CopyNone says that.
	// Resolve paths relative to snapshot directory
	if !filepath.IsAbs(info.MemoryPath) {
		info.MemoryPath = filepath.Join(dir, "vm.mem")
	}
	if !filepath.IsAbs(info.StatePath) {
		info.StatePath = filepath.Join(dir, "vm.state")
	}
	if info.DiskPath != "" && !filepath.IsAbs(info.DiskPath) {
		info.DiskPath = filepath.Join(dir, diskFileName)
	}

	return &info, nil
}

// --- Helpers ---

func matchesFilter(info *SnapshotInfo, filter SnapshotFilter) bool {
	if filter.TaskID != "" && info.TaskID != filter.TaskID {
		return false
	}
	if filter.ServiceID != "" && info.ServiceID != filter.ServiceID {
		return false
	}
	if filter.NodeID != "" && info.NodeID != filter.NodeID {
		return false
	}
	if !filter.Since.IsZero() && info.CreatedAt.Before(filter.Since) {
		return false
	}
	if !filter.Before.IsZero() && info.CreatedAt.After(filter.Before) {
		return false
	}
	return true
}

// snapshotIDBytes is the random payload of an ID: 8 bytes, 16 hex characters,
// which is exactly the shape snapshotIDPattern accepts.
const snapshotIDBytes = 8

// snapshotIDAttempts bounds the retry when a generated ID already has a
// directory. A collision past this many tries is a broken source, not bad luck.
const snapshotIDAttempts = 5

// snapshotIDSource is the randomness behind generateSnapshotID. It is a variable
// only so tests can force the fallback or a collision; production never sets it.
var snapshotIDSource = rand.Read

// snapshotIDFallback keeps IDs unique inside one process when the random source
// fails.
var snapshotIDFallback atomic.Uint32

// generateSnapshotID returns a random ID in the shape snapshotIDPattern accepts.
// Time is deliberately not part of the normal path: two snapshots created inside
// the same clock tick used to get the same ID, and the second create silently
// reused the first snapshot's directory.
func generateSnapshotID() string {
	var buf [snapshotIDBytes]byte
	if _, err := snapshotIDSource(buf[:]); err != nil {
		// A broken build or an exhausted sandbox must not stop snapshots. The
		// counter guarantees in-process uniqueness; the time half only makes a
		// collision with another process less likely.
		binary.BigEndian.PutUint32(buf[:4], uint32(time.Now().UnixNano()>>8))
		binary.BigEndian.PutUint32(buf[4:], snapshotIDFallback.Add(1))
	}
	return "snap-" + hex.EncodeToString(buf[:])
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func fileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// firecrackerClientFactory builds the client for a single Firecracker API call.
// It is a variable only so tests can observe that call paths close what they
// open; production never sets it.
var firecrackerClientFactory = newUnixHTTPClient

// newUnixHTTPClient returns a client scoped to one Firecracker API call.
//
// Keep-alives are disabled on purpose. Every call builds its own client, so a
// pooled connection could never be reused: it would stay open inside
// Firecracker until it timed out or the process exited. Firecracker caps how
// many API connections it accepts, and the leak was enough to exhaust it after
// a handful of pause/snapshot/resume cycles — the next call then failed with
// "Too many open connections" and left the VM paused. With keep-alives off the
// connection is closed once the caller closes the response body.
func newUnixHTTPClient(socketPath string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", socketPath)
			},
		},
	}
}

func waitForSocket(socketPath string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := firecrackerClientFactory(socketPath, 100*time.Millisecond)
	defer client.CloseIdleConnections()

	for time.Now().Before(deadline) {
		if _, err := os.Stat(socketPath); err == nil {
			resp, err := client.Get("http://localhost/")
			if resp != nil {
				resp.Body.Close()
			}
			if err == nil {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}

	return fmt.Errorf("socket not ready within %s", timeout)
}
