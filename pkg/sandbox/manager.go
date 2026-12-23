package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/restuhaqza/swarmcracker/pkg/agent"
	"github.com/restuhaqza/swarmcracker/pkg/checkpoint"
	"github.com/restuhaqza/swarmcracker/pkg/config"
	"github.com/restuhaqza/swarmcracker/pkg/golden"
	"github.com/restuhaqza/swarmcracker/pkg/sandbox/netpolicy"
	"github.com/restuhaqza/swarmcracker/pkg/sandbox/pool"
	"github.com/restuhaqza/swarmcracker/pkg/snapshot"
	"github.com/restuhaqza/swarmcracker/pkg/vminstance"
)

// The pieces a sandbox is built from, as the manager sees them. Each is an
// interface for the same reason the launcher's own seams are: a unit test cannot
// create a network namespace, copy gigabytes or boot a VMM, so it hands back the
// value the real one would and holds the order and the decisions to account.
// Production wires the real ones.

// NetworkPolicy is the node's sandbox networking (pkg/sandbox/netpolicy): the
// namespace, the fixed tap0 in it, the /30, the default-deny policy and the egress
// allowlist. Attach is called before a VM is launched and Detach after it is gone.
//
// SetInbound is the other direction: the sandbox's own table has to accept the
// connections the node makes *into* the guest for the ports a caller exposes
// (preview.go), and it has to stop accepting them when the exposure ends. It takes the
// namespace and the guest's address rather than an ID, because that is what it is a
// function of: a daemon that restarted has no lease to consult and still serves the
// sandboxes that are running.
type NetworkPolicy interface {
	Attach(ctx context.Context, id string, allow []string) (netpolicy.Network, error)
	Detach(ctx context.Context, id string) error
	SetInbound(ctx context.Context, nsPath, guest string, ports []uint16) error
}

// Launcher starts one sandbox's microVM. It is snapshot.Launcher, which is the one
// way an instance enters the world in this build, and the contract that matters
// here is its readiness rule: a launch returns only once the guest agent answered
// its hello, so "ready" in a sandbox record means the agent answered, not that the
// VMM started.
type Launcher interface {
	Start(ctx context.Context, req snapshot.LaunchRequest) (snapshot.Launched, error)
}

// jailRooter is the part of the jailed launcher this package needs beyond Start:
// the host directory an instance's jail lives in. It is a separate interface rather
// than a field because the layout belongs to the jailer, and a launcher that does
// not build jails has no jail root to report — in which case a sandbox records
// none and no teardown tries to remove one.
type jailRooter interface {
	JailRoot(instanceID string) string
}

