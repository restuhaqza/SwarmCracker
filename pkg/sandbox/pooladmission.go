package sandbox

import (
	"context"
	"sync"

	"github.com/restuhaqza/swarmcracker/pkg/sandbox/pool"
)

// WarmPoolAdmission is how a node's admission answers the pool's questions: whether a fill
// may spend the memory it is about to, and what a create leasing a member is credited for.
//
// The adapter exists rather than the Manager implementing pool.Reserver directly because
// the two packages point opposite ways: pkg/sandbox imports pkg/sandbox/pool for the types
// the seam is made of, so the pool cannot import pkg/sandbox to name the Manager. This type
// lives on the sandbox side of that line, which is where the quota it consults lives.
type WarmPoolAdmission struct {
	m *Manager
}

// AdmitWarmPool returns the adapter for a manager, or nil when the manager has no quota to
// consult — which is never in production, but keeps a caller from having to check.
func (m *Manager) AdmitWarmPool() *WarmPoolAdmission { return &WarmPoolAdmission{m: m} }

// Reserve asks the node whether the pool may build one member of this key and tier, and
// records the memory as pending until the member's fate is settled. The check and the
// hold are taken together under the manager's admission lock, so a create or a second
// fill cannot measure the node between the answer and the commitment; HeldMemoryMB (for
// a pool that implements HoldFillMemory) or the manager's own counter counts it until
// the returned release is called on admission or failure.
func (a *WarmPoolAdmission) Reserve(_ context.Context, key pool.Key, tier pool.Tier) (func(), error) {
	a.m.admitMu.Lock()
	defer a.m.admitMu.Unlock()
	if err := a.m.admitWarmFill(key, tier); err != nil {
		return nil, err
	}
	if tier != pool.TierRunning {
		return func() {}, nil
	}
	if holder, ok := a.m.cfg.WarmPool.(fillMemoryHolder); ok {
		return holder.HoldFillMemory(key, tier), nil
	}
	amount := int64(key.MemoryMB)
	a.m.warmFillPendingMB.Add(amount)
	var once sync.Once
	return func() {
		once.Do(func() { a.m.warmFillPendingMB.Add(-amount) })
	}, nil
}

// ReleaseOnAdmit tells the pool that this Reserver's release must also be called when a
// member is admitted: the in-flight hold is tracked separately (in HeldMemoryMB via
// HoldFillMemory, or in the manager's own counter for a fake pool), so the pool's own
// member count replaces it and leaving the hold live would count the memory twice.
func (a *WarmPoolAdmission) ReleaseOnAdmit() bool { return true }
