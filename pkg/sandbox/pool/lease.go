package pool

import (
	"errors"
	"fmt"
	"slices"
	"sync"
)

// The lease protocol (SBX-061): what a lease is, and the one thing the pool guarantees
// about it — an instance is on at most one lease at a time.
//
// # Why a ledger on top of "take"
//
// Taking a member out of a pool already means two claims cannot pop the same slice
// entry. But a lease is not only "this member was taken": it is "this instance belongs
// to this sandbox". Those are different claims, and a bug can break the second while
// the first still holds — a Filler that reused an instance ID, an Adopter that rekeyed
// an instance, two pools built from the same template handed the same instance. The
// ledger is the invariant checked directly: an instance ID and a sandbox ID must both be
// unclaimed before a member becomes a sandbox, and every later step re-checks what it is
// about to record rather than trusting the step before it.
//
// # Two keys, both unique
//
//   - A sandbox has one lease. Claiming the same sandbox ID twice while the first lease
//     is live is refused: the second would rekey an instance the first caller is using.
//   - An instance has one lease. Two members that carry the same InstanceID are the "two
//     leases on one instance" the spec forbids, and the second is refused whatever
//     sandbox it names. This is checked on Reserve *and* on Commit, because the Adopter
//     is allowed to rekey and could otherwise move a lease onto an instance that is
//     already taken.
//
// # No identity, no lease
//
// A member with no InstanceID cannot be excluded from a second lease, so it is refused
// rather than leased. The alternative — leasing something the ledger cannot name — is
// exactly the double booking this type exists to prevent, and it would make the
// guarantee true only for members that happened to carry an identity.
//
// # A lease is released once, and only by its holder
//
// Release takes the lease it is ending, not only the sandbox ID. A sandbox ID may be
// claimed again after its lease ends, so a late release of the *old* lease must not free
// the new one, and must not free the old instance a second time. Release therefore
// compares the instance the ledger actually holds against the instance the caller is
// releasing, and reports whether it was the live lease.

// ErrLeased means the sandbox already has a live lease, or the instance already belongs
// to one. It is distinct from ErrEmpty: the pool may be full of members and still
// refuse, because the conflict is about identity, not availability.
var ErrLeased = errors.New("pool: already leased")

// ErrStaleLease means the lease a caller tried to release is no longer the one the
// ledger holds for that sandbox: it was already released, or the sandbox ID has been
// leased again since. Releasing it would free somebody else's lease, so it is refused.
var ErrStaleLease = errors.New("pool: that lease is no longer live")

// Ledger is the node's live leases, in memory. It is the pool's own bookkeeping, not a
// store: a lease lives as long as the process that made it, and a daemon restart has no
// live leases to remember — the members it was holding are gone with it, and its
// sandboxes are the record store's to reconcile.
type Ledger struct {
	mu         sync.Mutex
	bySandbox  map[string]Lease
	byInstance map[string]string // instance ID -> the sandbox that holds it
	// releasing marks a sandbox whose lease is being discarded right now, so two
	// concurrent Release/ReleaseSandbox/cleanup paths cannot both free the same
	// member. A failed discard cancels the mark and leaves the lease retryable.
	releasing map[string]string
	// reserved marks the sandboxes whose lease is reserved but not yet committed. A
	// reservation's instance memory is still counted by the pool (see Pool.HeldMemoryMB)
	// until the sandbox's own record commits it, and a claim that is about to lease it
	// is credited for its own reservation, so a running handoff is never counted zero
	// times (the brief overlap while the record is written is the safe direction).
	reserved map[string]Member
}

// NewLedger returns an empty ledger.
func NewLedger() *Ledger {
	return &Ledger{
		bySandbox:  map[string]Lease{},
		byInstance: map[string]string{},
		releasing:  map[string]string{},
		reserved:   map[string]Member{},
	}
}

// BeginRelease claims the single-flight right to discard one lease. It succeeds only
// when the sandbox still holds that exact instance and no other caller is releasing
// it; the caller must finish with FinishRelease on success or CancelRelease on failure.
// This is what makes Release, ReleaseSandbox, and retained cleanup retries free an
// instance exactly once.
func (l *Ledger) BeginRelease(sandbox, instance string) (Lease, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lease, ok := l.bySandbox[sandbox]
	if !ok || lease.Member.InstanceID != instance {
		return Lease{}, false
	}
	if _, busy := l.releasing[sandbox]; busy {
		return Lease{}, false
	}
	l.releasing[sandbox] = instance
	return lease, true
}

// CancelRelease clears a release mark after a failed discard, leaving the lease live
// so the caller (or a retained cleanup task) can retry it.
func (l *Ledger) CancelRelease(sandbox, instance string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.releasing[sandbox] == instance {
		delete(l.releasing, sandbox)
	}
}

// FinishRelease ends the lease whose discard succeeded under BeginRelease.
func (l *Ledger) FinishRelease(sandbox, instance string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.releasing[sandbox] != instance {
		return false
	}
	delete(l.releasing, sandbox)
	lease, ok := l.bySandbox[sandbox]
	if !ok || lease.Member.InstanceID != instance {
		return false
	}
	delete(l.bySandbox, sandbox)
	delete(l.reserved, sandbox)
	if lease.Member.InstanceID != "" && l.byInstance[lease.Member.InstanceID] == sandbox {
		delete(l.byInstance, lease.Member.InstanceID)
	}
	return true
}

