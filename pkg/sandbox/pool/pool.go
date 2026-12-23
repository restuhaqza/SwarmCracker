// Package pool is a node's warm pool of pre-built sandbox instances (SBX-060,
// SBX-061): instances that were booted, or booted and then paused, before anyone
// asked for them, so that a create can lease one instead of paying a cold boot.
//
// # Why a pool, and why two tiers
//
// A cold boot from a sealed template costs a disk copy and a boot (roughly 1.5–4 s
// on the reference host). A sandbox platform needs a create in the low hundreds of
// milliseconds and must not hold a full VM's memory for every sandbox that is idle.
// Those two wants are opposite, so the pool keeps two tiers of the same template's
// instance:
//
//	TierPaused   snapshot loaded, VM not running   RAM ~0 (memory image on disk)
//	TierRunning  booted, agent listening, no work  full VM memory
//
// A paused member is the default: it is meant to cost the node almost nothing and to
// resume in a few hundred milliseconds. A running member is opt-in, for a node whose
// operator would rather spend RAM than the resume time. The pool does not itself pause,
// resume or boot anything — a member is built by the Filler it is given — so the
// policy of which tier to keep, and how many, is the operator's, and the mechanism
// is pkg/snapshot's.
//
// What "almost nothing" relies on, and what this package does not do about it: that the
// Filler really has paused the member (its memory written to a file, its VM not running),
// and that a member's disk and memory image are accounted for somewhere. This slice does
// neither — it treats a paused member as costing no RAM and it does not measure a member's
// disk — so those are prerequisites of wiring the pool to a node, recorded with the other
// limits below.
//
// # A member is not a sandbox
//
// Nothing in this package writes a pkg/sandbox Record. A Record is the control-plane
// state of a sandbox a caller owns, and its state machine has four states with no
// "paused" among them (record.go). A pool member is an instance before anyone owns
// it: it has a provisional identity of its own, it is not in the sandbox inventory,
// and it is not reaped. A claim is the moment it becomes a sandbox — the Adopter
// rekeys it to the caller's sandbox ID, applies the network policy and updates the
// node's registry — which is the spec's "a claim is a lease, not a boot".
//
// # The bounds
//
// For each pool — a Key, which is a template and a size — the operator declares how
// many members to keep in each tier. That declared count is the maximum for the
// tier, and refill never exceeds it. Refill is asynchronous (a claim returns at once
// and the pool builds the replacement in the background) and bounded (at most
// Config.MaxFills fills run at once, so a drained pool does not fork-bomb the node).
//
// An empty pool is not an error a caller acts on by waiting: Claim returns ErrEmpty
// at once, and the caller falls back to a cold create. Blocking would make the
// worst case unbounded, which is the opposite of what a pool is for.
//
// # What affinity means here
//
// A member can only serve a request for the template and size it was built as. The
// size is part of the Key, not a hint: a member's memory is fixed at boot, so a 2 GiB
// paused member cannot answer a 512 MiB request without wasting the node's RAM, and a
// 512 MiB member cannot answer a 2 GiB one at all. Placement is therefore a lookup by
// Key and nothing cleverer, and a request for a Key with no declared pool is ErrEmpty
// rather than a member from a neighbouring pool.
//
// # What this slice does not do
//
// The pool is the mechanism; the policy that uses it is later M6 slices. This package
// does not pause an idle member, resume a paused one, take a snapshot or drain a node —
// SBX-062, SBX-064 and SBX-065 own those, and each is wired to a Filler, an Adopter and a
// Discarder rather than to this pool's internals. Nothing here is connected to the daemon
// yet: pkg/sandboxd builds the Manager, and the pool is a node component a later slice
// starts beside it. What is here is the thing those slices stand on — a bounded,
// observable set of warm instances and a lease that cannot be handed out twice.
//
// Two limits are prerequisites of wiring it to a node, not gaps in the lease:
//
//   - H7. A paused member is treated as costing no RAM, and no member's disk or memory
//     image is counted against the node. Both depend on the Filler really pausing the
//     member and on the node measuring a member's disk; until SBX-062 supplies that, the
//     pool's "paused is nearly free" is the design's claim, not something it verifies.
//   - H8. Instance identity in this build is the sandbox ID: pkg/vminstance, the jailer's
//     cgroup and the network namespace are all keyed by it, and a member has only a
//     provisional ID until a lease rekeys it. There is no rekey path yet, so a real
//     Adopter cannot be written until SBX-062 adds one. The Adopter seam is the shape that
//     path must fill.
package pool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// Tier is which kind of warm member a request wants, and which kind a member is.
type Tier string

