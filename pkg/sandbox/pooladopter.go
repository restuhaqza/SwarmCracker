package sandbox

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/restuhaqza/swarmcracker/pkg/agent"
	"github.com/restuhaqza/swarmcracker/pkg/sandbox/pool"
	"github.com/restuhaqza/swarmcracker/pkg/vminstance"
)

// The Adopter: how a warm pool member becomes one caller's sandbox (SBX-061's seam,
// given its real implementation in SBX-062).
//
// # What a lease does, and what it deliberately does not
//
// A member is booted before anyone owns it, so its VM, its namespace, its disk and its
// jailer cgroup all carry the pool slot's ID. A lease does NOT move any of them: the
// namespace stays sbx-<slot>, the disk stays <slot>.ext4, the cgroup stays <slot>. That
// is the weak form of the rekey on purpose. The alternative — relocating a running
// VM's namespace, disk, chroot and cgroup — is a different and much larger change, and
// nothing in this slice needs it.
//
// What a lease does change is *ownership*: the instance's registry record changes kind
// from a pool member to a sandbox's, its sandbox record is written under the caller's ID,
// and the caller's egress policy is applied to the namespace that already exists. So a
// reader resolves the sandbox by its own ID, and the instance by the ID it was booted
// with; Record.PoolInstanceID is what bridges the two.
//
// # What a reader must know about that gap
//
// Until the rename exists, a leased sandbox has two identities, and code that assumes
// they are the same is wrong in a specific way:
//
//   - Teardown is keyed by sandbox ID. Record.InstanceID() is what it uses to find the
//     process and its sockets, so a lease is torn down correctly only because the record
//     carries PoolInstanceID. Code that looked up the instance by rec.ID would find
//     nothing and leak a running VMM.
//   - The network policy reserves a /30 per sandbox ID, while the member's namespace
//     already holds the slot's /30. A leased sandbox therefore keeps the address it was
//     booted with, and the address table does not know it is in use under a different
//     name. Releasing the lease before the sandbox is removed would let the pool hand the
//     same /30 to another member.
//   - A fork or a checkpoint of a leased sandbox records the slot's paths, because that
//     is where the VM really lives.
//
// Each of those is the same root cause and each disappears with the rename. They are
// stated here rather than worked around, because a workaround now would be code to undo.
//
// # Paused members
//
// A paused member's VM is not running, so adopting one resumes it before the sandbox is
// recorded ready: a ready sandbox is one whose guest answers, and a paused guest does
// not. That is the only place this type calls into the VM's run state, and it uses the
// Snapshotter seam SBX-062's first commit exported.

// WarmPoolAdopter turns a claimed pool member into a sandbox on this node. It is the
// production Adopter; a test supplies the fakes through the same interface.
type WarmPoolAdopter struct {
	m *Manager
}

// AdoptWarmPool returns the Adopter for a manager. The manager's own settings decide what
// the sandbox record looks like, so the adopter needs nothing else.
func (m *Manager) AdoptWarmPool() *WarmPoolAdopter { return &WarmPoolAdopter{m: m} }

// Adopt takes ownership of a member for the sandbox the request names.
//
// The order matters and is the same order a create follows: the instance record is
// re-owned first, then the sandbox record is written, then the guest is made reachable.
// A failure anywhere after the instance record is re-owned leaves the caller with an error
// and the pool with a member it will discard — which is why the pool discards a lease it
// could not adopt rather than returning it: the instance may already be half this
// sandbox's.
func (a *WarmPoolAdopter) Adopt(ctx context.Context, member pool.Member, req pool.ClaimRequest) (pool.Member, error) {
	m := a.m
	sandboxID := strings.TrimSpace(req.SandboxID)
	if sandboxID == "" {
		return pool.Member{}, fmt.Errorf("%w: a lease needs the sandbox it is for", ErrInvalid)
	}

	// The instance the pool handed over. Without it there is nothing to re-own, and a
	// lease on a VM nobody can find is worse than no lease.
	inst, found, err := m.cfg.Instances.Peek(member.InstanceID)
	if err != nil {
		return pool.Member{}, fmt.Errorf("sandbox %s: read its pool instance %s: %w", sandboxID, member.InstanceID, err)
	}
	if !found {
		return pool.Member{}, fmt.Errorf("sandbox %s: the pool's instance %s is not in this node's registry", sandboxID, member.InstanceID)
	}

	// A paused member is not running, so the guest cannot answer. Resume before the record
	// says ready, or "ready" would mean "the VM exists" — the exact substitution the
	// sandbox state machine refuses to make.
	if member.Tier == pool.TierPaused {
		if err := a.resume(ctx, inst); err != nil {
			return pool.Member{}, fmt.Errorf("sandbox %s: resume its paused pool member: %w", sandboxID, err)
		}
	}

	// 1. The instance is this sandbox's now. ID stays the slot's: the VM is running under
	// it and nothing in this slice renames it.
	inst.Kind = vminstance.KindSandbox
	inst.OwnerID = strings.TrimSpace(req.Owner)
	if err := m.cfg.Instances.Put(inst); err != nil {
		return pool.Member{}, fmt.Errorf("sandbox %s: record the instance as this sandbox's: %w", sandboxID, err)
	}

	// 2. The caller's egress policy goes onto the namespace the member already has. The
	// namespace name is the slot's, which is why this takes the path the pool reported
	// rather than deriving one from the sandbox ID.
	if err := m.applyLeaseNetwork(ctx, sandboxID, member, req.Allow); err != nil {
		return pool.Member{}, err
	}

	// 3. The sandbox record, under the caller's ID, carrying both identities: the ID a
	// reader uses, and the instance ID a teardown needs.
	rec, err := m.leaseRecord(ctx, sandboxID, req, member, inst)
	if err != nil {
		return pool.Member{}, err
	}

	m.publish(RecordChange(ChangeCreated, rec, m.now()))

	member.ID = sandboxID
	member.InstanceID = inst.ID
	member.NetNS = rec.NetNS
	member.Disk = rec.Disk
	return member, nil
}

