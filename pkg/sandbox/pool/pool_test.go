package pool

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fakes the pool is tested against, and why each one records what it does.
//
// The pool's whole job is decisions about counting and handing out, so its tests hold
// it to the order as well as the outcome: a member is taken out of the pool before it
// is adopted (or two claims get one member), a member that would exceed the maximum is
// discarded rather than kept, and a claim never builds its own replacement. The fakes
// are the seams (Filler, Adopter, Discarder) the production path wires to pkg/snapshot
// and pkg/vminstance.

// fakeFiller builds members with predictable IDs and records each fill.
type fakeFiller struct {
	mu    sync.Mutex
	fills []fillCall
	// fail, when set, makes Fill return its error for a matching key/tier and counts
	// the attempt. It is how a test drives "a broken pool degrades to no pool".
	fail func(Key, Tier) error
	// block, when non-nil, holds each Fill until it is closed, so a test can observe
	// how many fills are in flight at once.
	block chan struct{}
	// concurrency, when non-nil, is told +1 when a Fill enters the gate and -1 when it
	// leaves, so a test measures real overlap rather than assuming it.
	concurrency func(delta int64)
	// delay holds each Fill for a while, so a test can make two operations that should be
	// serialized overlap if they are not.
	delay time.Duration
	// seq makes member IDs unique without a clock.
	seq atomic.Int64
	// built counts every member this filler ever produced, including ones the pool
	// discarded, so a test can tell "built and kept" from "built and thrown away".
	built atomic.Int64
}

type fillCall struct {
	key  Key
	tier Tier
}

func (f *fakeFiller) Fill(ctx context.Context, key Key, tier Tier) (Member, error) {
	f.mu.Lock()
	f.fills = append(f.fills, fillCall{key: key, tier: tier})
	fail := f.fail
	block := f.block
	concurrency := f.concurrency
	f.mu.Unlock()

	if block != nil {
		if concurrency != nil {
			concurrency(1)
			defer concurrency(-1)
		}
		select {
		case <-block:
		case <-ctx.Done():
			return Member{}, ctx.Err()
		}
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	if fail != nil {
		if err := fail(key, tier); err != nil {
			return Member{}, err
		}
	}

	n := f.seq.Add(1)
	f.built.Add(1)
	return Member{
		ID:         "warm-" + itoa(n),
		InstanceID: "inst-" + itoa(n),
		NetNS:      "netns-" + itoa(n),
		Disk:       "/disks/" + itoa(n) + ".ext4",
	}, nil
}

// calls returns the fills this filler saw, in order.
func (f *fakeFiller) calls() []fillCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fillCall(nil), f.fills...)
}

// fakeAdopter rekeys a member and records the adoption, and can be made to fail so a
// test can check that a member whose adoption failed is freed rather than kept. rekeyTo
// makes it hand back an instance ID other than the one it was given, which is how a test
// drives Commit's re-check. probe, when set, runs after Reserve has taken the member and
// before the ledger commits it — the exact window a test needs to see whether the pool is
// still counting an uncommitted reservation.
type fakeAdopter struct {
	mu       sync.Mutex
	adopted  []ClaimRequest
	failWith error
	rekeyTo  string
	probe    func()
}

func (a *fakeAdopter) Adopt(_ context.Context, m Member, req ClaimRequest) (Member, error) {
	a.mu.Lock()
	failWith, rekeyTo, probe := a.failWith, a.rekeyTo, a.probe
	a.mu.Unlock()

	if probe != nil {
		probe()
	}
	if failWith != nil {
		return Member{}, failWith
	}
	a.mu.Lock()
	a.adopted = append(a.adopted, req)
	a.mu.Unlock()
	m.ID = req.SandboxID
	m.Key = req.Key
	if rekeyTo != "" {
		m.InstanceID = rekeyTo
	}
	return m, nil
}