const (
	// TierPaused is a member whose snapshot is loaded but whose VM is not running:
	// about no RAM, and a resume rather than a boot to use. It is the default tier.
	TierPaused Tier = "paused"
	// TierRunning is a member that is booted and whose guest agent is listening but
	// which has no workload yet: the fastest to lease, at the cost of a full VM's
	// memory while it waits. It is an operator's opt-in.
	TierRunning Tier = "running"
)

// Valid reports whether t is one of the two tiers.
func (t Tier) Valid() bool { return t == TierPaused || t == TierRunning }

// normalize turns the zero value into the default tier, so a caller that names no
// tier asks for the cheap one. Any other value is left for validation to refuse.
func (t Tier) normalize() Tier {
	if t == "" {
		return TierPaused
	}
	return t
}

// Key is the identity of one pool: the template a member was built from and the size
// it was built at. Two members share a pool only if they can serve the same request,
// and a size is not interchangeable the way an allowlist is — a member's memory is
// fixed when it boots — so the size is part of the key.
//
// Template is compared exactly, as given. Resolving a caller's reference (a name to
// its newest version, a pin to its artifact) is pkg/golden's job and the manager's;
// the pool matches what the operator declared a pool for, so a request and a Spec
// that name the same template string are the same pool and nothing else is inferred.
type Key struct {
	Template string
	VCPUs    int
	MemoryMB int
}

// String renders a key for a message: the template and the shape it is built at.
func (k Key) String() string {
	return fmt.Sprintf("%s (%d vCPU, %d MiB)", k.Template, k.VCPUs, k.MemoryMB)
}

// valid reports whether k describes a pool this package can hold a member for.
func (k Key) valid() error {
	if strings.TrimSpace(k.Template) == "" {
		return fmt.Errorf("%w: a template is required", ErrInvalid)
	}
	if k.VCPUs <= 0 {
		return fmt.Errorf("%w: %s needs a positive vCPU count", ErrInvalid, k.Template)
	}
	if k.MemoryMB <= 0 {
		return fmt.Errorf("%w: %s needs a positive memory size", ErrInvalid, k.Template)
	}
	return nil
}

// Member is one pre-built instance waiting in a pool, or the instance a lease handed
// to a caller. The pool treats the fields other than ID, Key and Tier as opaque: they
// are whatever the Filler needs to describe the instance to the Adopter and the
// caller (a disk, a namespace, an address), and this package neither reads nor
// rewrites them.
type Member struct {
	// ID is the member's provisional identity inside the pool. It is not a sandbox
	// ID: the Adopter rekeys the instance to the caller's sandbox ID at claim. It
	// must be unique among the members a pool holds at once, because that uniqueness
	// is what the "no two leases on one instance" guarantee is made of.
	ID string

	// Key and Tier say what the member was built as. The pool sets them from the
	// Spec and the fill it asked for rather than trusting the Filler to repeat them.
	Key  Key
	Tier Tier

	// InstanceID is the node's own identity for the running-or-paused VM — the
	// pkg/vminstance ID the launcher published — so the Adopter can find the process,
	// the socket and the jail the member lives in.
	InstanceID string
	// NetNS is the network namespace the member's VM was started in. A paused member
	// keeps it; a lease applies the caller's policy to it.
	NetNS string
	// Disk is the member's own root filesystem. A paused member's disk is the one its
	// snapshot will resume onto.
	Disk string
	// JailRoot is the jail directory the member's VM runs in, when it runs in one. It is
	// recorded because the jailer's layout, not the pool's, and a sandbox record must not
	// re-derive it.
	JailRoot string
}

// ClaimRequest is what a caller asks the pool for: the pool to take from, the tier it
// would prefer, and the sandbox the member becomes.
type ClaimRequest struct {
	// Key is the pool to lease from. It must match a declared Spec exactly.
	Key
	// Tier is the preferred tier. Empty means TierPaused. A claim falls back to the
	// other tier when the preferred one is empty — a warm member of either tier beats
	// a cold boot — and the returned Lease says which tier it got.
	Tier Tier
	// SandboxID is the sandbox the member is rekeyed to. Required: a lease with no
	// owner would be an instance nobody can find again.
	SandboxID string
	// Owner is who asked, passed through to the Adopter for the registry and quota
	// bookkeeping. Empty is allowed, as it is on a create.
	Owner string
	// Allow is the egress allowlist the Adopter applies to the member's namespace.
	Allow []string
}