// Config configures a Manager. Everything a sandbox needs on the node is named
// here, because a manager that guessed at one of these would boot a VM whose disk,
// network or jail nobody could find again.
type Config struct {
	// Store is the sandbox record store. Required.
	Store *Store

	// GoldenDir holds the sealed templates a sandbox is created from. Required.
	GoldenDir string
	// KernelPath is the kernel a template with no mapped profile boots, and the
	// fallback the pin is checked against (golden.NodeHostPin). Required.
	KernelPath string
	// KernelProfiles maps a template's kernel profile to a kernel image on this
	// host, exactly as the node's own boot path does. Nil means the built-in
	// registry, which is what a node that configures nothing gets.
	KernelProfiles map[string]string
	// FirecrackerBinary is the VMM whose version the template pin is checked
	// against. Empty means the golden package's default (firecracker on PATH).
	FirecrackerBinary string

	// RootfsDir is the node's root filesystem directory. Each sandbox's own disk is
	// materialized at <RootfsDir>/sandboxes/<id>.ext4. Required.
	RootfsDir string
	// LogDir is where a sandbox's serial console is written. Empty leaves the
	// console unrecorded.
	LogDir string

	// Launcher starts the microVM. Required: a sandbox that is not launched is not
	// a sandbox.
	Launcher Launcher
	// Network gives the sandbox its namespace and policy. Required.
	Network NetworkPolicy
	// Instances is the node's registry of running VMs, which is where a sandbox's
	// VMM, sockets and jail uid are recorded and where its teardown frees the netns
	// and the disk. Nil means this node keeps no registry, and then a sandbox has
	// no liveness and no teardown through it: only a test runs that way.
	Instances vminstance.Registry

	// ParentCgroup is the parent cgroup the jailer creates an instance's cgroup
	// under: the instance's cgroup is <cgroupBase>/<ParentCgroup>/<id>. It must be
	// the value the launcher was configured with, because rm removes exactly the
	// directory the jailer created. Empty means the jailer's own default, named here
	// so a teardown can find it.
	ParentCgroup string

	// VCPUs and MemoryMB are the default size of a sandbox. A caller may ask for
	// another size per sandbox; these are what it gets when it does not. Zero means
	// the node's own default (one vCPU, 512 MiB).
	VCPUs    int
	MemoryMB int

	// DefaultTTL is how long a sandbox may idle before the reaper takes it back,
	// for a sandbox created without a TTL of its own. Zero means the reaper has
	// nothing to do, which is the safe default: a node that never configured a TTL
	// must not start deleting sandboxes someone is using.
	DefaultTTL time.Duration
	// MaxTTL is the longest any sandbox on this node may live, from its creation,
	// whatever it does in between (admission.go, admitLifetime). A sandbox created
	// with a TTL of its own that is longer than this is refused rather than
	// shortened, and one created without a TTL of its own gets this as its maximum.
	// Zero means this node imposes no maximum, which is the default: a node that
	// never configured one must not start expiring sandboxes on a schedule nobody
	// chose. A negative value is refused by New, like every other limit that cannot
	// be meant.
	MaxTTL time.Duration
	// Events is the bus this node's changes are published on: a create, a failure, a
	// removal — whether the API asked for it or one of this manager's own loops did
	// (pkg/sandbox/events.go). Nil means nothing is published, which is what a test
	// that only cares about the records gets; the daemon hands in the same bus the
	// API subscribes to, so a watcher sees both origins on one stream.
	Events *Events
	// Quota is what this node admits: how many sandboxes one owner may hold, and how
	// much memory and disk all of them may occupy together (admission.go). Every
	// field's zero means the default above it, and a negative value is refused by New
	// rather than read as "no limit".
	Quota Quota
	// Allow is the egress allowlist a sandbox is created with when the caller names
	// none: "host:port" destinations, or empty for egress none, which is the
	// default a sandbox should have.
	Allow []string

	// Checkpoints is the node's sandbox checkpoints: the records, the state
	// documents, the disk copies and the guest credentials a fork resumes from.
	// Nil means this node takes and forks no checkpoints, and both operations
	// refuse rather than half-doing it.
	Checkpoints *CheckpointStore
	// CheckpointBlobs is the D11 chunk store a checkpoint's memory image lives in
	// (pkg/checkpoint). Nil means checkpoints are unavailable.
	CheckpointBlobs checkpoint.Store
	// Snapshots creates the Firecracker images a checkpoint is made of.
	// *snapshot.Manager is the production value. Nil means checkpoints are
	// unavailable.
	Snapshots Snapshotter

	// RevokeTokens deletes the API tokens scoped to one sandbox, and reports how
	// many it deleted. Nil means this node issues no sandbox-scoped tokens, and then
	// rm leaves them alone. It is a seam because the token store lives with the API
	// (pkg/apihttp) and this package must not depend on it.
	RevokeTokens func(ctx context.Context, sandboxID string) (int, error)

	// PreviewTTL is how long an exposed guest port is served for, for an exposure that
	// asked for no TTL of its own (preview.go). Zero means never: a node that configured
	// nothing serves an exposure for exactly as long as its sandbox lives. The daemon
	// sets a default of its own (--preview-ttl), because an opening into a guest that
	// nobody remembers to close is a hole; a caller can always ask for a longer one.
	PreviewTTL time.Duration

	// DialGuest is how a preview relay reaches the guest of a sandbox it serves. Nil is
	// netpolicy.DialInNamespace, which is the real one: it enters the sandbox's namespace
	// and dials there, the only place the guest's address means anything. It is a seam
	// because a unit test has no namespace to enter (preview.go).
	DialGuest func(ctx context.Context, nsPath, address string) (net.Conn, error)

	// Now is the clock the records are stamped with. Nil is time.Now. It is a seam
	// because the reaper's whole decision is a comparison against the node's clock.
	Now func() time.Time

	// WarmPool is the node's warm pool, when it has one (pkg/sandbox/pool). Admission
	// counts what it holds against the node's memory, because a warm member is guest
	// memory reserved on the node before any sandbox asked for it: leaving it out
	// would let the pool and a create both be promised the same RAM, which is the
	// double-booking the pool and the quota exist to prevent.
	//
	// It is a narrow interface rather than the pool itself for two reasons: a node with
	// no pool is the common case, and this package must not grow a dependency on the
	// pool's internals to know how much memory it is holding. Nil means no pool, and
	// then admission counts only sandboxes.
	WarmPool WarmPool
}

// WarmPool is the part of a warm pool that admission needs: the guest memory its members
// hold as RAM right now, and the memory of a member a claim is about to hand out. Paused
// members hold no RAM (their memory is a file on disk), so a node can keep a large paused
// tier and still admit the sandboxes it has memory for. See Config.WarmPool.
type WarmPool interface {
	// HeldMemoryMB is the guest memory the pool holds as RAM at this instant: every
	// running member, in every declared pool, including one whose lease is reserved but
	// not yet recorded and one whose fill is in flight.
	HeldMemoryMB() int64
	// ReservedMemoryMB is the memory of the members whose lease is reserved but whose
	// sandbox record is not written yet — the members a leasing create may be credited
	// for, because the pool is still counting them and the record will count them next.
	ReservedMemoryMB() int64
	// ReservedMemoryFor is the reserved memory of one sandbox's claim, which is what a
	// lease is credited: a paused lease or another sandbox's lease must not lend it one.
	ReservedMemoryFor(sandbox string) int64
}

// fillMemoryHolder is the optional pool hook a filling reserve uses to make its
// in-flight memory visible through HeldMemoryMB. A WarmPool that does not implement it
// is still accounted for by the manager's own pending counter.
type fillMemoryHolder interface {
	HoldFillMemory(key pool.Key, tier pool.Tier) func()
}