// fakeDiscarder records every member freed, so a test can prove nothing was leaked.
// refuseCancelled makes it behave like a real discarder that dials the instance: it fails
// on a cancelled context, which is how a test proves the pool hands it a live one.
type fakeDiscarder struct {
	mu              sync.Mutex
	freed           []Member
	failWith        error
	refuseCancelled bool
}

func (d *fakeDiscarder) Discard(ctx context.Context, m Member) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.refuseCancelled && ctx.Err() != nil {
		return errors.New("discard refused: the context was already cancelled")
	}
	if d.failWith != nil {
		return d.failWith
	}
	d.freed = append(d.freed, m)
	return nil
}

func (d *fakeDiscarder) all() []Member {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Member(nil), d.freed...)
}

// itoa is strconv.Itoa without the import in the fixture, so the fake reads cleanly.
func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// harness holds one pool and its three fakes.
type harness struct {
	pool      *Pool
	filler    *fakeFiller
	adopter   *fakeAdopter
	discarder *fakeDiscarder
}

func newHarness(t *testing.T, specs ...Spec) *harness {
	t.Helper()
	return newHarnessWith(t, nil, specs...)
}

// newHarnessWith is newHarness with the Config adjusted first, for a test that is about
// a configuration knob (the fill bound, the clock) rather than a spec.
func newHarnessWith(t *testing.T, adjust func(*Config), specs ...Spec) *harness {
	t.Helper()
	h := &harness{
		filler:    &fakeFiller{},
		adopter:   &fakeAdopter{},
		discarder: &fakeDiscarder{},
	}
	cfg := Config{
		Filler:    h.filler,
		Adopter:   h.adopter,
		Discarder: h.discarder,
		Now:       func() time.Time { return time.Unix(1_700_000_000, 0) },
	}
	if adjust != nil {
		adjust(&cfg)
	}
	p, err := New(cfg, specs...)
	require.NoError(t, err)
	h.pool = p
	return h
}

var baseKey = Key{Template: "base@1", VCPUs: 2, MemoryMB: 512}

// TestNewRefusesAnIncompletePool is the configuration contract: a pool with no way to
// build, hand off or free a member is refused when it is built, not when it is used.
func TestNewRefusesAnIncompletePool(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{"no filler", Config{Adopter: &fakeAdopter{}, Discarder: &fakeDiscarder{}}, "filler"},
		{"no adopter", Config{Filler: &fakeFiller{}, Discarder: &fakeDiscarder{}}, "adopter"},
		{"no discarder", Config{Filler: &fakeFiller{}, Adopter: &fakeAdopter{}}, "discarder"},
		{"negative fills", Config{Filler: &fakeFiller{}, Adopter: &fakeAdopter{}, Discarder: &fakeDiscarder{}, MaxFills: -1}, "negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	// And the spec's own refusals: a bad size, a negative count, the same key twice.
	specCases := []struct {
		name  string
		specs []Spec
		want  string
	}{
		{"no template", []Spec{{Key: Key{VCPUs: 1, MemoryMB: 512}, Paused: 1}}, "template"},
		{"no vcpus", []Spec{{Key: Key{Template: "base", MemoryMB: 512}, Paused: 1}}, "vCPU"},
		{"no memory", []Spec{{Key: Key{Template: "base", VCPUs: 1}, Paused: 1}}, "memory"},
		{"negative paused", []Spec{{Key: baseKey, Paused: -1}}, "paused"},
		{"negative running", []Spec{{Key: baseKey, Running: -1}}, "running"},
		{"declared twice", []Spec{{Key: baseKey, Paused: 1}, {Key: baseKey, Paused: 2}}, "twice"},
	}
	for _, tc := range specCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(Config{Filler: &fakeFiller{}, Adopter: &fakeAdopter{}, Discarder: &fakeDiscarder{}}, tc.specs...)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrInvalid)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestClaimOnAnEmptyPoolReturnsErrEmpty is the empty case, and the second half of it is
// the important half: an empty claim does not block, and it leaves a refill pending so
// the next pass fills the hole.
func TestClaimOnAnEmptyPoolReturnsErrEmpty(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	ctx := context.Background()

	lease, err := h.pool.Claim(ctx, ClaimRequest{Key: baseKey, SandboxID: "sbx-1"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmpty, "an empty pool is not a failure, it is a miss")
	assert.Empty(t, lease)
	assert.Nil(t, h.adopter.adopted, "nothing was adopted, because nothing was there")
	assert.Empty(t, h.filler.calls(), "a claim never builds its own replacement")

	// The miss left a refill pending: one signal, not one per claim.
	assert.Len(t, h.pool.wake, 1, "the empty claim asked for a refill")

	// A request for a key with no declared pool is ErrEmpty too, not a neighbour's
	// member: affinity is exact.
	other := Key{Template: "other@1", VCPUs: 2, MemoryMB: 512}
	_, err = h.pool.Claim(ctx, ClaimRequest{Key: other, SandboxID: "sbx-2"})
	assert.ErrorIs(t, err, ErrEmpty)
	assert.Contains(t, err.Error(), "no pool")
	assert.Empty(t, h.filler.calls(), "no pool means nothing is built for it")
}

// TestClaimRejectsABadRequest checks that a request the pool cannot honour is refused
// before it takes anything out of the pool.
func TestClaimRejectsABadRequest(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	require.NoError(t, fill(t, h, baseKey, TierPaused))

	_, err := h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: ""})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalid)

	_, err = h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, Tier: "tepid", SandboxID: "sbx-1"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "tepid")

	assert.Equal(t, 1, h.pool.Available(baseKey)[TierPaused], "a refused request takes no member")
	assert.Empty(t, h.adopter.adopted)
}