// valid reports whether req describes a lease this pool can make.
func (r ClaimRequest) valid() error {
	if err := r.Key.valid(); err != nil {
		return err
	}
	if !r.Tier.normalize().Valid() {
		return fmt.Errorf("%w: %q is not a tier (want %q or %q)", ErrInvalid, r.Tier, TierPaused, TierRunning)
	}
	if strings.TrimSpace(r.SandboxID) == "" {
		return fmt.Errorf("%w: a claim needs the sandbox ID it is leased to", ErrInvalid)
	}
	return nil
}

// Lease is one member handed to a caller: the instance (rekeyed to the sandbox by the
// Adopter), the request it answered, and when it was taken.
type Lease struct {
	Member  Member
	Request ClaimRequest
	At      time.Time
}

// Filler builds one warm member for a pool: it boots (or resumes and pauses) an
// instance of this key and tier and returns it ready to be leased, or explains why it
// could not. It runs in the refill loop, outside the pool's lock, so a slow boot does
// not stop a claim from another pool.
//
// It is an interface for the reason every seam in pkg/sandbox is one: a unit test
// cannot boot a VMM (and this package's tests must not need KVM), so it hands back the
// member the real Filler would and holds the pool to the decisions — the count, the
// bound, the exclusion — that are this package's.
type Filler interface {
	Fill(ctx context.Context, key Key, tier Tier) (Member, error)
}

// Adopter turns a claimed member into a caller's sandbox: it rekeys the instance to
// the request's sandbox ID, applies that sandbox's network policy (the allowlist) to
// the namespace the member already has, and updates the node's registry so a reader
// resolves the sandbox ID, not the provisional one. It returns the member as it now
// is, so the caller has the instance's current handles.
//
// It is the "claim is a lease, not a boot" step made a seam: the mechanics belong to
// the manager and pkg/vminstance, and the pool owns only when it runs and that it
// happens after the member is taken out of the pool, never before.
type Adopter interface {
	Adopt(ctx context.Context, m Member, req ClaimRequest) (Member, error)
}

// Reverter is the optional inverse of Adopter for the one failure an Adopter cannot
// roll back itself: a lease that adopted successfully and then could not be committed.
// The pool calls it before discarding the member, so no ready sandbox record is left
// pointing at a VM that is about to be freed. A test Adopter need not implement it.
type Reverter interface {
	Revert(ctx context.Context, m Member, req ClaimRequest) error
}

// Discarder frees a member the pool will not keep — one it built but cannot hold
// (over its maximum), one whose adoption failed, or one a caller released after use.
// It is how a member that never becomes a sandbox still leaves no instance behind.
type Discarder interface {
	Discard(ctx context.Context, m Member) error
}

// Reserver asks the node whether it can spend the memory a fill is about to take, before
// the fill runs, and returns the release to give back if the member never enters the pool.
//
// It is the pool's door to admission (pkg/sandbox's quota): without it a fill is invisible
// until it completes, so a create admitted while the fill is in flight and the fill that
// then finishes are promised the same memory. A Reserver that refuses leaves the hole
// empty for the next pass, which is the correct answer for a node that cannot afford the
// member: the pool degrades to smaller, not to overcommitted.
//
// Only the running tier is reserved: a paused member's memory is a file on disk, and a
// node does not set aside RAM for a file.
type Reserver interface {
	// Reserve asks for the memory of one member of this key and tier. It returns a
	// release to call if the member does not become a warm member the pool counts, or an
	// error if the node cannot afford it. A nil release is a node that does not account
	// for this reservation; it is the Reserver's to decide.
	Reserve(ctx context.Context, key Key, tier Tier) (release func(), err error)
}

// Config configures a Pool. Every seam is required: a pool that cannot build, cannot
// hand off or cannot free a member is a leak with a scheduler in front of it.
type Config struct {
	// Filler builds members. Required.
	Filler Filler
	// Adopter hands a claimed member to a sandbox. Required.
	Adopter Adopter
	// Discarder frees a member the pool will not keep. Required.
	Discarder Discarder

	// Reserver asks admission whether the node can afford a fill before it runs. Nil
	// means this pool is not part of a node's admission — it is used on its own, and its
	// fills are not reserved. A daemon wiring the pool to its quota sets it, and then a
	// fill that would not fit is skipped rather than overcommitting the node.
	Reserver Reserver

	// MaxFills is how many fills may run at once. Zero means DefaultMaxFills. It is
	// the bound on refill: a pool drained by many claims at once does not start one
	// boot per slot all together.
	MaxFills int

	// Now is the clock a lease is stamped with. Nil is time.Now.
	Now func() time.Time
}