// Manager creates, runs and removes sandboxes on one node. It is safe for
// concurrent use: two creates that ran at once would otherwise be handed the same
// ID, and one sandbox's teardown must not race another's.
type Manager struct {
	cfg   Config
	now   func() time.Time
	slots chan struct{}

	// admitMu serializes an admission decision with the memory commitment it makes, so
	// a create, a leasing adopt and a warm fill cannot each measure a node the others
	// are about to spend. It is held over the record write of a create, not over its
	// boot, and over Reserve's check plus its in-flight hold.
	admitMu           sync.Mutex
	warmFillPendingMB atomic.Int64
	leasePendingMB    atomic.Int64

	// previews are the listeners the preview proxy is serving, by sandbox and guest
	// port (preview.go). They are the daemon's own memory: a listener is a socket in a
	// process, so it exists for as long as this manager does, and RestorePreviews is
	// what reopens what the records still name after a restart.
	previewMu sync.Mutex
	previews  map[string]map[uint16]*preview
}

// New builds a manager, or says which piece of the node is missing. Every check
// here is a check that would otherwise be made half-way through building a
// sandbox, after a template had been copied and a namespace created.
func New(cfg Config) (*Manager, error) {
	if cfg.Store == nil {
		return nil, errors.New("sandbox: a record store is required")
	}
	if strings.TrimSpace(cfg.GoldenDir) == "" {
		return nil, errors.New("sandbox: a directory of sealed templates is required")
	}
	if strings.TrimSpace(cfg.KernelPath) == "" {
		return nil, errors.New("sandbox: a kernel path is required: a template's pin is checked against the kernel this node would boot it with")
	}
	if strings.TrimSpace(cfg.RootfsDir) == "" {
		return nil, errors.New("sandbox: a rootfs directory is required: every sandbox gets its own disk under it")
	}
	if cfg.Launcher == nil {
		return nil, errors.New("sandbox: a launcher is required")
	}
	if cfg.Network == nil {
		return nil, errors.New("sandbox: a network policy is required: a sandbox with no namespace is open to the node")
	}
	if cfg.KernelProfiles == nil {
		cfg.KernelProfiles = config.DefaultKernelProfiles()
	}
	if cfg.ParentCgroup == "" {
		cfg.ParentCgroup = defaultParentCgroup
	}
	if cfg.VCPUs <= 0 {
		cfg.VCPUs = 1
	}
	if cfg.MemoryMB <= 0 {
		cfg.MemoryMB = 512
	}
	if cfg.DefaultTTL < 0 {
		return nil, fmt.Errorf("sandbox: idle TTL %s is negative", cfg.DefaultTTL)
	}
	// A ceiling that cannot be meant stops the node here, for the same reason a
	// negative quota does: it is what every sandbox's admitted lifetime is checked
	// against, so a node that cannot say what it is must not be admitting sandboxes.
	if cfg.MaxTTL < 0 {
		return nil, fmt.Errorf("sandbox: maximum sandbox lifetime %s is negative", cfg.MaxTTL)
	}
	// A quota that cannot be meant stops the node here rather than being read as "no
	// limit": the values are what every create is held to, so a node that cannot say
	// what they are must not be admitting sandboxes at all.
	quota, err := cfg.Quota.resolve()
	if err != nil {
		return nil, err
	}
	cfg.Quota = quota

	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	return &Manager{
		cfg: cfg,
		now: now,
		// One create at a time. Building a sandbox copies a disk and boots a VM,
		// which is the resource a node has least of, and serializing it is what
		// keeps two creates from racing each other's ID allocation and disk.
		slots: make(chan struct{}, 1),
	}, nil
}

// Store is the manager's record store.
func (m *Manager) Store() *Store { return m.cfg.Store }

// CreateRequest is what a caller asks for. Only Template is required; everything
// else has a default the node's configuration decides.
type CreateRequest struct {
	// Template is the sealed template to boot, by "name" (newest version) or
	// "name@version". It is resolved through golden.Resolve, which is the only path
	// to a template, so the template's pin and its agent are checked here.
	Template string
	// ID is the sandbox's identity. Empty mints one. A caller that names one gets
	// it, and an ID that is already a sandbox is refused rather than replaced: two
	// sandboxes cannot share a disk, a namespace or a jail.
	ID string
	// Owner is who asked for it, kept in the record for tracing. Empty is allowed.
	Owner string
	// Allow is the egress allowlist: "host:port" destinations the sandbox may
	// reach, or empty for egress none. It is the network policy's vocabulary, and
	// it is resolved and installed at attach.
	Allow []string
	// TTL is how long this sandbox may idle before the reaper takes it back. Zero
	// means the node's default; a negative value means never.
	TTL time.Duration
	// MaxTTL is how long this sandbox may exist at all, from its creation, whatever
	// it does in between: the idle TTL above is pushed back by use, this one is not.
	// Zero means the node's ceiling, and a request longer than that ceiling is
	// refused (MaxTTLError) rather than shortened; a negative value is refused. It is
	// admitted with the rest of the request, before a record exists.
	MaxTTL time.Duration
	// VCPUs and MemoryMB are the sandbox's size. Zero means the node's default.
	VCPUs    int
	MemoryMB int
}