// TestRefillFillsToTheDeclaredCount is the refill case: the pool builds up to the
// operator's declared count, and no further.
func TestRefillFillsToTheDeclaredCount(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 2, Running: 1})
	ctx := context.Background()

	built, failed, err := h.pool.Refill(ctx)
	require.NoError(t, err)
	assert.Equal(t, 3, built)
	assert.Equal(t, 0, failed)
	assert.Equal(t, map[Tier]int{TierPaused: 2, TierRunning: 1}, h.pool.Available(baseKey))

	// The tiers filled are the ones declared; fills run concurrently, so their order is
	// not a promise, but the count per tier is.
	calls := h.filler.calls()
	require.Len(t, calls, 3)
	perTier := map[Tier]int{}
	for _, c := range calls {
		perTier[c.tier]++
		assert.Equal(t, baseKey, c.key, "every fill is for the pool's own key")
	}
	assert.Equal(t, map[Tier]int{TierPaused: 2, TierRunning: 1}, perTier)

	// A second pass with nothing missing builds nothing: refill fills holes, it does
	// not stack members on top of a full pool.
	built, failed, err = h.pool.Refill(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, built)
	assert.Equal(t, 0, failed)
	assert.Len(t, h.filler.calls(), 3, "a full pool builds no more")
}

// TestRefillNeverExceedsTheMaximum is the max case, and it is the one a naive refill
// gets wrong: a member that finished building after the pass decided it was needed
// must be discarded rather than kept, or the pool grows past what the operator asked.
func TestRefillNeverExceedsTheMaximum(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})

	// Fill the one declared slot, then try to admit a second by hand: the maximum is a
	// bound on admit, not only on what refill asks for.
	require.NoError(t, fill(t, h, baseKey, TierPaused))
	extra := Member{ID: "warm-extra", InstanceID: "inst-extra"}
	assert.False(t, h.pool.admit(baseKey, TierPaused, extra), "admit refuses past the maximum")
	assert.Equal(t, 1, h.pool.Available(baseKey)[TierPaused])

	// A refill pass against a full pool builds nothing at all.
	built, _, err := h.pool.Refill(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, built)
	assert.Len(t, h.filler.calls(), 1)
}