// DefaultMaxFills is how many members a refill builds at once when the node does not
// say. Two is a compromise: enough that one drained pool refills without serializing
// every member, few enough that a dozen pools waking at once cannot saturate the node.
const DefaultMaxFills = 2

// Spec declares one pool: a key and how many members of each tier to keep warm. It is
// the operator's statement of "expected concurrency plus headroom" for this template
// and size, and the count is the maximum refill will not exceed.
type Spec struct {
	Key
	// Paused and Running are how many members to keep in each tier. A tier with zero
	// keeps none, which is how a node opts out of the RAM cost of the running tier or
	// out of a pool altogether.
	Paused  int
	Running int
}

// valid reports whether the spec describes a pool this package can keep.
func (s Spec) valid() error {
	if err := s.Key.valid(); err != nil {
		return err
	}
	if s.Paused < 0 {
		return fmt.Errorf("%w: pool %s would keep %d paused members", ErrInvalid, s.Key, s.Paused)
	}
	if s.Running < 0 {
		return fmt.Errorf("%w: pool %s would keep %d running members", ErrInvalid, s.Key, s.Running)
	}
	return nil
}

// ErrEmpty means the pool has no warm member to lease for the requested key and tier
// right now. It is not a failure: a caller handles it by falling back to a cold
// create. It is a typed value rather than a wait so that the slow path is the
// caller's to bound, not this package's to hide.
var ErrEmpty = errors.New("pool: no warm member available")

// ErrInvalid means the request or the pool's configuration cannot be acted on: a
// missing template, a non-positive size, a tier that is not a tier.
var ErrInvalid = errors.New("pool: invalid")

// poolState is one declared pool: the members it holds per tier, and how many of each
// the operator asked it to keep.
type poolState struct {
	paused  []Member
	running []Member
	max     map[Tier]int
}

// take removes one member, preferring the requested tier and falling back to the
// other. It returns false when both tiers are empty. It is called with the pool's lock
// held, which is what makes two concurrent claims unable to get the same member: the
// slice is the only source, and removing from it is the lease.
func (s *poolState) take(preferred Tier) (Member, Tier, bool) {
	if preferred == TierRunning {
		if m, ok := pop(&s.running); ok {
			return m, TierRunning, true
		}
		if m, ok := pop(&s.paused); ok {
			return m, TierPaused, true
		}
		return Member{}, "", false
	}
	if m, ok := pop(&s.paused); ok {
		return m, TierPaused, true
	}
	if m, ok := pop(&s.running); ok {
		return m, TierRunning, true
	}
	return Member{}, "", false
}

// pop removes the last member of a slice, or reports that it had none.
func pop(list *[]Member) (Member, bool) {
	n := len(*list)
	if n == 0 {
		return Member{}, false
	}
	m := (*list)[n-1]
	*list = (*list)[:n-1]
	return m, true
}

// Pool is one node's warm pools, keyed by template and size. It is safe for
// concurrent use: a claim and a refill can run at once, and two claims racing for the
// last member are ordered by the lock so exactly one gets it.
type Pool struct {
	cfg Config

	mu    sync.Mutex
	pools map[Key]*poolState
	order []Key // declaration order, so refill walks the pools deterministically

	// refillMu serializes refill passes, so two of them cannot both decide a pool is
	// short and then overfill it. Claims never take it.
	refillMu sync.Mutex
	// maxFills is how many members a refill pass builds at once: the bound that keeps a
	// drained node from starting one boot per hole.
	maxFills int
	// wake carries at most one pending "a pool is short" signal. A claim sends without
	// blocking; a refill drains it, so many claims between two refills cost one pass.
	wake chan struct{}
	// leases is the node's live leases and the record of which instance belongs to
	// which sandbox (SBX-061, lease.go). It is the pool's, not a global, because two
	// pools on one node share no member and therefore no lease.
	leases *Ledger

	// pendingRunningMB is the guest memory of running fills that were admitted by a
	// Reserver before their members existed. It is charged from before the fill boots
	// until the member is admitted (the pool's own list takes over) or discarded, so a
	// create or a second fill cannot be promised the same RAM during a boot.
	pendingRunningMB int64

	// cleanups are discard work that failed and is retained for retry: a member is
	// already out of the pool's count and the only handle that can still free it.
	cleanupMu sync.Mutex
	cleanups  []cleanupTask
}

