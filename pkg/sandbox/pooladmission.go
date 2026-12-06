package sandbox

import (
	"context"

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

// Reserve asks the node whether the pool may build one member of this key and tier. It
// returns no release function: the pool's own count is what carries the memory from the
// moment the member is admitted, so there is nothing for admission to hold and hand back.
// The second return is always nil, which the pool reads as "the pool counts it".
func (a *WarmPoolAdmission) Reserve(_ context.Context, key pool.Key, tier pool.Tier) (func(), error) {
	return nil, a.m.admitWarmFill(key, tier)
}