// TestRefillDiscardsAMemberThatFinishedAfterThePoolFilled is the race the maximum exists
// for, and the one a test of admit alone cannot see: refill decided it needed one member,
// and by the time that member finished building the pool was full. Keeping it would grow
// the pool past the operator's number; dropping it would leak the VM. It must be freed.
func TestRefillDiscardsAMemberThatFinishedAfterThePoolFilled(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	gate := make(chan struct{})
	h.filler.block = gate

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = h.pool.Refill(context.Background())
	}()

	// Wait until the pass is inside the fill, then put a member in the slot behind its
	// back so the one it builds has nowhere to go. This appends directly rather than
	// calling fill(), because fill() goes through the same gated fake filler and would
	// park on the gate the worker is already parked on.
	require.Eventually(t, func() bool { return len(h.filler.calls()) == 1 }, 2*time.Second, time.Millisecond)
	h.pool.mu.Lock()
	h.pool.pools[baseKey].paused = append(h.pool.pools[baseKey].paused, Member{
		Key: baseKey, Tier: TierPaused, ID: "took-the-slot", InstanceID: "inst-slot",
	})
	h.pool.mu.Unlock()
	close(gate)
	<-done

	assert.Equal(t, 1, h.pool.Available(baseKey)[TierPaused], "the pool never grows past its declared count")
	freed := h.discarder.all()
	require.Len(t, freed, 1, "the member that could not be kept is freed, not dropped")
	assert.NotEmpty(t, freed[0].InstanceID)
}

// TestConcurrentRefillPassesDoNotOverfill is the refillMu guarantee: two passes that both
// saw an empty pool must not each build a full set. Without the serialization both decide
// the whole pool is holes and the filler is called twice over.
func TestConcurrentRefillPassesDoNotOverfill(t *testing.T) {
	h := newHarnessWith(t, func(cfg *Config) { cfg.MaxFills = 1 }, Spec{Key: baseKey, Paused: 2})
	// Each fill is held for a moment, so a second pass that is not serialized has time to
	// read the pool while the first is still building and decide it is empty too.
	h.filler.delay = 20 * time.Millisecond

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = h.pool.Refill(context.Background())
		}()
	}
	wg.Wait()

	// Two holes exist in total. If both passes ran concurrently, each would see both holes
	// and the filler would be called four times.
	assert.Len(t, h.filler.calls(), 2, "two holes, two fills — the second pass found the pool already full")
	assert.Equal(t, 2, h.pool.Available(baseKey)[TierPaused])
}

// TestClaimTakesOneAndRefillsTheHole is the fast path: a claim takes one member, hands
// it to the adopter rekeyed to the sandbox, and leaves a refill pending for the slot.
func TestClaimTakesOneAndRefillsTheHole(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	ctx := context.Background()
	require.NoError(t, fill(t, h, baseKey, TierPaused))
	// Drain the wake the fill itself did not leave; fill() calls admit directly.
	drainWake(h.pool)

	lease, err := h.pool.Claim(ctx, ClaimRequest{Key: baseKey, SandboxID: "sbx-1", Owner: "ci"})
	require.NoError(t, err)
	assert.Equal(t, "sbx-1", lease.Member.ID, "the member is rekeyed to the sandbox")
	assert.Equal(t, TierPaused, lease.Member.Tier)
	assert.Equal(t, time.Unix(1_700_000_000, 0).UTC(), lease.At, "the lease is stamped with the node's clock")

	require.Len(t, h.adopter.adopted, 1)
	assert.Equal(t, "sbx-1", h.adopter.adopted[0].SandboxID)

	assert.Equal(t, 0, h.pool.Available(baseKey)[TierPaused], "the member left the pool")
	assert.Len(t, h.pool.wake, 1, "the claim asked for the hole to be refilled")

	// The refill builds exactly the one replacement.
	built, failed, err := h.pool.Refill(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, built)
	assert.Equal(t, 0, failed)
	assert.Equal(t, 1, h.pool.Available(baseKey)[TierPaused])
}