// cleanupTask is one retained cleanup: the member to free, and if its lease was kept
// because the free failed, the sandbox/instance keys to release once it succeeds. A
// revert is retried ahead of the discard when an Adopter's rollback also failed.
type cleanupTask struct {
	member    Member
	request   ClaimRequest
	instance  string
	release   bool
	revert    bool
	onSuccess func()
}

// New builds a pool from the node's declared specs, or says what is missing. It
// refuses a configuration it cannot honour — a missing seam, a non-positive size, a
// negative count, the same key declared twice — because a pool that guessed at one of
// these would hold members it cannot hand off or count.
func New(cfg Config, specs ...Spec) (*Pool, error) {
	if cfg.Filler == nil {
		return nil, errors.New("pool: a filler is required: the pool has no other way to build a member")
	}
	if cfg.Adopter == nil {
		return nil, errors.New("pool: an adopter is required: a claimed member has to become the caller's sandbox")
	}
	if cfg.Discarder == nil {
		return nil, errors.New("pool: a discarder is required: a member the pool will not keep must be freed")
	}
	if cfg.MaxFills < 0 {
		return nil, fmt.Errorf("pool: max fills %d is negative", cfg.MaxFills)
	}
	maxFills := cfg.MaxFills
	if maxFills == 0 {
		maxFills = DefaultMaxFills
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	p := &Pool{
		cfg:      cfg,
		pools:    make(map[Key]*poolState, len(specs)),
		order:    make([]Key, 0, len(specs)),
		maxFills: maxFills,
		wake:     make(chan struct{}, 1),
		leases:   NewLedger(),
	}
	p.cfg.Now = now

	for _, spec := range specs {
		if err := spec.valid(); err != nil {
			return nil, err
		}
		if _, dup := p.pools[spec.Key]; dup {
			return nil, fmt.Errorf("%w: pool %s is declared twice", ErrInvalid, spec.Key)
		}
		p.pools[spec.Key] = &poolState{
			max: map[Tier]int{
				TierPaused:  spec.Paused,
				TierRunning: spec.Running,
			},
		}
		p.order = append(p.order, spec.Key)
	}
	return p, nil
}

// Claim leases one warm member and hands it to the sandbox the request names. It takes
// the member out of the pool first — so a concurrent claim cannot also take it — then
// reserves its instance and the sandbox in the lease ledger, then asks the Adopter to
// rekey it. If adoption fails the member is discarded rather than returned, because a
// half-adopted instance is not warm for anyone.
//
// It returns ErrEmpty at once when no member is available, having asked for a refill
// on the way out, so the caller can cold-create while the pool rebuilds. ErrLeased means
// the sandbox or the instance is already on another lease, which the ledger refuses
// before the Adopter can reach the instance. Any other error is a real one and leaves
// the member freed.
func (p *Pool) Claim(ctx context.Context, req ClaimRequest) (Lease, error) {
	if err := req.valid(); err != nil {
		return Lease{}, err
	}
	// The sandbox ID is one identity across the ledger, Adopt, admission and teardown;
	// normalizing it here keeps a padded claim from storing a lease nobody can release.
	req.SandboxID = strings.TrimSpace(req.SandboxID)

	// Finish any retained cleanup from an earlier failed release or discard. It is best
	// effort here: a cleanup that still fails stays retained and the claim continues.
	if err := p.retryCleanups(ctx); err != nil {
		log.Warn().Err(err).Msg("Could not finish a retained warm pool cleanup; it stays queued")
	}

	p.mu.Lock()
	state, ok := p.pools[req.Key]
	if !ok {
		p.mu.Unlock()
		return Lease{}, fmt.Errorf("%w: no pool for %s", ErrEmpty, req.Key)
	}
	// A duplicate claim is refused before a healthy member is taken: the ledger holds
	// the sandbox key, so no member should be drained and discarded for a repeated call.
	if _, held := p.leases.Lookup(req.SandboxID); held {
		p.mu.Unlock()
		return Lease{}, fmt.Errorf("%w: sandbox %q already holds a lease", ErrLeased, req.SandboxID)
	}
	member, tier, ok := state.take(req.Tier.normalize())
	if !ok {
		p.mu.Unlock()
		// Nothing to lease: ask the pool to rebuild, but do not wait for it. The
		// caller's fallback is a cold create, which must not queue behind a boot.
		p.kick()
		return Lease{}, fmt.Errorf("%w: %s", ErrEmpty, req.Key)
	}
	// The tier is the one the member was really in, which a fallback may have made
	// different from the request's preference.
	member.Tier = tier

	// The ledger reservation happens while the pool lock is still held, so the member
	// is never absent from both the pool's lists and the ledger: a concurrent claim or
	// create measuring HeldMemoryMB sees it either in the pool or in the reservation.
	//
	// A member the ledger refuses is NOT put back in the pool — if the conflict is its
	// instance it would be taken again by the next claim (the stack is LIFO) and refuse
	// that one too. It is freed instead, which is the honest answer: this instance is
	// not leaseable right now, and the node must not hold it warm.
	if err := p.leases.Reserve(member, req); err != nil {
		p.mu.Unlock()
		derr := p.discardOrQueue(ctx, cleanupTask{member: member})
		p.kick()
		if derr != nil {
			return Lease{}, errors.Join(err, derr)
		}
		return Lease{}, err
	}
	p.mu.Unlock()

	adopted, err := p.cfg.Adopter.Adopt(ctx, member, req)
	if err != nil {
		// The member is out of the pool and not usable: free it, and only drop the
		// reservation once the free succeeded (or queue the retry that will).
		derr := p.discardOrQueue(ctx, cleanupTask{
			member:   member,
			request:  req,
			instance: member.InstanceID,
			release:  true,
		})
		p.kick()
		if derr != nil {
			return Lease{}, fmt.Errorf("pool: adopt a member for sandbox %q: %w", req.SandboxID, errors.Join(err, derr))
		}
		return Lease{}, fmt.Errorf("pool: adopt a member for sandbox %q: %w", req.SandboxID, err)
	}

	lease := Lease{Member: adopted, Request: req, At: p.cfg.Now().UTC()}
	if err := p.leases.Commit(req.SandboxID, lease); err != nil {
		task := cleanupTask{
			member:   adopted,
			request:  req,
			instance: member.InstanceID,
			release:  true,
			revert:   true,
		}
		derr := p.discardOrQueue(ctx, task)
		p.kick()
		if derr != nil {
			return Lease{}, errors.Join(err, derr)
		}
		return Lease{}, err
	}

	// A leased slot is a hole: refill it now, in the background.
	p.kick()
	return lease, nil
}

// Release gives a lease back. The member is discarded, not returned to the pool: an
// instance that served a sandbox carries that sandbox's writes on its disk and in its
// memory, so it is not warm for the next caller — it is that caller's evidence. The
// slot is refilled with a fresh member in the background.
//
// Releasing a lease that is no longer live — already released, or superseded because the
// sandbox ID was leased again — is refused with ErrStaleLease and frees nothing: the
// instance belongs to whoever holds it now, and freeing it here would take it from them.
func (p *Pool) Release(ctx context.Context, lease Lease) error {
	sandbox, instance := lease.Request.SandboxID, lease.Member.InstanceID
	leaseNow, ok := p.leases.BeginRelease(sandbox, instance)
	if !ok {
		return fmt.Errorf("%w: sandbox %q does not hold instance %q", ErrStaleLease, sandbox, instance)
	}
	task := cleanupTask{
		member:   leaseNow.Member,
		request:  leaseNow.Request,
		instance: instance,
		release:  true,
	}
	// Discard first, release the ledger entry only after it succeeded: a failed free
	// keeps the lease retryable through this same call (and queued for a later pass),
	// rather than turning the retry into ErrStaleLease with the VM leaked.
	if err := p.runCleanupTask(ctx, task); err != nil {
		p.leases.CancelRelease(sandbox, instance)
		p.queueCleanup(task)
		return err
	}
	p.leases.FinishRelease(sandbox, instance)
	if task.onSuccess != nil {
		task.onSuccess()
	}
	p.kick()
	return nil
}

// Lease returns the lease a sandbox holds, if it still holds one. It is how a caller
// checks whether an ID is a pool member without a second record of it anywhere.
func (p *Pool) Lease(sandbox string) (Lease, bool) {
	return p.leases.Lookup(sandbox)
}

// Available reports how many members each tier holds for a key right now. A key with
// no declared pool reports zero for both. It is what a metrics exporter reads — the
// `sandbox_pool_available{tier}` gauge — and what a test asserts a refill against.
func (p *Pool) Available(key Key) map[Tier]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	counts := map[Tier]int{TierPaused: 0, TierRunning: 0}
	state, ok := p.pools[key]
	if !ok {
		return counts
	}
	counts[TierPaused] = len(state.paused)
	counts[TierRunning] = len(state.running)
	return counts
}