// Create builds one sandbox from a sealed template and returns its record once the
// guest agent has answered.
//
// The order is the point, and it is the order the pieces already promise:
//
//  1. The template is resolved and its pin checked (golden.Resolve) — a template
//     built by other host software is refused here, before a disk is copied and
//     before a VMM exists.
//  2. The node admits the sandbox (admission.go): one owner's share of sandboxes,
//     the node's memory and disk, and the lifetime it asked for. This is the last
//     step before anything is allocated, so a refusal — a 429 quota_exceeded, or a
//     400 for a life this node will not grant — leaves no record, no namespace, no
//     disk and no VM behind: the attempt holds nothing to free and nothing a reader
//     could mistake for a sandbox.
//  3. The record is written in state created, so the sandbox is visible while it is
//     being built. A node that dies mid-create leaves a created record rather than
//     nothing, which is what the reaper and a retried rm work from.
//  4. The network is attached: the namespace, tap0, the /30 and the default-deny
//     policy, with the allowlist as its only openings (netpolicy.Attach).
//  5. The per-instance disk is materialized from the template's artifact, and the
//     sandbox's own per-boot agent token is written into it. The token is in the
//     disk before the guest boots because that is the only moment it can be: the
//     guest's agent requires the token from its first hello, and Firecracker
//     refuses to rewrite a disk the guest is already running on.
//  6. The VM is launched inside the jailer, in the sandbox's namespace, with an
//     identity of its own (host name, machine id, entropy, clock, address, MAC)
//     that the guest applies through the metadata service.
//  7. The record becomes ready with what the guest answered. Ready is the agent's
//     hello, not the load: an instance whose agent never answers is a failed create.
//
// A create that fails at any step after the record exists leaves that record in
// state failed with the reason, and frees what it allocated: a failed sandbox holds
// nothing, and says why it is not usable. The record is kept rather than deleted
// because "this sandbox was asked for and this is what happened" is what an operator
// needs, and because the reaper — not the create path — is what forgets a sandbox.
func (m *Manager) Create(ctx context.Context, req CreateRequest) (Record, error) {
	m.slots <- struct{}{}
	defer func() { <-m.slots }()

	template, err := m.resolveTemplate(ctx, req.Template)
	if err != nil {
		return Record{}, err
	}

	// Admission, before the ID is settled and before a record exists: a sandbox the
	// node will not admit must not leave anything behind for this call or a later
	// teardown to find. The lifetime is admitted here with the rest, so a create
	// that asked for a life this node will not grant leaves nothing either.
	//
	// The admission check and the record write happen under admitMu together: a
	// concurrent warm fill or lease measuring the node either sees no record and no
	// hold, or sees this record. Releasing the lock before the record exists would be
	// a window where the same memory is promised twice.
	size := m.size(req.VCPUs, req.MemoryMB)
	m.admitMu.Lock()
	rec, err := func() (Record, error) {
		if err := m.admit(template, size, req.Owner); err != nil {
			return Record{}, err
		}
		maxTTL, err := m.admitLifetime(req.MaxTTL)
		if err != nil {
			return Record{}, err
		}
		id, err := m.allocateID(req.ID)
		if err != nil {
			return Record{}, err
		}
		rec := m.newRecord(id, req, template, size, maxTTL)
		if err := m.cfg.Store.Put(rec); err != nil {
			return Record{}, err
		}
		return rec, nil
	}()
	m.admitMu.Unlock()
	if err != nil {
		return Record{}, err
	}
	if createRecordWritten != nil {
		createRecordWritten(rec.ID)
	}

	// From here the record exists, so every failure has to leave it saying what
	// happened rather than vanishing: fail() frees what this call allocated and
	// records the reason.
	if err := m.build(ctx, &rec, template, size, req.Owner); err != nil {
		return m.fail(ctx, &rec, err)
	}
	return rec, nil
}

// template is a sealed template resolved for this node: the reference it resolved to,
// the artifact to copy, and the kernel this node boots it with — the same kernel the
// pin was checked against.
type template struct {
	ref      string
	artifact *golden.Artifact
	kernel   string
}

// resolveTemplate turns a caller's reference into something this node can boot. It is
// where the pin is enforced, because golden.Resolve is the only path to a template: a
// template built by other host software is refused here, before a disk is copied and
// before a VMM exists.
func (m *Manager) resolveTemplate(ctx context.Context, ref string) (template, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return template{}, fmt.Errorf("%w: a template is required (try `swarmcracker template ls`)", ErrInvalid)
	}

	artifact, err := golden.Resolve(ctx, m.cfg.GoldenDir, ref,
		golden.NodeHostPin(m.cfg.FirecrackerBinary, m.cfg.KernelPath, m.cfg.KernelProfiles))
	if err != nil {
		return template{}, err
	}
	kernel, err := m.kernelFor(artifact)
	if err != nil {
		return template{}, err
	}
	return template{ref: artifact.Ref, artifact: artifact, kernel: kernel}, nil
}