// TestClaimFallsBackToTheOtherTier checks the affinity rule that is not exact: a request
// for a running member takes a paused one when that is all there is, because a warm
// member of either tier beats a cold boot. The lease reports the tier it really got.
func TestClaimFallsBackToTheOtherTier(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	require.NoError(t, fill(t, h, baseKey, TierPaused))

	lease, err := h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, Tier: TierRunning, SandboxID: "sbx-1"})
	require.NoError(t, err)
	assert.Equal(t, TierPaused, lease.Member.Tier, "the fallback reports the tier it actually took")

	// And the other direction: a paused request takes a running member when no paused
	// one is left.
	h2 := newHarness(t, Spec{Key: baseKey, Running: 1})
	require.NoError(t, fill(t, h2, baseKey, TierRunning))
	lease, err = h2.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, Tier: TierPaused, SandboxID: "sbx-2"})
	require.NoError(t, err)
	assert.Equal(t, TierRunning, lease.Member.Tier)
}

// TestClaimDiscardsAMemberWhoseAdoptionFailed is the failure path: a member is out of
// the pool before adoption, so an adoption that fails must free it rather than leak it.
func TestClaimDiscardsAMemberWhoseAdoptionFailed(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	require.NoError(t, fill(t, h, baseKey, TierPaused))
	h.adopter.failWith = errors.New("the network refused the policy")

	_, err := h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: "sbx-1"})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrEmpty, "a failed adoption is a real error, not a miss")
	assert.Contains(t, err.Error(), "the network refused the policy")

	freed := h.discarder.all()
	require.Len(t, freed, 1, "the member that could not be adopted is freed, not returned")
	assert.Equal(t, "warm-1", freed[0].ID)
	assert.Equal(t, 0, h.pool.Available(baseKey)[TierPaused], "and it is not put back")

	// The failed claim's reservation is gone, so the sandbox ID is claimable again. A
	// reservation left behind would refuse every future lease of this ID with ErrLeased,
	// which is a create that can never succeed under a name the caller already used.
	_, stillHeld := h.pool.Lease("sbx-1")
	assert.False(t, stillHeld, "a failed adoption leaves no reservation behind")

	h.adopter.failWith = nil
	require.NoError(t, fill(t, h, baseKey, TierPaused))
	_, err = h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: "sbx-1"})
	require.NoError(t, err, "the same sandbox ID can be claimed after a failed adoption")
}

// TestCommitFailureLeavesNoReservation is the second cleanup path: when Commit refuses
// (an Adopter that rekeyed onto a taken instance), the reservation must not survive. A
// surviving reservation would hold the sandbox ID against every later claim.
func TestCommitFailureLeavesNoReservation(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 2})
	// The adopter hands back an instance another lease already owns, which is exactly
	// what Commit refuses.
	h.adopter.rekeyTo = "inst-already-held"
	h.pool.leases.mu.Lock()
	h.pool.leases.bySandbox["other"] = Lease{Member: Member{ID: "other", InstanceID: "inst-already-held"}}
	h.pool.leases.byInstance["inst-already-held"] = "other"
	h.pool.leases.mu.Unlock()

	require.NoError(t, fill(t, h, baseKey, TierPaused))
	_, err := h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: "sbx-1"})
	require.ErrorIs(t, err, ErrLeased)

	_, held := h.pool.Lease("sbx-1")
	assert.False(t, held, "a refused commit leaves no reservation")
	assert.Equal(t, 0, h.pool.Available(baseKey)[TierPaused], "the adopted member is freed, not kept")
	assert.Len(t, h.discarder.all(), 1)
}