// Keys returns the declared pools in the order they were declared, so a caller can
// walk them without taking the map's order for a decision.
func (p *Pool) Keys() []Key {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Key(nil), p.order...)
}

// HeldMemoryMB is the guest memory the pool is holding right now, which admission counts
// against the node's memory (pkg/sandbox's WarmPool) so the pool and a create cannot both
// be promised the same RAM.
//
// It counts the RUNNING tier and not the paused one, and that is the pool's whole cost
// story rather than a shortcut: a paused member's memory is a file on disk, so it holds
// no RAM and admits a create the node can actually serve — that is what lets a node keep
// dozens of paused sandboxes in a fraction of the memory they would use running. A running
// member is booted, so its guest memory is spent from the moment the pool fills the slot,
// whether or not anyone has leased it. Counting paused members too would reserve memory
// the node is not using and turn the tier that makes the pool cheap into the one that
// makes it expensive to fill.
//
// A running member that is reserved but not yet committed — taken by a claim in progress —
// is still counted, and a running fill is counted before its member exists. Without
// either, a create could be admitted against a node whose member is mid-handoff or
// mid-boot, and be followed by the record that makes the same memory spent. The member
// leaves this number when its reservation commits (or its fill hold is released on
// admission), at which point its record carries it; the leasing create is credited for
// its own reservation (pkg/sandbox admitLease). The brief overlap while the record is
// being written is the safe direction, and there is no window where the memory is
// counted zero times.
func (p *Pool) HeldMemoryMB() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	var total int64
	for _, state := range p.pools {
		for _, m := range state.running {
			total += int64(m.Key.MemoryMB)
		}
	}
	total += p.leases.ReservedMemoryMB()
	total += p.pendingRunningMB
	return total
}