// allocateID settles the sandbox's identity: the one the caller named, or a minted one.
// It refuses an id that cannot name a sandbox and one that is already a sandbox, before
// anything is allocated under it — two sandboxes cannot share a disk, a namespace or a
// jail.
func (m *Manager) allocateID(requested string) (string, error) {
	id := strings.TrimSpace(requested)
	if id == "" {
		minted, err := m.mintID()
		if err != nil {
			return "", err
		}
		id = minted
	}
	if err := checkID(id); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if _, taken, err := m.cfg.Store.Get(id); err != nil {
		return "", err
	} else if taken {
		return "", fmt.Errorf("%w: %s", ErrExists, id)
	}
	// A live instance (a pool member or a sandbox's VM) already owns the namespace, disk
	// and cgroup a sandbox of this ID would use, so the ID is refused even with no
	// sandbox record yet.
	if m.cfg.Instances != nil {
		if _, taken, err := m.cfg.Instances.Peek(id); err != nil {
			return "", fmt.Errorf("sandbox: check whether instance %s exists: %w", id, err)
		} else if taken {
			return "", fmt.Errorf("%w: %s is an instance ID on this node", ErrExists, id)
		}
	}
	if lister, ok := m.cfg.WarmPool.(interface{ MemberIDs() []string }); ok {
		for _, memberID := range lister.MemberIDs() {
			if memberID == id {
				return "", fmt.Errorf("%w: %s is a warm pool member", ErrExists, id)
			}
		}
	}
	return id, nil
}

// newRecord is the record a create starts from: state created, the template it will
// boot, the idle TTL the reaper will hold it to, and the maximum lifetime it was
// admitted with. A caller that asked for neither a TTL nor an allowlist gets the node's,
// and a negative TTL — "never reap this" — is a zero on disk, which is what a record
// carries. The maximum lifetime is what admission decided (admitLifetime): zero when
// this node imposes none, and the sandbox's own deadline otherwise.
func (m *Manager) newRecord(id string, req CreateRequest, tmpl template, size sandboxSize, maxTTL time.Duration) Record {
	now := m.now().UTC()

	ttl := req.TTL
	if ttl < 0 {
		ttl = 0
	}
	if ttl == 0 {
		ttl = m.cfg.DefaultTTL
	}

	allow := req.Allow
	if allow == nil {
		allow = m.cfg.Allow
	}

	return Record{
		ID:             id,
		State:          StateCreated,
		Template:       tmpl.ref,
		Owner:          strings.TrimSpace(req.Owner),
		Created:        now,
		Updated:        now,
		LastActive:     now,
		IdleTTLSeconds: int64(ttl / time.Second),
		MaxTTLSeconds:  int64(maxTTL / time.Second),
		Egress:         append([]string(nil), allow...),
		Kernel:         tmpl.kernel,
		VCPUs:          size.vcpus,
		MemoryMB:       size.memoryMB,
	}
}

// build allocates what the sandbox needs, launches it, and records that it is ready.
//
// The order is the pieces' own promise: the network exists before the VM that runs in
// it, the disk and its credential before the VM that boots from it, and the record says
// ready only once the guest agent answered — which is what the launcher returns for.
func (m *Manager) build(ctx context.Context, rec *Record, tmpl template, size sandboxSize, owner string) error {
	allocated, err := m.prepare(ctx, rec, tmpl.artifact)
	if err != nil {
		return err
	}
	launched, err := m.launch(ctx, rec, tmpl, size, owner, allocated)
	if err != nil {
		return err
	}
	return m.markReady(rec, allocated, launched)
}

// allocated is what a create has reserved on the node before its VM exists: the network
// it runs in, the disk it boots from, and this boot's agent credential.
type allocated struct {
	network netpolicy.Network
	disk    string
	token   string
}

// prepare gives the sandbox its network and its own disk, and mints the credential the
// guest will require from its first hello.
//
// The record is written after each resource exists, so a create that dies from here on
// — this process killed, the node losing power — leaves a record whose teardown knows
// what to free; a namespace only a live caller's memory knew would outlive the caller
// with nothing naming it.
func (m *Manager) prepare(ctx context.Context, rec *Record, artifact *golden.Artifact) (allocated, error) {
	network, err := m.cfg.Network.Attach(ctx, rec.ID, rec.Egress)
	if err != nil {
		return allocated{}, err
	}
	rec.NetNS, rec.TAP = network.NetNS, network.Tap
	rec.GuestIP, rec.MAC = network.GuestIP.String(), network.MAC
	if err := m.save(rec); err != nil {
		return allocated{}, err
	}

	disk := m.diskPath(rec.ID)
	copyMode, err := m.materializeDisk(ctx, artifact, disk)
	if err != nil {
		return allocated{}, err
	}
	rec.Disk, rec.DiskCopy = disk, string(copyMode)
	if err := m.save(rec); err != nil {
		return allocated{}, err
	}

	token, err := m.provisionToken(ctx, disk)
	if err != nil {
		return allocated{}, err
	}
	return allocated{network: network, disk: disk, token: token}, nil
}

