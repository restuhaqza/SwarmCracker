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
// the first still holds — a Filler that reused an instance ID, an Adopter retried after
// a partial failure, two pools built from the same template handed the same instance.
// The ledger is the invariant checked directly rather than inferred from how the slices
// happen to be used: before a member becomes a sandbox, its instance ID and the
// sandbox ID must both be unclaimed, and the ledger refuses the lease if either is not.
//
// # Two keys, both unique
//
//   - A sandbox has one lease. Claiming the same sandbox ID twice while the first lease
//     is live is ErrLeased: the second would rekey an instance the first caller is
//     using, and the registry would then have two owners for one ID.
//   - An instance has one lease. Two members that carry the same InstanceID are the
//     "two leases on one instance" the spec forbids, and the second is refused whatever
//     sandbox it names.
//
// A released lease frees both keys, so a sandbox ID may be claimed again after its
// lease ends — that is a new sandbox reusing an old name, which the manager allows.

// ErrLeased means the sandbox already has a live lease, or the instance already belongs
// to one. It is distinct from ErrEmpty: the pool may be full of members and still
// refuse, because the conflict is about identity, not availability.
var ErrLeased = errors.New("pool: already leased")

// Ledger is the node's live leases, in memory. It is the pool's own bookkeeping, not a
// store: a lease lives as long as the process that made it, and a daemon restart has no
// live leases to remember — the members it was holding are gone with it, and its
// sandboxes are the record store's to reconcile.
type Ledger struct {
	mu         sync.Mutex
	bySandbox  map[string]Lease
	byInstance map[string]string // instance ID -> the sandbox that holds it
}

// NewLedger returns an empty ledger.
func NewLedger() *Ledger {
	return &Ledger{
		bySandbox:  map[string]Lease{},
		byInstance: map[string]string{},
	}
}

// Reserve records a lease about to be handed out and refuses it if either key is taken.
// It is called before the Adopter runs, so a lease the ledger refuses never reaches an
// instance: the caller gets ErrLeased and the member is discarded by the pool, not
// handed to a sandbox that already has one.
//
// It is separate from Commit because adoption can fail between the two, and a lease
// must not be recorded until the instance is really the sandbox's. Reserve holds the
// keys against another claim in that window; Release gives them back when adoption
// fails.
func (l *Ledger) Reserve(m Member, req ClaimRequest) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	sandbox := req.SandboxID
	if existing, ok := l.bySandbox[sandbox]; ok {
		return fmt.Errorf("%w: sandbox %q already holds instance %q", ErrLeased, sandbox, existing.Member.InstanceID)
	}
	if holder, ok := l.byInstance[m.InstanceID]; ok {
		return fmt.Errorf("%w: instance %q is already leased to sandbox %q", ErrLeased, m.InstanceID, holder)
	}

	// Record it now; the member is replaced by the adopted one at Commit. Recording the
	// member's instance ID is enough to hold both keys against a racing claim.
	l.bySandbox[sandbox] = Lease{Member: m, Request: req}
	if m.InstanceID != "" {
		l.byInstance[m.InstanceID] = sandbox
	}
	return nil
}

// Commit replaces a reserved lease with the adopted one, so Lookup reports the instance
// the adopter actually handed over. A sandbox with no reservation is refused, because a
// commit for a lease that was never reserved is a caller that skipped the protocol.
func (l *Ledger) Commit(sandbox string, lease Lease) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if _, ok := l.bySandbox[sandbox]; !ok {
		return fmt.Errorf("%w: sandbox %q has no reservation to commit", ErrLeased, sandbox)
	}
	l.bySandbox[sandbox] = lease
	if lease.Member.InstanceID != "" {
		l.byInstance[lease.Member.InstanceID] = sandbox
	}
	return nil
}

// Release frees a sandbox's lease and the instance it held. Releasing a sandbox with no
// lease does nothing: a release is idempotent, because it is the cleanup path and a
// double cleanup must not be an error a caller has to handle.
func (l *Ledger) Release(sandbox string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	lease, ok := l.bySandbox[sandbox]
	if !ok {
		return
	}
	delete(l.bySandbox, sandbox)
	if lease.Member.InstanceID != "" && l.byInstance[lease.Member.InstanceID] == sandbox {
		delete(l.byInstance, lease.Member.InstanceID)
	}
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