// TestAClaimOnThePausedTierReservesNoRAM is the other half of the tier rule: a paused
// member's memory is on disk, so claiming one must not make the pool report RAM it is not
// holding. Counting it would inflate HeldMemoryMB and refuse creates the node can serve —
// the over-reserve the paused tier exists to avoid.
func TestAClaimOnThePausedTierReservesNoRAM(t *testing.T) {
	paused := Key{Template: "base@1", VCPUs: 2, MemoryMB: 2048}
	h := newHarness(t, Spec{Key: paused, Paused: 1})
	require.NoError(t, fill(t, h, paused, TierPaused))
	require.Equal(t, int64(0), h.pool.HeldMemoryMB(), "a paused member holds no RAM")

	var duringHandoff, duringReserved int64
	h.adopter.probe = func() {
		duringHandoff = h.pool.HeldMemoryMB()
		duringReserved = h.pool.ReservedMemoryMB()
	}
	_, err := h.pool.Claim(context.Background(), ClaimRequest{Key: paused, SandboxID: "sbx-1"})
	require.NoError(t, err)

	assert.Equal(t, int64(0), duringHandoff, "a paused member in the handoff window still holds no RAM")
	assert.Equal(t, int64(0), duringReserved, "and it contributes nothing to the credit")
}

// TestAnUncommittedClaimIsStillCounted is H5's under-count half against the real pool: a
// running member whose claim has reserved it but whose sandbox record is not written yet
// must still be in HeldMemoryMB. If the pool dropped it at Reserve, the sandbox's record
// would land after the memory was briefly free, and the window between the two would admit
// a create that overcommits the node.
func TestAnUncommittedClaimIsStillCounted(t *testing.T) {
	running := Key{Template: "base@1", VCPUs: 1, MemoryMB: 1024}
	h := newHarness(t, Spec{Key: running, Running: 1})
	require.NoError(t, fill(t, h, running, TierRunning))
	require.Equal(t, int64(1024), h.pool.HeldMemoryMB())

	// Observe the pool from inside Adopt: the member is reserved and taken, the record
	// does not exist yet, which is precisely the handoff window.
	var duringHandoff int64
	var duringReserved int64
	h.adopter.probe = func() {
		duringHandoff = h.pool.HeldMemoryMB()
		duringReserved = h.pool.ReservedMemoryMB()
	}

	_, err := h.pool.Claim(context.Background(), ClaimRequest{Key: running, Tier: TierRunning, SandboxID: "sbx-1"})
	require.NoError(t, err)

	assert.Equal(t, int64(1024), duringHandoff, "a reserved running member is still counted while its record is being written")
	assert.Equal(t, int64(1024), duringReserved, "and it is exactly the reservation a leasing create is credited for")

	// Once committed, the pool stops counting it; the sandbox record carries it from here.
	assert.Equal(t, int64(0), h.pool.HeldMemoryMB())
	assert.Equal(t, int64(0), h.pool.ReservedMemoryMB())
}

// TestReleaseDiscardsAndRefills checks the post-use rule: a lease given back is freed
// (its disk carries the sandbox's writes, so it is not warm for anyone else) and the
// slot is refilled. It also pins the ordering the review found unmeasured: the discard
// happens only because Release freed the ledger key, and a second Release of the same
// lease frees nothing because it is stale.
func TestReleaseDiscardsAndRefills(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1})
	ctx := context.Background()
	require.NoError(t, fill(t, h, baseKey, TierPaused))
	drainWake(h.pool)

	lease, err := h.pool.Claim(ctx, ClaimRequest{Key: baseKey, SandboxID: "sbx-1"})
	require.NoError(t, err)
	drainWake(h.pool)

	require.NoError(t, h.pool.Release(ctx, lease))
	require.Len(t, h.discarder.all(), 1)
	assert.Equal(t, "sbx-1", h.discarder.all()[0].ID)
	assert.Len(t, h.pool.wake, 1, "a release is a hole, so it asks for a refill")
	_, stillLeased := h.pool.Lease("sbx-1")
	assert.False(t, stillLeased, "the lease is over once it is released")

	// The same lease released again is stale: it frees nothing and does not error, so a
	// caller's cleanup path cannot take an instance from whoever holds the ID now.
	err = h.pool.Release(ctx, lease)
	require.ErrorIs(t, err, ErrStaleLease)
	assert.Len(t, h.discarder.all(), 1, "the instance is freed exactly once")

	built, _, err := h.pool.Refill(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, built)
}