// ReservedMemoryMB is the guest memory of the members whose lease is reserved but whose
// sandbox record is not written yet. Those members are in HeldMemoryMB — the pool is still
// holding them — and they are the memory a leasing create is credited for, because it is
// about to take that same memory over rather than ask the node for more. See
// pkg/sandbox's admitLease for the order that makes this exact.
func (p *Pool) ReservedMemoryMB() int64 {
	return p.leases.ReservedMemoryMB()
}

// ReservedMemoryFor is the reserved memory of one sandbox's claim, not every claim in
// flight: a lease is credited only for the member it is taking over, so a paused lease
// can never borrow a running lease's reservation.
func (p *Pool) ReservedMemoryFor(sandbox string) int64 {
	return p.leases.ReservedMemoryFor(sandbox)
}

// HoldFillMemory records the memory of one admitted fill before it boots, and returns
// the release for the moment its fate is settled. It is what makes a fill visible to
// HeldMemoryMB while no member exists yet.
func (p *Pool) HoldFillMemory(key Key, tier Tier) func() {
	if tier != TierRunning {
		return func() {}
	}
	amount := int64(key.MemoryMB)
	p.mu.Lock()
	p.pendingRunningMB += amount
	p.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			p.pendingRunningMB -= amount
			if p.pendingRunningMB < 0 {
				p.pendingRunningMB = 0
			}
			p.mu.Unlock()
		})
	}
}

// MemberIDs lists the pool member and instance identities currently held warm. ID
// allocation consults it so a sandbox cannot be created under a name a pool member
// already uses for its namespace, disk or instance.
func (p *Pool) MemberIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []string
	for _, state := range p.pools {
		for _, m := range state.paused {
			ids = append(ids, memberIDs(m)...)
		}
		for _, m := range state.running {
			ids = append(ids, memberIDs(m)...)
		}
	}
	return ids
}

func memberIDs(m Member) []string {
	switch {
	case m.ID == "" && m.InstanceID == "":
		return nil
	case m.ID == "":
		return []string{m.InstanceID}
	case m.InstanceID == "" || m.InstanceID == m.ID:
		return []string{m.ID}
	default:
		return []string{m.ID, m.InstanceID}
	}
}

// ReleaseSandbox releases the live lease a sandbox holds if it still holds the instance
// the teardown found, so removing or reaping a leased sandbox does not leave a dead
// lease in the ledger until the process restarts. A sandbox with no matching lease is
// already done, which makes a retried teardown idempotent.
func (p *Pool) ReleaseSandbox(ctx context.Context, sandbox, instance string) error {
	lease, ok := p.leases.Lookup(sandbox)
	if !ok || lease.Member.InstanceID != instance {
		return nil
	}
	if err := p.Release(ctx, lease); err != nil {
		if errors.Is(err, ErrStaleLease) {
			// Already released, or another release/cleanup path won the single-flight.
			return nil
		}
		return err
	}
	return nil
}