// launch starts the sandbox's VM inside the jailer, in the sandbox's network namespace,
// with an identity of its own and with the record the launcher publishes for the node's
// registry. It returns only once the guest agent answered (the launcher's contract).
func (m *Manager) launch(ctx context.Context, rec *Record, tmpl template, size sandboxSize, owner string, a allocated) (snapshot.Launched, error) {
	return m.cfg.Launcher.Start(ctx, snapshot.LaunchRequest{
		InstanceID: rec.ID,
		Mode:       snapshot.ModeCold,
		Kernel:     tmpl.kernel,
		Rootfs:     a.disk,
		VCPUs:      size.vcpus,
		MemoryMB:   size.memoryMB,
		NetNS:      a.network.NetNS,
		VsockPath:  m.chrootVsockPath(rec.ID),
		AgentToken: a.token,
		Net: []snapshot.NetworkInterface{{
			IfaceID:  ifaceID,
			HostTap:  a.network.Tap,
			GuestMAC: a.network.MAC,
		}},
		// No token in the identity: this guest's credential was written into its disk before
		// it booted, so `prepare` has nothing to rotate and must not be asked to. Sending
		// the same value would make the launch depend on the guest and the host disagreeing
		// about a trailing newline (agent.InjectToken writes one without, the applier
		// compares against one with) — a launch that fails the moment either side is tidied.
		Identity: m.identity(rec.ID, a.network, ""),
		Record:   vminstanceRecord(rec, a, owner),
	})
}

// vminstanceRecord is the host-side record a launch publishes for the node's registry:
// what a reader needs to dial the instance, and what a teardown frees.
func vminstanceRecord(rec *Record, a allocated, owner string) vminstance.Instance {
	if owner == "" {
		owner = rec.Owner
	}
	return vminstance.Instance{
		ID:      rec.ID,
		Kind:    vminstance.KindSandbox,
		OwnerID: strings.TrimSpace(owner),
		Disk:    a.disk,
		TAP:     a.network.Tap,
		GuestIP: a.network.GuestIP.String(),
		MAC:     a.network.MAC,
	}
}

// markReady completes the record with what the launch knows and what the guest answered,
// publishes the host's copy of the agent token beside the muxer, and records the sandbox
// as ready.
//
// The host's copy is the credential every later connection presents, so it is written
// before the record says ready: a reader that can resolve the sandbox can also reach it.
func (m *Manager) markReady(rec *Record, a allocated, launched snapshot.Launched) error {
	if rooter, ok := m.cfg.Launcher.(jailRooter); ok {
		rec.JailRoot = rooter.JailRoot(rec.ID)
	}
	rec.VsockPath = launched.VsockPath

	tokenFile := agent.TokenFilePath(launched.VsockPath)
	if err := agent.WriteTokenFile(tokenFile, a.token); err != nil {
		return fmt.Errorf("publish the sandbox's agent token: %w", err)
	}
	rec.AgentTokenFile = tokenFile
	rec.AgentVersion, rec.BootID = launched.Hello.AgentVersion, launched.Hello.BootID

	ready := m.now().UTC()
	rec.State, rec.ReadyAt, rec.Updated, rec.LastActive = StateReady, ready, ready, ready
	if err := m.cfg.Store.Put(*rec); err != nil {
		// The guest is up and the record cannot say so, which no reader can act on:
		// the caller fails the create, and the teardown stops the sandbox rather than
		// leaving a VM nothing resolves.
		return fmt.Errorf("record the sandbox as ready: %w", err)
	}

	log.Info().
		Str("sandbox_id", rec.ID).
		Str("template", rec.Template).
		Str("state", string(rec.State)).
		Str("guest_ip", rec.GuestIP).
		Str("netns", rec.NetNS).
		Str("disk_copy", rec.DiskCopy).
		Str("agent_version", rec.AgentVersion).
		Dur("ready_in", rec.ReadyAtDuration()).
		Msg("Sandbox is ready")

	return nil
}

// save writes the record as it stands, and is what every step of a create calls
// once it has allocated something. The record is the node's only list of what a
// sandbox holds, so a resource that exists is recorded before the next one is
// allocated: a create that dies half-way then leaves a record whose teardown frees
// exactly what was really there.
func (m *Manager) save(rec *Record) error {
	rec.Updated = m.now().UTC()
	return m.cfg.Store.Put(*rec)
}