// TestRefillIsBoundedToOneAtATime is the bound: with MaxFills 1, two fills cannot be in
// flight at once even when many slots are empty, which is the promise that a drained
// node does not fork-bomb itself.
//
// The measurement is real: the filler itself counts how many Fill calls are inside the
// gate at once, so removing the worker bound makes this test fail rather than just
// changing a number the test set by hand.
func TestRefillIsBoundedToOneAtATime(t *testing.T) {
	h := newHarnessWith(t, func(cfg *Config) { cfg.MaxFills = 1 }, Spec{Key: baseKey, Paused: 4})
	gate := make(chan struct{})
	var inFlight, peak int64
	var mu sync.Mutex
	h.filler.concurrency = func(delta int64) {
		mu.Lock()
		inFlight += delta
		if inFlight > peak {
			peak = inFlight
		}
		mu.Unlock()
	}
	h.filler.block = gate

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = h.pool.Refill(context.Background())
	}()

	// While the gate is shut, at most one Fill can be inside it: a second would mean the
	// worker bound let two through. Wait until one is parked, let a second one every
	// chance to (wrongly) appear, then open the gate.
	require.Eventually(t, func() bool { return len(h.filler.calls()) >= 1 }, 2*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.Len(t, h.filler.calls(), 1, "only one fill runs while one ticket is held")

	close(gate)
	<-done

	mu.Lock()
	observed := peak
	mu.Unlock()
	assert.Equal(t, int64(1), observed, "two fills never overlapped")
	assert.Equal(t, 4, h.pool.Available(baseKey)[TierPaused], "all four slots filled once the gate opened")
}

// TestRefillReportsAFailedFill is the degradation: a fill that fails is reported, not
// retried in place, and the slots it did fill still filled.
func TestRefillReportsAFailedFill(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 2})
	var calls atomic.Int64
	h.filler.fail = func(Key, Tier) error {
		if calls.Add(1) == 1 {
			return errors.New("the template's disk is gone")
		}
		return nil
	}

	built, failed, err := h.pool.Refill(context.Background())
	require.NoError(t, err, "a failed fill is reported, not returned as an error")
	assert.Equal(t, 1, failed)
	assert.Equal(t, 1, built, "the slot after the failure is still filled")
	assert.Equal(t, 1, h.pool.Available(baseKey)[TierPaused])
}

// TestAvailableReportsBothTiersAndUnknownKeys is the gauge a metrics exporter reads.
func TestAvailableReportsBothTiersAndUnknownKeys(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 1, Running: 2})
	require.NoError(t, fill(t, h, baseKey, TierPaused))
	require.NoError(t, fill(t, h, baseKey, TierRunning))
	require.NoError(t, fill(t, h, baseKey, TierRunning))

	assert.Equal(t, map[Tier]int{TierPaused: 1, TierRunning: 2}, h.pool.Available(baseKey))
	unknown := h.pool.Available(Key{Template: "nope", VCPUs: 1, MemoryMB: 1})
	assert.Equal(t, map[Tier]int{TierPaused: 0, TierRunning: 0}, unknown)
}

