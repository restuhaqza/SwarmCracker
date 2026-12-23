package sandbox

import (
	"context"
	"errors"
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
// jailer cgroup all carry the pool slot's ID, which is Member.InstanceID. A lease does
// NOT move any of them: the namespace stays sbx-<instance>, the disk stays
// <instance>.ext4, the cgroup stays <instance>. That is the weak form of the rekey on
// purpose. The alternative — relocating a running VM's namespace, disk, chroot and
// cgroup — is a different and much larger change, and nothing in this slice needs it.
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
//   - The network policy is attached to the member's existing namespace, named by the
//     instance ID the VM was booted with; the adopter never derives a namespace from
//     the sandbox ID.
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

// adoptTarget is what Adopt has validated before anything is mutated: the two
// identities, the resolved template kernel, the pool instance and its size/disk.
type adoptTarget struct {
	sandboxID  string
	instanceID string
	tier       pool.Tier
	tmpl       template
	inst       vminstance.Instance
	size       sandboxSize
	diskPath   string
	maxTTL     time.Duration
}

// Adopt takes ownership of a member for the sandbox the request names.
//
// Everything that can refuse is checked before anything is mutated: the sandbox ID and
// record, the instance and its ownership, the identity collisions with existing
// sandboxes, the template the member was built from and the node's admission (owner,
// memory, disk and lifetime). Only then is a paused VM resumed, the instance re-owned,
// the caller's policy applied and the record written.
//
// A failure after resume or mutation rolls those changes back: the policy returns to
// the member's empty one, the instance record returns to the pool, and a resumed VM is
// paused again. The member is then the pool's to discard rather than a half-rekeyed
// instance nobody owns.
func (a *WarmPoolAdopter) Adopt(ctx context.Context, member pool.Member, req pool.ClaimRequest) (pool.Member, error) {
	m := a.m

	// Serialize with create/remove/fork, which allocate IDs and write the same records.
	m.slots <- struct{}{}
	defer func() { <-m.slots }()

	target, err := a.validateAdopt(ctx, member, req)
	if err != nil {
		return pool.Member{}, err
	}
	releaseHold, err := m.admitAdopt(&target, req.Owner)
	if err != nil {
		return pool.Member{}, err
	}

	resumed, err := a.resumeForAdopt(ctx, target, releaseHold)
	if err != nil {
		return pool.Member{}, err
	}

	// 1. The instance is this sandbox's now. ID stays the slot's: the VM is running under
	// it and nothing in this slice renames it.
	original := target.inst
	inst, err := a.reownInstance(ctx, target, req, resumed, releaseHold)
	if err != nil {
		return pool.Member{}, err
	}

	// 2. The caller's egress policy goes onto the namespace the member already has, named
	// by the instance ID the VM was booted with.
	networkApplied := len(req.Allow) > 0 && m.cfg.Network != nil
	if err := m.applyLeaseNetwork(ctx, target.sandboxID, member, req.Allow); err != nil {
		return pool.Member{}, a.rollback(ctx, target.sandboxID, member, original, networkApplied, resumed, releaseHold, err)
	}

	// 3. The sandbox record, under the caller's ID, carrying both identities: the ID a
	// reader uses, and the instance ID a teardown needs.
	rec, err := m.leaseRecord(ctx, target.sandboxID, req, member, inst, target.tmpl.kernel, target.maxTTL)
	if err != nil {
		return pool.Member{}, a.rollback(ctx, target.sandboxID, member, original, networkApplied, resumed, releaseHold, err)
	}
	releaseHold()

	m.publish(RecordChange(ChangeCreated, rec, m.now()))

	member.ID = target.sandboxID
	member.InstanceID = inst.ID
	member.NetNS = rec.NetNS
	member.Disk = rec.Disk
	return member, nil
}

// validateAdopt performs every check that can refuse the lease before anything exists to
// roll back: the sandbox ID and record, the pool instance and its ownership, identity
// collisions, the member's template and size.
func (a *WarmPoolAdopter) validateAdopt(ctx context.Context, member pool.Member, req pool.ClaimRequest) (adoptTarget, error) {
	m := a.m
	sandboxID := strings.TrimSpace(req.SandboxID)
	if sandboxID == "" {
		return adoptTarget{}, fmt.Errorf("%w: a lease needs the sandbox it is for", ErrInvalid)
	}
	if err := checkID(sandboxID); err != nil {
		return adoptTarget{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if m.cfg.Instances == nil {
		return adoptTarget{}, fmt.Errorf("%w: this node keeps no instance registry to adopt into", ErrNotImplemented)
	}
	instanceID := strings.TrimSpace(member.InstanceID)
	if instanceID == "" {
		return adoptTarget{}, fmt.Errorf("%w: member %q has no instance ID", ErrInvalid, member.ID)
	}

	// Validation: the template the member was built from, and the kernel a checkpoint
	// of this sandbox will carry.
	tmpl, err := m.resolveTemplate(ctx, member.Key.Template)
	if err != nil {
		return adoptTarget{}, fmt.Errorf("sandbox %s: resolve its template %q: %w", sandboxID, member.Key.Template, err)
	}
	if _, found, err := m.cfg.Store.Get(sandboxID); err != nil {
		return adoptTarget{}, fmt.Errorf("sandbox %s: read its record: %w", sandboxID, err)
	} else if found {
		return adoptTarget{}, fmt.Errorf("%w: %s", ErrExists, sandboxID)
	}

	inst, err := a.validatePoolInstance(sandboxID, instanceID, member)
	if err != nil {
		return adoptTarget{}, err
	}

	size := sandboxSize{vcpus: member.Key.VCPUs, memoryMB: member.Key.MemoryMB}
	if size.vcpus <= 0 || size.memoryMB <= 0 {
		return adoptTarget{}, fmt.Errorf("%w: member %q names an invalid size (%d vCPU, %d MiB)", ErrInvalid, member.ID, size.vcpus, size.memoryMB)
	}
	diskPath := inst.Disk
	if diskPath == "" {
		diskPath = member.Disk
	}
	return adoptTarget{
		sandboxID:  sandboxID,
		instanceID: instanceID,
		tier:       member.Tier,
		tmpl:       tmpl,
		inst:       inst,
		size:       size,
		diskPath:   diskPath,
	}, nil
}

// validatePoolInstance checks the registry record is a warm pool member this sandbox may
// take over, and that no existing sandbox already owns its instance, namespace or disk.
func (a *WarmPoolAdopter) validatePoolInstance(sandboxID, instanceID string, member pool.Member) (vminstance.Instance, error) {
	m := a.m
	inst, found, err := m.cfg.Instances.Peek(instanceID)
	if err != nil {
		return vminstance.Instance{}, fmt.Errorf("sandbox %s: read its pool instance %s: %w", sandboxID, instanceID, err)
	}
	if !found {
		return vminstance.Instance{}, fmt.Errorf("sandbox %s: the pool's instance %s is not in this node's registry", sandboxID, instanceID)
	}
	if inst.ID != "" && inst.ID != instanceID {
		return vminstance.Instance{}, fmt.Errorf("%w: instance %s carries registry ID %q", ErrInvalid, instanceID, inst.ID)
	}
	if inst.Kind != vminstance.KindPool {
		return vminstance.Instance{}, fmt.Errorf("%w: instance %s is a %s instance, not a warm pool member", ErrInvalid, instanceID, inst.Kind)
	}
	if err := m.checkLeaseCollisions(sandboxID, member, inst); err != nil {
		return vminstance.Instance{}, err
	}
	return inst, nil
}

// admitAdopt takes the lease admission and the paused-memory hold in one step under the
// admission lock, so no concurrent create measures the node in between.
func (m *Manager) admitAdopt(target *adoptTarget, owner string) (func(), error) {
	m.admitMu.Lock()
	defer m.admitMu.Unlock()
	if err := m.admitLease(target.sandboxID, target.size, diskBytes(target.diskPath), owner); err != nil {
		return nil, err
	}
	maxTTL, err := m.admitLifetime(0)
	if err != nil {
		return nil, err
	}
	target.maxTTL = maxTTL
	if target.tier == pool.TierPaused {
		return m.holdLeaseMemory(int64(target.size.memoryMB)), nil
	}
	return func() {}, nil
}

// resumeForAdopt wakes a paused member before its record says ready; the hold is
// released if the resume fails because the member is still the pool's.
func (a *WarmPoolAdopter) resumeForAdopt(ctx context.Context, target adoptTarget, releaseHold func()) (bool, error) {
	if target.tier != pool.TierPaused {
		return false, nil
	}
	if err := a.resume(ctx, target.inst); err != nil {
		releaseHold()
		return false, fmt.Errorf("sandbox %s: resume its paused pool member: %w", target.sandboxID, err)
	}
	return true, nil
}

// reownInstance moves the registry record from the pool to this sandbox, restoring the
// pool state and pausing the VM again if the write fails.
func (a *WarmPoolAdopter) reownInstance(
	ctx context.Context, target adoptTarget, req pool.ClaimRequest, resumed bool, releaseHold func(),
) (vminstance.Instance, error) {
	m := a.m
	inst := target.inst
	inst.Kind = vminstance.KindSandbox
	inst.OwnerID = strings.TrimSpace(req.Owner)
	if err := m.cfg.Instances.Put(inst); err != nil {
		problems := []error{fmt.Errorf("sandbox %s: record the instance as this sandbox's: %w", target.sandboxID, err)}
		if resumed {
			if perr := a.pause(context.WithoutCancel(ctx), target.inst); perr != nil {
				problems = append(problems, fmt.Errorf("sandbox %s: pause the resumed pool member again: %w", target.sandboxID, perr))
			}
		}
		releaseHold()
		return vminstance.Instance{}, errors.Join(problems...)
	}
	return inst, nil
}

// rollback restores what Adopt changed before it failed: the member's empty network
// policy, the instance back to the pool, and a resumed VM back to paused. The original
// error is kept first and every cleanup failure is joined so none is swallowed.
func (a *WarmPoolAdopter) rollback(
	ctx context.Context, sandboxID string, member pool.Member, original vminstance.Instance,
	networkApplied, resumed bool, releaseHold func(), cause error,
) error {
	m := a.m
	cleanupCtx := context.WithoutCancel(ctx)
	problems := []error{cause}

	if networkApplied && m.cfg.Network != nil && strings.TrimSpace(member.InstanceID) != "" {
		if _, err := m.cfg.Network.Attach(cleanupCtx, member.InstanceID, nil); err != nil {
			problems = append(problems, fmt.Errorf("sandbox %s: restore the pool member's empty network policy: %w", sandboxID, err))
		}
	}
	if err := m.cfg.Instances.Put(original); err != nil {
		problems = append(problems, fmt.Errorf("sandbox %s: restore the pool instance %s: %w", sandboxID, original.ID, err))
	}
	if resumed {
		if err := a.pause(cleanupCtx, original); err != nil {
			problems = append(problems, fmt.Errorf("sandbox %s: pause the restored pool member again: %w", sandboxID, err))
		}
	}
	releaseHold()
	return errors.Join(problems...)
}

// checkLeaseCollisions refuses a lease whose member and sandbox identity would collide
// with a sandbox record that already exists: the same VM instance, the same namespace or
// the same disk. Two sandboxes sharing any of them would be one sandbox with two owners.
func (m *Manager) checkLeaseCollisions(sandboxID string, member pool.Member, inst vminstance.Instance) error {
	records, _, err := m.cfg.Store.List()
	if err != nil {
		return fmt.Errorf("sandbox %s: read the sandboxes this node already has: %w", sandboxID, err)
	}
	netns := inst.NetNS
	if netns == "" {
		netns = member.NetNS
	}
	disk := inst.Disk
	if disk == "" {
		disk = member.Disk
	}
	for _, rec := range records {
		if rec.ID == sandboxID {
			return fmt.Errorf("%w: %s", ErrExists, sandboxID)
		}
		if rec.InstanceID() == inst.ID {
			return fmt.Errorf("%w: instance %s already belongs to sandbox %s", ErrExists, inst.ID, rec.ID)
		}
		if netns != "" && rec.NetNS == netns {
			return fmt.Errorf("%w: network namespace %s is already used by sandbox %s", ErrExists, netns, rec.ID)
		}
		if disk != "" && rec.Disk == disk {
			return fmt.Errorf("%w: disk %s is already used by sandbox %s", ErrExists, disk, rec.ID)
		}
	}
	return nil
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

// pause is resume's inverse, used when a resumed member's adoption fails and the member
// goes back to the pool in the tier it came from.
func (a *WarmPoolAdopter) pause(ctx context.Context, inst vminstance.Instance) error {
	if a.m.cfg.Snapshots == nil {
		return fmt.Errorf("%w: this node cannot pause a pool member again: it has no snapshot manager", ErrNotImplemented)
	}
	if inst.APISocket == "" {
		return fmt.Errorf("%w: the instance names no API socket to pause", ErrInvalid)
	}
	return a.m.cfg.Snapshots.Pause(ctx, inst.APISocket)
}

// applyLeaseNetwork installs the caller's allowlist in the member's existing namespace.
//
// It re-attaches rather than patches, because the pool's namespace was built for the
// member's own (empty) policy and the caller's may differ; Attach is idempotent for a
// namespace that already exists in this build, which is what makes that safe. The
// namespace is named by the instance ID the VM was booted with — the same identity the
// teardown detaches — and the caller's sandbox ID is passed only as the name a refusal
// is reported under.
func (m *Manager) applyLeaseNetwork(ctx context.Context, sandboxID string, member pool.Member, allow []string) error {
	if m.cfg.Network == nil {
		return nil
	}
	if len(allow) == 0 {
		// No allowlist is the common case and the pool already attached the member with
		// none: re-attaching would only repeat the same table.
		return nil
	}
	namespaceID := strings.TrimSpace(member.InstanceID)
	if namespaceID == "" {
		return fmt.Errorf("%w: member %q has no instance ID to name its namespace", ErrInvalid, member.ID)
	}
	if _, err := m.cfg.Network.Attach(ctx, namespaceID, allow); err != nil {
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
func (m *Manager) leaseRecord(
	ctx context.Context, sandboxID string, req pool.ClaimRequest, member pool.Member,
	inst vminstance.Instance, kernel string, maxTTL time.Duration,
) (Record, error) {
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
		Kernel:         kernel,
		PoolInstanceID: inst.ID,
	}
	if err := m.cfg.Store.Put(rec); err != nil {
		return Record{}, fmt.Errorf("sandbox %s: record it ready: %w", sandboxID, err)
	}
	return rec, nil
}

// Revert rolls back an adoption that succeeded but whose lease could not be committed:
// the sandbox record is removed, the caller's network policy is replaced by the member's
// empty one, the instance goes back to the pool and a resumed VM is paused again. It is
// the pool.Reverter hook, so a failed commit does not leave a ready record pointing at a
// VM the pool is about to discard.
func (a *WarmPoolAdopter) Revert(ctx context.Context, member pool.Member, req pool.ClaimRequest) error {
	m := a.m

	// Serialize with create/remove/fork, which allocate IDs and write the same records.
	// The rollback checks the record identity below, so a newer sandbox that reused the
	// same ID is left alone.
	m.slots <- struct{}{}
	defer func() { <-m.slots }()

	sandboxID := strings.TrimSpace(req.SandboxID)
	var problems []error
	instanceID := strings.TrimSpace(member.InstanceID)

	if err := a.clearAdoptedRecord(sandboxID, instanceID); err != nil {
		problems = append(problems, err)
	}
	if m.cfg.Network != nil && instanceID != "" && len(req.Allow) > 0 {
		if _, err := m.cfg.Network.Attach(ctx, instanceID, nil); err != nil {
			problems = append(problems, fmt.Errorf("sandbox %s: restore the pool member's empty network policy: %w", sandboxID, err))
		}
	}
	if m.cfg.Instances != nil && instanceID != "" {
		inst, found, err := m.cfg.Instances.Peek(instanceID)
		switch {
		case err != nil:
			problems = append(problems, fmt.Errorf("sandbox %s: read its instance while rolling back: %w", sandboxID, err))
		case found:
			inst.Kind = vminstance.KindPool
			inst.OwnerID = ""
			if err := m.cfg.Instances.Put(inst); err != nil {
				problems = append(problems, fmt.Errorf("sandbox %s: return its instance to the pool: %w", sandboxID, err))
			}
			if member.Tier == pool.TierPaused && m.cfg.Snapshots != nil && inst.APISocket != "" {
				if err := m.cfg.Snapshots.Pause(ctx, inst.APISocket); err != nil {
					problems = append(problems, fmt.Errorf("sandbox %s: pause the pool member after a failed commit: %w", sandboxID, err))
				}
			}
		}
	}
	return errors.Join(problems...)
}

// clearAdoptedRecord deletes the sandbox record a failed lease wrote, but only when it
// still belongs to the pool instance this rollback is about. A newer sandbox that reused
// the same ID has its own record and is left alone.
func (a *WarmPoolAdopter) clearAdoptedRecord(sandboxID, instanceID string) error {
	if sandboxID == "" || a.m.cfg.Store == nil {
		return nil
	}
	rec, found, err := a.m.cfg.Store.Get(sandboxID)
	if err != nil {
		return fmt.Errorf("sandbox %s: read its record while rolling back: %w", sandboxID, err)
	}
	if !found || instanceID == "" || rec.PoolInstanceID != instanceID {
		return nil
	}
	if err := a.m.cfg.Store.Delete(sandboxID); err != nil {
		return fmt.Errorf("sandbox %s: delete its record while rolling back: %w", sandboxID, err)
	}
	return nil
}

// leaseTTL is the idle TTL a leased sandbox gets: the node's default for a create that
// names none, so the reaper treats a leased sandbox exactly as it treats a created one.
func (m *Manager) leaseTTL() time.Duration { return m.cfg.DefaultTTL }