// Get returns one sandbox's record.
func (m *Manager) Get(id string) (Record, error) {
	rec, found, err := m.cfg.Store.Get(strings.TrimSpace(id))
	if err != nil {
		return Record{}, err
	}
	if !found {
		return Record{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return rec, nil
}

// List returns every sandbox on this node, sorted by ID, after reconciling the
// records against the node's running VMs. skipped names the record files that could
// not be read at all, so a listing can report a bad file without hiding the rest.
//
// Reconciliation is a write, and it is why List is a manager operation rather than
// a store read: a record that says ready while its VMM is gone is a lie a reader
// cannot be expected to detect, and the node's writer is the one that can correct
// it. A sandbox in state created is left alone — it may be mid-create in another
// call — and the reaper's TTL is what takes a create that died.
func (m *Manager) List() ([]Record, []string, error) {
	records, skipped, err := m.cfg.Store.List()
	if err != nil {
		return nil, nil, err
	}

	out := make([]Record, 0, len(records))
	for _, rec := range records {
		if rec.State == StateReady && !m.running(rec.InstanceID()) {
			if failed, err := m.markFailed(&rec, errVMGone); err == nil {
				rec = failed
				// The reconcile pass is one of the two places a sandbox turns failed
				// without a caller asking for it, so it announces it: a watcher that
				// only saw the API's changes would otherwise learn about a lost
				// sandbox by polling, and the record's reason is what it needs.
				m.publish(RecordChange(ChangeFailed, rec, m.now()))
			}
		}
		out = append(out, rec)
	}
	return out, skipped, nil
}

// publish reports one change on the node's bus, if this node has one.
//
// A manager without a bus (a test, an embedder that never wired one) publishes into
// nothing rather than failing an operation over a notification: the record is the durable
// answer, and the stream is a convenience on top of it.
func (m *Manager) publish(change Change) {
	if m.cfg.Events == nil {
		return
	}
	m.cfg.Events.Publish(change)
}

// errVMGone is the reason a sandbox gets when its VMM is no longer there.
var errVMGone = errors.New("the sandbox's VMM is gone: the instance is no longer in this node's registry")

// createRecordWritten is a test seam that runs after a create's record is written and
// before the sandbox is built. It is nil in production.
var createRecordWritten func(id string)

// running reports whether the node still has a live VM recorded for id.
func (m *Manager) running(id string) bool {
	if m.cfg.Instances == nil {
		return true
	}
	_, live, err := m.cfg.Instances.Get(id)
	if err != nil {
		// A registry that cannot be read is not evidence that a sandbox died.
		return true
	}
	return live
}

// fail records that a sandbox could not be made usable and frees what the failed
// attempt allocated, so a failed sandbox holds nothing and says why. The record is
// kept: it is the answer to "what happened to the sandbox I asked for", and the
// reaper is what forgets it.
//
// A free that did not finish is why the record keeps its paths. The fields name the
// resources a teardown frees, so a record whose teardown failed is the handle the
// next attempt uses; clearing them would leave resources nothing names. The address
// and MAC stay either way: they are what this sandbox had, and a record that is
// failed is not claiming to be usable.
func (m *Manager) fail(ctx context.Context, rec *Record, cause error) (Record, error) {
	_, freeErr := m.free(ctx, rec)
	if freeErr != nil {
		log.Warn().Err(freeErr).Str("sandbox_id", rec.ID).
			Msg("Could not free everything a failed sandbox create allocated")
	}

	rec.State = StateFailed
	rec.Reason = cause.Error()
	rec.Updated = m.now().UTC()
	if freeErr == nil {
		rec.Disk, rec.DiskCopy, rec.JailRoot, rec.VsockPath, rec.AgentTokenFile = "", "", "", "", ""
	}

	var problems []error
	if putErr := m.cfg.Store.Put(*rec); putErr != nil {
		problems = append(problems, putErr)
	}
	if freeErr != nil {
		problems = append(problems, freeErr)
	}
	return *rec, errors.Join(append([]error{cause}, problems...)...)
}

// markFailed flips a record to failed and writes it, for a sandbox the node found
// already gone rather than one this call was building.
func (m *Manager) markFailed(rec *Record, cause error) (Record, error) {
	next := *rec
	if !CanTransition(next.State, StateFailed) {
		return *rec, fmt.Errorf("sandbox %s: %s cannot become %s", next.ID, next.State, StateFailed)
	}
	next.State = StateFailed
	next.Reason = cause.Error()
	next.Updated = m.now().UTC()
	// A sandbox the node has lost cannot serve a preview either: its listeners are closed
	// and the record stops naming them, so a caller reads one answer — failed — instead of
	// a state that is failed and an address that answers 502.
	if m.closePreviews(next.ID) > 0 {
		next.Ports = nil
	}
	if err := m.cfg.Store.Put(next); err != nil {
		return *rec, err
	}
	log.Warn().Str("sandbox_id", next.ID).Str("reason", next.Reason).
		Msg("Sandbox is marked failed: its VMM is no longer running")
	return next, nil
}

// sandboxSize is the size a sandbox runs with.
type sandboxSize struct{ vcpus, memoryMB int }

// size resolves the size a sandbox is created with: what the caller asked for, and the
// node's default where it asked for nothing.
func (m *Manager) size(vcpus, memoryMB int) sandboxSize {
	size := sandboxSize{vcpus: m.cfg.VCPUs, memoryMB: m.cfg.MemoryMB}
	if vcpus > 0 {
		size.vcpus = vcpus
	}
	if memoryMB > 0 {
		size.memoryMB = memoryMB
	}
	return size
}

// diskPath is where one sandbox's own disk lives. It is a function of the sandbox
// ID and one directory, so the disk a teardown must free is never guessed.
func (m *Manager) diskPath(id string) string {
	return filepath.Join(m.cfg.RootfsDir, DirName, id+".ext4")
}

// chrootVsockPath is where a sandbox's guest agent answers, as the *instance* sees
// it: every jailed instance has its own /run/firecracker, and the launcher resolves
// this to the host path that reaches the same file (snapshot.Launched.VsockPath).
// The guest agent's device is configured with this path, so it is also the value a
// checkpoint of the sandbox would record.
func (m *Manager) chrootVsockPath(id string) string {
	return fmt.Sprintf("/run/firecracker/%s.vsock", id)
}

// identity is the identity a sandbox's guest adopts: everything that makes it a
// machine of its own rather than a copy of the template it was built from. The
// network half comes from the network policy, which is what keeps the address the
// node allocated and the address the guest wears from drifting; the rest is minted
// here, because the node is the only one that can.
func (m *Manager) identity(id string, network netpolicy.Network, token string) *agent.Identity {
	identity := network.Identity()
	identity.Hostname = "sandbox-" + id
	identity.MachineID = randomHex(16)
	identity.Entropy = randomHex(32)
	identity.ClockUnixNano = m.now().UTC().UnixNano()
	// The token the launch hands the guest is the one the readiness dial presents
	// and the one the guest writes into its own token file, so the sandbox's
	// credential is this boot's and no other sandbox's.
	identity.Token = token
	return &identity
}

// kernelFor resolves the kernel image a template boots, by the same rule the pin
// check used (golden.KernelFor), so the kernel a sandbox is booted with is the
// kernel it was held to.
func (m *Manager) kernelFor(artifact *golden.Artifact) (string, error) {
	if artifact == nil || artifact.Metadata == nil {
		return "", errors.New("sandbox: the resolved template carries no manifest")
	}
	kernel := golden.KernelFor(artifact.Metadata.KernelProfile, m.cfg.KernelPath, m.cfg.KernelProfiles)
	if kernel == "" {
		return "", fmt.Errorf("sandbox: template %s names kernel profile %q and this node maps no kernel to it",
			artifact.Ref, artifact.Metadata.KernelProfile)
	}
	return kernel, nil
}

// materializeDisk gives the sandbox its own disk: a copy of the template's artifact
// at the sandbox's own path. It is a copy and not a share on purpose — the guest
// writes to its disk, and two sandboxes booting one artifact would be one sandbox
// with two kernels.
func (m *Manager) materializeDisk(ctx context.Context, artifact *golden.Artifact, dest string) (snapshot.CopyMode, error) {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return snapshot.CopyNone, fmt.Errorf("sandbox: create the disk directory for %s: %w", dest, err)
	}
	mode, err := snapshot.CopyDisk(ctx, artifact.Path, dest)
	if err != nil {
		return snapshot.CopyNone, fmt.Errorf("sandbox: materialize the disk for template %s: %w", artifact.Ref, err)
	}
	return mode, nil
}

// provisionToken mints this boot's agent token and writes it into the sandbox's
// disk, so the guest agent requires it from its first hello.
//
// The token is minted here rather than left to the node's task path
// (agent.ProvisionForBoot) because this call needs the value as well as the file:
// the launch presents it in the readiness handshake, and a token minted inside
// another call would have to be read back off the disk to be used. The host's copy
// is written later, next to the muxer the guest ends up answering on.
func (m *Manager) provisionToken(ctx context.Context, disk string) (string, error) {
	token, err := agent.NewToken()
	if err != nil {
		return "", err
	}
	if err := agent.InjectToken(ctx, disk, token); err != nil {
		return "", fmt.Errorf("sandbox: write this boot's agent token into the sandbox disk: %w", err)
	}
	return token, nil
}

// mintID mints a sandbox ID: 6 random bytes, hex, which is one safe path element and
// one safe file name (runtime.CheckTaskID's rule).
//
// Twelve characters rather than the 24 a task ID carries, because a sandbox's ID
// appears twice in the host path of its agent's muxer —
// <chroot base>/firecracker/<id>/root/run/firecracker/<id>.vsock — and a unix socket
// address holds at most 107 bytes. With the node's default chroot base that leaves
// room for 17 characters, so a longer ID would make every sandbox fail to launch on
// a node nobody shortened a path on. 48 bits is ample for one node's sandboxes, and a
// collision is caught and re-minted rather than reported.
func (m *Manager) mintID() (string, error) {
	for attempt := 0; attempt < 4; attempt++ {
		var b [6]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("sandbox: mint an ID: %w", err)
		}
		id := hex.EncodeToString(b[:])
		if _, taken, err := m.cfg.Store.Get(id); err != nil {
			return "", err
		} else if !taken {
			return id, nil
		}
	}
	return "", errors.New("sandbox: could not mint an unused ID after four attempts")
}

// randomHex returns n random bytes, hex encoded, or "" if the kernel has no entropy
// to give. An empty value leaves the guest to mint its own, which is what the
// identity's fields mean when they are empty.
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// ifaceID is the guest-side interface id a sandbox's NIC is configured with. It is
// the value the checkpoint contract fixes (netpolicy.GuestInterface), so a sandbox's
// checkpoint names the same device every other sandbox's does.
const ifaceID = netpolicy.GuestInterface

// defaultParentCgroup is the cgroup the jailer puts an instance in when nothing
// else is configured, named here so a teardown removes the directory the jailer
// created rather than one this package invented.
const defaultParentCgroup = "firecracker"

// checkID refuses an ID that cannot name a sandbox: one safe path element, because
// the same string is a record file, a network namespace, a jail directory and an
// instance ID. It is the node's own rule (runtime.CheckTaskID), with the noun this
// package's caller asked about.
func checkID(id string) error {
	if strings.TrimSpace(id) != id {
		return fmt.Errorf("sandbox ID %q must not be padded with spaces", id)
	}
	return recordIDProblem(id)
}