// TestHeldMemoryMBIsTheRunningTiersMemory is SBX-063's pool side, and the tier rule is
// the point: a running member's guest memory is spent, a paused member's is a file on
// disk and costs nothing. Counted any other way the pool would either under-reserve (and
// double-book a running VM) or over-reserve (and defeat the paused tier's whole purpose).
func TestHeldMemoryMBIsTheRunningTiersMemory(t *testing.T) {
	small := Key{Template: "small@1", VCPUs: 1, MemoryMB: 256}
	large := Key{Template: "large@1", VCPUs: 2, MemoryMB: 1024}
	h := newHarness(t, Spec{Key: small, Paused: 2, Running: 1}, Spec{Key: large, Paused: 1, Running: 1})

	assert.Equal(t, int64(0), h.pool.HeldMemoryMB(), "an empty pool holds no memory")

	require.NoError(t, fill(t, h, small, TierPaused))
	require.NoError(t, fill(t, h, small, TierPaused))
	require.NoError(t, fill(t, h, small, TierRunning))
	require.NoError(t, fill(t, h, large, TierPaused))
	require.NoError(t, fill(t, h, large, TierRunning))

	// One running member of each pool: 256 + 1024. The three paused members hold a memory
	// image on disk each and no RAM, so the node does not reserve for them.
	assert.Equal(t, int64(256+1024), h.pool.HeldMemoryMB())

	// A claim of the running large member takes its memory out of the pool: the sandbox's
	// own record counts it from there, so the node is not charged twice.
	_, err := h.pool.Claim(context.Background(), ClaimRequest{Key: large, Tier: TierRunning, SandboxID: "sbx-1"})
	require.NoError(t, err)
	assert.Equal(t, int64(256), h.pool.HeldMemoryMB(), "a leased member is no longer the pool's memory")

	// A claim that has only a paused member to give takes one, and costs the node
	// nothing more: the paused tier is why a node can hold many and stay cheap.
	_, err = h.pool.Claim(context.Background(), ClaimRequest{Key: large, Tier: TierRunning, SandboxID: "sbx-2"})
	require.NoError(t, err)
	assert.Equal(t, int64(256), h.pool.HeldMemoryMB(), "leasing the paused member reserves no RAM")
}

// TestKeysAreInDeclarationOrder: a refill walks the pools in a fixed order, so the
// sequence of fills a node makes is reproducible.
func TestKeysAreInDeclarationOrder(t *testing.T) {
	a := Key{Template: "a@1", VCPUs: 1, MemoryMB: 256}
	b := Key{Template: "b@1", VCPUs: 1, MemoryMB: 256}
	h := newHarness(t, Spec{Key: b, Paused: 1}, Spec{Key: a, Paused: 1})
	assert.Equal(t, []Key{b, a}, h.pool.Keys())
}

// TestConcurrentClaimsNeverShareAMember is SBX-061's core promise at the pool's own
// level: no two leases ever hold the same instance, however many claims race for a
// pool that has fewer members than claimants.
func TestConcurrentClaimsNeverShareAMember(t *testing.T) {
	h := newHarness(t, Spec{Key: baseKey, Paused: 8})
	for i := 0; i < 8; i++ {
		require.NoError(t, fill(t, h, baseKey, TierPaused))
	}

	const claims = 64
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[string]int{}
	successes := 0
	for i := 0; i < claims; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			lease, err := h.pool.Claim(context.Background(), ClaimRequest{Key: baseKey, SandboxID: "sbx-" + itoa(int64(i))})
			if err != nil {
				require.ErrorIs(t, err, ErrEmpty)
				return
			}
			mu.Lock()
			seen[lease.Member.InstanceID]++
			successes++
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	assert.Equal(t, 8, successes, "exactly the members there were, no more")
	require.Len(t, seen, 8, "eight distinct instances")
	for inst, n := range seen {
		assert.Equal(t, 1, n, "instance %s was leased %d times, not once", inst, n)
	}
}

// --- helpers ---------------------------------------------------------------

// fill puts one member of a tier into the pool directly, past refill, so a test can
// arrange a pool without depending on the refill loop under test elsewhere.
func fill(t *testing.T, h *harness, key Key, tier Tier) error {
	t.Helper()
	m, err := h.filler.Fill(context.Background(), key, tier)
	if err != nil {
		return err
	}
	m.Key = key
	m.Tier = tier
	if !h.pool.admit(key, tier, m) {
		return errors.New("test tried to overfill a pool")
	}
	return nil
}

// drainWake consumes a pending refill signal so the next assertion about the wake
// channel is about the call under test.
func drainWake(p *Pool) {
	select {
	case <-p.wake:
	default:
	}
}