// Reserve records a lease about to be handed out and refuses it if either key is taken
// or the member has no instance identity. It is called before the Adopter runs, so a
// lease the ledger refuses never reaches an instance.
//
// Reserve is not the last check: Commit re-checks the instance, because the Adopter may
// rekey it. Reserve's job is to hold both keys against a racing claim in the window
// between taking a member and adopting it.
func (l *Ledger) Reserve(m Member, req ClaimRequest) error {
	if err := m.identify(); err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	sandbox := req.SandboxID
	if existing, ok := l.bySandbox[sandbox]; ok {
		return fmt.Errorf("%w: sandbox %q already holds instance %q", ErrLeased, sandbox, existing.Member.InstanceID)
	}
	if holder, ok := l.byInstance[m.InstanceID]; ok {
		return fmt.Errorf("%w: instance %q is already leased to sandbox %q", ErrLeased, m.InstanceID, holder)
	}

	// Record it now; the member is replaced by the adopted one at Commit.
	l.bySandbox[sandbox] = Lease{Member: m, Request: req}
	l.byInstance[m.InstanceID] = sandbox
	l.reserved[sandbox] = m
	return nil
}

// Commit replaces a reserved lease with the adopted one. It re-checks the instance the
// Adopter returned: an Adopter that rekeys an instance onto one another sandbox already
// holds must not be able to create the second lease the ledger refused, so the commit is
// refused instead. When the Adopter rekeys the instance to a new ID, the reservation's
// old instance key is dropped so it does not linger as a phantom holder.
//
// A sandbox with no reservation is refused, because a commit for a lease that was never
// reserved is a caller that skipped the protocol.
func (l *Ledger) Commit(sandbox string, lease Lease) error {
	if err := lease.Member.identify(); err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	reserved, ok := l.bySandbox[sandbox]
	if !ok {
		return fmt.Errorf("%w: sandbox %q has no reservation to commit", ErrLeased, sandbox)
	}
	if holder, held := l.byInstance[lease.Member.InstanceID]; held && holder != sandbox {
		return fmt.Errorf("%w: instance %q is already leased to sandbox %q", ErrLeased, lease.Member.InstanceID, holder)
	}

	// The reservation may have held a different instance: the Adopter rekeys. Drop that
	// key only if it is still this sandbox's, so a rekey cannot free a key it never owned.
	if reserved.Member.InstanceID != "" && reserved.Member.InstanceID != lease.Member.InstanceID {
		if l.byInstance[reserved.Member.InstanceID] == sandbox {
			delete(l.byInstance, reserved.Member.InstanceID)
		}
	}

	l.bySandbox[sandbox] = lease
	l.byInstance[lease.Member.InstanceID] = sandbox
	delete(l.reserved, sandbox)
	return nil
}

// Release ends the lease the caller holds. It is conditional on the instance: a sandbox
// ID may be leased again after its lease ends, so a late release of the old lease must
// not free the new one. The instance is compared exactly — an empty instance matches
// nothing, so a release with no instance identity is refused rather than treated as "any
// lease for this sandbox", which would be the wildcard that lets a stale caller free
// somebody else's lease. It reports whether the caller's lease was the live one, so the
// pool frees an instance exactly once instead of discarding it again under a new owner.
func (l *Ledger) Release(sandbox, instance string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	lease, ok := l.bySandbox[sandbox]
	if !ok {
		return false
	}
	if lease.Member.InstanceID != instance {
		return false
	}
	delete(l.bySandbox, sandbox)
	delete(l.reserved, sandbox)
	if lease.Member.InstanceID != "" && l.byInstance[lease.Member.InstanceID] == sandbox {
		delete(l.byInstance, lease.Member.InstanceID)
	}
	return true
}

// ReservedMemoryFor is the reserved memory of one sandbox's claim, not every claim in
// flight: a lease is credited only for the member it is taking over, so a paused lease
// can never borrow a running lease's reservation. A paused member holds no RAM until it
// is resumed, so it has no reservation here (the adopter holds its memory explicitly
// when it resumes one).
func (l *Ledger) ReservedMemoryFor(sandbox string) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	m, ok := l.reserved[sandbox]
	if !ok || m.Tier != TierRunning {
		return 0
	}
	return int64(m.Key.MemoryMB)
}

// ReservedMemoryMB is the guest memory of the members whose lease is reserved but whose
// sandbox record is not written yet, and whose memory the pool therefore still counts.
//
// It counts only the running tier, for the same reason HeldMemoryMB does: a paused member
// holds a memory image on disk and no RAM, so a claim on one reserves nothing the node has
// to set aside. Counting a paused reservation here would inflate the pool's number by
// memory nobody is using and refuse creates the node could serve — the exact over-reserve
// the paused tier exists to avoid.
func (l *Ledger) ReservedMemoryMB() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	var total int64
	for _, m := range l.reserved {
		if m.Tier == TierRunning {
			total += int64(m.Key.MemoryMB)
		}
	}
	return total
}

// Lookup returns the lease a sandbox holds, if it holds one. It is how a caller asks
// "is this sandbox a pool member, and which instance is it?" without a second field
// anywhere recording the answer.
func (l *Ledger) Lookup(sandbox string) (Lease, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lease, ok := l.bySandbox[sandbox]
	return lease, ok
}

// Len is how many leases are live. It is what a test and a metric read.
func (l *Ledger) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.bySandbox)
}

// Sandboxes returns the IDs of the sandboxes with a live lease, sorted, so a caller can
// walk them deterministically.
func (l *Ledger) Sandboxes() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.bySandbox))
	for id := range l.bySandbox {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// identify refuses a member the ledger cannot name: one with no InstanceID has no key to
// exclude a second lease with, so it cannot be leased safely.
func (m Member) identify() error {
	if m.InstanceID == "" {
		return fmt.Errorf("%w: member %q has no instance ID, so a second lease on it could not be refused", ErrInvalid, m.ID)
	}
	return nil
}