// kick asks for a refill without blocking. The channel is buffered to one, so a burst
// of claims between two passes collapses into the single pass that matters.
func (p *Pool) kick() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// discard frees one member. It runs on a context detached from the caller's, because the
// commonest reason an Adopt fails is that the caller's context was cancelled, and freeing
// the instance with the dead context would fail for exactly the reason it is needed —
// leaking the VM, the netns and the disk. The caller's values are kept for logging, but
// its cancellation is not inherited.
//
// It reports a failure to free. There is no sweeper that would find this instance later:
// a member is dropped from the pool's accounting before it is discarded, so nothing else
// names it, and the caller that asked for it is the only one who can retry.
func (p *Pool) discard(ctx context.Context, m Member) error {
	// WithoutCancel keeps the caller's values (trace ids, logger fields) and drops its
	// deadline: the order of these calls is the point, so they are not merged.
	ctx = context.WithoutCancel(ctx)
	if err := p.cfg.Discarder.Discard(ctx, m); err != nil {
		log.Warn().Err(err).
			Str("member", m.ID).
			Str("instance", m.InstanceID).
			Msg("Could not free a warm pool member; nothing else names it, so this is a leak until it is freed by hand")
		return fmt.Errorf("pool: free member %q (instance %q): %w", m.ID, m.InstanceID, err)
	}
	return nil
}

// runCleanupTask rolls back the Adopt's record if asked, then discards the member. It
// does not touch the ledger; the caller holds or just acquired the release mark and
// finishes or cancels it around this call.
func (p *Pool) runCleanupTask(ctx context.Context, task cleanupTask) error {
	if task.revert {
		if reverter, ok := p.cfg.Adopter.(Reverter); ok {
			if err := reverter.Revert(context.WithoutCancel(ctx), task.member, task.request); err != nil {
				return fmt.Errorf("pool: roll back sandbox %q: %w", task.request.SandboxID, err)
			}
		}
	}
	return p.discard(ctx, task.member)
}

// cleanup runs one retained cleanup: for a release task it first claims the same
// single-flight mark Release uses, so a retained retry and a direct Release cannot both
// discard one member. The mark is released only when the discard succeeds, and the
// ledger entry is ended only after that.
func (p *Pool) cleanup(ctx context.Context, task cleanupTask) error {
	if !task.release {
		if err := p.runCleanupTask(ctx, task); err != nil {
			return err
		}
		if task.onSuccess != nil {
			task.onSuccess()
		}
		return nil
	}
	if _, ok := p.leases.BeginRelease(task.request.SandboxID, task.instance); !ok {
		// The lease is already released, or another path is releasing it right now.
		// That path either finishes it or queues its own retry, so this task is done.
		return nil
	}
	if err := p.runCleanupTask(ctx, task); err != nil {
		p.leases.CancelRelease(task.request.SandboxID, task.instance)
		return err
	}
	p.leases.FinishRelease(task.request.SandboxID, task.instance)
	if task.onSuccess != nil {
		task.onSuccess()
	}
	return nil
}

// discardOrQueue runs a cleanup and retains it for retry when it fails, so a transient
// discarder failure does not become a permanent leak with no handle left to retry it.
func (p *Pool) discardOrQueue(ctx context.Context, task cleanupTask) error {
	if err := p.cleanup(ctx, task); err != nil {
		p.queueCleanup(task)
		return err
	}
	return nil
}

func (p *Pool) queueCleanup(task cleanupTask) {
	p.cleanupMu.Lock()
	p.cleanups = append(p.cleanups, task)
	p.cleanupMu.Unlock()
}

// retryCleanups tries every retained cleanup once, dropping the ones whose lease another
// path already released or whose discard now succeeds, and keeping the rest.
func (p *Pool) retryCleanups(ctx context.Context) error {
	p.cleanupMu.Lock()
	tasks := p.cleanups
	p.cleanups = nil
	p.cleanupMu.Unlock()
	if len(tasks) == 0 {
		return nil
	}
	var remaining []cleanupTask
	var problems []error
	for _, task := range tasks {
		if task.release {
			lease, ok := p.leases.Lookup(task.request.SandboxID)
			if !ok || lease.Member.InstanceID != task.instance {
				continue
			}
		}
		if err := p.cleanup(ctx, task); err != nil {
			problems = append(problems, err)
			remaining = append(remaining, task)
		}
	}
	if len(remaining) > 0 {
		p.cleanupMu.Lock()
		p.cleanups = append(p.cleanups, remaining...)
		p.cleanupMu.Unlock()
	}
	return errors.Join(problems...)
}
