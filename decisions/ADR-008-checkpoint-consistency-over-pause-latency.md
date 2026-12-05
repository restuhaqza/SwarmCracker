# ADR-008: Checkpoint consistency is the MVP gate, not pause latency

- **Date:** 2026-12-05
- **Status:** ✅ Accepted
- **Tracking:** [#124](https://github.com/restuhaqza/SwarmCracker/issues/124) (M2 — jailed restore + per-instance reflinked images), [#121](https://github.com/restuhaqza/SwarmCracker/issues/121) (Agent Sandbox epic), [#128](https://github.com/restuhaqza/SwarmCracker/issues/128) (M6 — warm pool, pause/resume)

## Context

M2's "Done when" list carried this line:

> Pause time does not include a full disk copy (target: pause ≤ 1.5 s for 2 GiB RAM)

Two different requirements were fused into one checkbox:

1. **A correctness property** — the disk in a snapshot must describe the same
   instant as the memory image. The disk is therefore copied **inside** the
   pause window, after `PUT /snapshot/create` and before the resume, so a
   restore cannot flush page-cache data from the older memory image over newer
   disk state. `TestCreateSnapshotCopiesTheDiskWhileTheVMIsPaused` pins exactly
   this ordering (pause → snapshot → disk copy → resume) and that the copy runs
   while the VM is paused.
2. **A latency target** — pause ≤ 1.5 s for 2 GiB of RAM.

As written the line could only be ticked by *removing* the copy from the pause
window, which is the change that makes a snapshot inconsistent. The two halves
pulled in opposite directions, and the milestone stayed open on a number while
the property it actually needed was already implemented and tested.

Nor is the latency number measurable in the environment the project has. No run
has recorded pause duration against a 2 GiB memory image at all, and the hosts
available are **shared lab hosts** that also run `swarmd` and other work. #121's
acceptance criteria already refuse to judge a timing target on such a host for
cold start — "a shared host is not reference hardware, and reading it as a
threshold would measure the neighbouring workload" — and the same reasoning
applies here: pause duration is dominated by disk copy cost, which depends on
the filesystem, the disk size and the host's I/O contention, none of which a
shared host holds fixed.

What the codebase *does* already record is the fact that makes a pause duration
attributable: `SnapshotInfo.DiskCopy` (and `SandboxRecord.DiskCopy`) reports how
the disk copy was made — `reflink` (FICLONE, shares the source's blocks, so no
file data is written), `sparse` (data extents only, holes kept) or `full` (every
byte). On a filesystem with reflink the same 2 GiB checkpoint writes no file
data; on one without, it writes 2 GiB inside the pause. The mode is read back
from the copy itself rather than inferred, so an operator with a slow checkpoint
can tell storage from product before blaming a latency budget.

## Decision

**Checkpoint consistency is the MVP gate. Pause latency is a target, measured on
reference hardware, that does not block the milestone.**

### The gate

`CreateSnapshot` pauses the VM, writes the Firecracker snapshot, copies the disk
while the VM is still paused, then resumes. A snapshot that copies the disk
outside the pause window, or that lets a resume happen before the copy finishes,
fails M2. This is the existing behaviour, and
`TestCreateSnapshotCopiesTheDiskWhileTheVMIsPaused` is its regression test: it
asserts the copy observes a paused VM and that the event order is pause →
snapshot → copy → resume. M2's "Done when" item names this test so the criterion
is checkable by running it, not by reading intent.

### The target, and what triggers it

The 1.5 s pause figure for a 2 GiB memory image **stays written down** as a
target, with the conditions under which it is measured and the reason it matters:

- **Where:** on **reference hardware** — a dedicated KVM host with a fixed
  filesystem and disk size, not the shared lab host. #121's cold-start target uses
  the same rule (measured on reference hardware) and its lab readings are reported
  as evidence, not as a verdict.
- **What:** wall-clock time between the pause request and the resume, for a
  checkpoint of a 2 GiB-memory guest, **with the copy mode recorded** in the same
  run (`disk_copy`: `reflink`, `sparse` or `full`). A pause figure without its
  copy mode is not attributable and is not a reading of the product.
- **Why it matters, and to whom:** the pause window is what an idle sandbox pays to be
  checkpointed, and what drain pays to checkpoint the remainder. M6 (#128) is the
  milestone that turns checkpointing into a product feature — a `paused` pool tier
  claimed at 200–500 ms, with `Done when` targets of warm create p95 ≤ 500 ms and
  resume p95 ≤ 700 ms — and that is when a slow pause becomes a user-visible cost
  rather than an internal detail. Until M6 implements pause/resume under load, the
  1.5 s number has no consumer deciding against it.

**Trigger:** the target is measured and enforced when **M6 (#128) implements the
paused pool tier (SBX-060/SBX-061/SBX-062)**, because that is the first caller
whose latency promise depends on the pause window and the first point at which a
dedicated reference host is required to run the pool at all. At that point the
measurement is a deliverable of M6, reported with its copy mode, and a figure over
the target is a finding to act on there — not a reason M2 was never done.

### What this does not do

- It does **not** remove the disk copy from the pause window. That copy is the
  consistency guarantee and stays exactly where it is.
- It does **not** weaken any other gate: the jailed-restore, per-instance-disk and
  cross-node restore criteria in #124 are unchanged, and this ADR does not close
  #124 or any other issue.
- It does **not** publish a number nobody measured. No run has recorded pause
  duration against a 2 GiB memory image, so there is no reading to quote here; the
  target is a target, and the ADR says so.

## Consequences

### Positive

- M2 can be closed on a property that is implemented and tested, instead of on a
  number that can only be met by breaking it.
- The latency target keeps its teeth: it is attached to M6, the milestone whose
  product claim depends on it, with an explicit host class and a mandatory copy
  mode in the report.
- `DiskCopy` already makes a slow checkpoint diagnosable: `reflink` vs `full` says
  whether the pause is storage's fault, which is the first question any latency
  investigation asks.

### Negative

- A slow checkpoint on a non-reflink filesystem is now a documented M6 problem
  rather than an M2 blocker, so a deployment that wants fast checkpoints on such a
  filesystem will not find out from an M2 gate. It finds out from `disk_copy: full`
  and M6's measurement.
- Until M6 lands, there is no enforced pause budget anywhere, so a regression that
  made the in-pause copy far slower (without changing its ordering) would not fail
  a gate. The ordering test still catches the correctness regression.

## Alternatives considered

1. **Keep the checkbox as written and tick it anyway.** Rejected: the criterion
   says the pause must not include a full disk copy, and it does. Ticking it would
   be a false claim, and the gate would then mean nothing.
2. **Move the disk copy outside the pause window to meet 1.5 s.** Rejected: that
   is precisely the inconsistency `TestCreateSnapshotCopiesTheDiskWhileTheVMIsPaused`
   exists to prevent — memory at T, disk at T+copy, and a restore that can replay
   older page-cache data over newer disk state.
3. **Split the checkbox into two criteria and leave both in M2.** Closer, but it
   still leaves M2 open on an unmeasurable number in an environment without
   reference hardware. The split is kept, but only the consistency half gates M2;
   the latency half moves to M6, where it has an owner and a trigger.
4. **Drop the 1.5 s target entirely.** Rejected: it is a real requirement for a
   paused pool, and deleting it would lose the only written statement of what
   "fast enough to pause" means. It is recorded and deferred, not discarded.

## References

- [#124](https://github.com/restuhaqza/SwarmCracker/issues/124) — the milestone
  whose "Done when" item this ADR restates.
- [#121](https://github.com/restuhaqza/SwarmCracker/issues/121) — epic; its
  cold-start target already uses the "measured on reference hardware" rule this
  ADR applies to pause.
- [#128](https://github.com/restuhaqza/SwarmCracker/issues/128) — M6; owns the
  paused pool tier and therefore the pause measurement.
- `pkg/snapshot/snapshot.go` — `CreateSnapshot`, `copySnapshotDisk`,
  `SnapshotInfo.DiskCopy`.
- `pkg/snapshot/snapshot_pause_test.go` —
  `TestCreateSnapshotCopiesTheDiskWhileTheVMIsPaused`,
  `TestSnapshotRecordsTheCopyModesTheCopierReported`.
- `pkg/snapshot/copyfile.go` — `CopyMode`, `CopyReflink`, `CopySparse`, `CopyFull`.