// resume wakes a paused member's VM through the Snapshotter seam. A node with no
// Snapshotter cannot resume a paused member, which is a refusal rather than a silent
// "pretend it is running".
func (a *WarmPoolAdopter) resume(ctx context.Context, inst vminstance.Instance) error {
	if a.m.cfg.Snapshots == nil {
		return fmt.Errorf("%w: this node cannot resume a paused pool member: it has no snapshot manager", ErrNotImplemented)
	}
	if inst.APISocket == "" {
		return fmt.Errorf("%w: the paused instance names no API socket to resume", ErrInvalid)
	}
	return a.m.cfg.Snapshots.Resume(ctx, inst.APISocket)
}

// applyLeaseNetwork installs the caller's allowlist in the member's existing namespace.
//
// It re-attaches rather than patches, because the pool's namespace was built for the
// member's own (empty) policy and the caller's may differ; Attach is idempotent for a
// namespace that already exists in this build, which is what makes that safe. The
// namespace is named by the member's slot ID, so the caller's sandbox ID is passed only
// as the name a refusal is reported under.
func (m *Manager) applyLeaseNetwork(ctx context.Context, sandboxID string, member pool.Member, allow []string) error {
	if m.cfg.Network == nil {
		return nil
	}
	if len(allow) == 0 {
		// No allowlist is the common case and the pool already attached the member with
		// none: re-attaching would only repeat the same table.
		return nil
	}
	if _, err := m.cfg.Network.Attach(ctx, member.ID, allow); err != nil {
		return fmt.Errorf("sandbox %s: apply its egress policy to pool namespace %s: %w", sandboxID, member.NetNS, err)
	}
	return nil
}

// leaseRecord builds and stores the sandbox record for a leased member.
//
// It is a create whose expensive half already happened: the template is the member's key,
// the size is the member's size, and the paths are the ones the member was booted with.
// The token file is the one the launcher published for that instance, because the guest's
// credential is the member's, not a fresh one.
func (m *Manager) leaseRecord(ctx context.Context, sandboxID string, req pool.ClaimRequest, member pool.Member, inst vminstance.Instance) (Record, error) {
	if _, found, err := m.cfg.Store.Get(sandboxID); err != nil {
		return Record{}, fmt.Errorf("sandbox %s: read its record: %w", sandboxID, err)
	} else if found {
		return Record{}, fmt.Errorf("%w: %s", ErrExists, sandboxID)
	}

	maxTTL, err := m.admitLifetime(0)
	if err != nil {
		return Record{}, err
	}

	now := m.now().UTC()
	rec := Record{
		ID:       sandboxID,
		State:    StateReady,
		Template: member.Key.Template,
		Owner:    strings.TrimSpace(req.Owner),

		Created:    now,
		Updated:    now,
		LastActive: now,
		ReadyAt:    now,
		// A leased sandbox starts with the node's idle TTL, exactly as a created one
		// does: the reaper treats them the same.
		IdleTTLSeconds: int64(m.leaseTTL() / time.Second),
		MaxTTLSeconds:  int64(maxTTL / time.Second),

		Egress: append([]string(nil), req.Allow...),

		NetNS:          inst.NetNS,
		Disk:           inst.Disk,
		JailRoot:       member.JailRoot,
		VsockPath:      inst.VsockPath,
		AgentTokenFile: agent.TokenFilePath(inst.VsockPath),
		GuestIP:        inst.GuestIP,
		MAC:            inst.MAC,
		TAP:            inst.TAP,

		VCPUs:          member.Key.VCPUs,
		MemoryMB:       member.Key.MemoryMB,
		PoolInstanceID: inst.ID,
	}
	if err := m.cfg.Store.Put(rec); err != nil {
		return Record{}, fmt.Errorf("sandbox %s: record it ready: %w", sandboxID, err)
	}
	return rec, nil
}

// leaseTTL is the idle TTL a leased sandbox gets: the node's default for a create that
// names none, so the reaper treats a leased sandbox exactly as it treats a created one.
func (m *Manager) leaseTTL() time.Duration { return m.cfg.DefaultTTL }
