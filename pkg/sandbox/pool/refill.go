package pool

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// Refill: what puts members back after a claim took one, and what a node does at start
// before it serves anything.
//
// # It is asynchronous
//
// A claim must return in the time it takes to rekey an instance, not the time it takes
// to boot its replacement. So a claim never builds a member: it takes one, asks for a
// refill, and returns. Refill runs on its own goroutine (RefillEvery) and builds the
// replacement there. That is the whole latency story of the pool — the fast path is a
// rekey, and the slow path is somewhere else.
//
// # It is bounded, twice
//
// A pool that was drained by a burst of claims would otherwise start one boot per hole
// at once, and a boot is a disk copy and a VMM start — the resource a node has least
// of. Two bounds stop that:
//
//   - Refill passes are serialized. Two passes cannot both decide a pool is two short
//     and then build four members for two holes.
//   - Fills run under Config.MaxFills tickets (the semaphore in Pool), so even one pass
//     that found many holes builds a few at a time.
//
// # It never exceeds the maximum
//
// The number it fills to is the Spec's declared count for the tier, and it counts what
// the pool already holds, so a member that finished building after the pass began is
// not built twice. The declared count is the operator's "expected concurrency plus
// headroom": a pool never quietly grows past what the operator asked it to hold.
//
// # It tolerates failure
//
// A fill that fails is not fatal: the slot stays a hole and the next pass tries again.
// A node whose template or disk is broken would otherwise busy-loop, so fills go
// through the semaphore one pass at a time and a failure is logged rather than retried
// in place. The pool's caller still got ErrEmpty and cold-created, so a broken pool
// degrades to no pool rather than to no service.

// Refill runs one refill pass over every declared pool and returns how many members it
// built and how many fills failed. It is the one-shot form the daemon calls at start
// and the loop below repeats; they are the same decision, so a node that refills by
// hand and a node that refills on a timer cannot disagree about what full means.
//
// A fill is admitted before it runs: Config.Reserve asks the node whether it can spend
// the memory the member will occupy, and a pool the node cannot afford is left short
// rather than overcommitted. That is what closes the window H6 named — a create admitted
// while a fill was in flight, followed by the fill finishing and spending the same memory.
// A pool with no Reserve configured (one used on its own, outside a node's admission) does
// not reserve, which is the configuration saying so rather than the code assuming it.
//
// The pass is serialized against another pass (refillMu), so it is safe to call from a
// single reader loop and from start at once. Within a pass, fills run concurrently up to
// Config.MaxFills, which is the bound: a drained node builds a few members at a time
// rather than one boot per hole or a boot per hole all at once.
func (p *Pool) Refill(ctx context.Context) (built int, failed int, err error) {
	p.refillMu.Lock()
	defer p.refillMu.Unlock()

	// Finish retained cleanups before deciding holes: a member whose free failed in an
	// earlier claim or release is retried here rather than leaked.
	if err := p.retryCleanups(ctx); err != nil {
		log.Warn().Err(err).Msg("Could not finish a retained warm pool cleanup; it stays queued")
	}

	// Decide every hole before building any of them, under the lock, so the set of work
	// is one snapshot rather than a count that changes as fills complete.
	var holes []hole
	for _, key := range p.Keys() {
		if cerr := ctx.Err(); cerr != nil {
			return built, failed, cerr
		}
		holes = append(holes, p.holesFor(key)...)
	}
	if len(holes) == 0 {
		return 0, 0, nil
	}

	// Run the holes through a fixed number of workers. This is the bound: however many
	// holes a drained node has, at most maxFills boots run at once (Config.MaxFills,
	// defaulted in New).
	workers := p.maxFills
	if workers > len(holes) {
		workers = len(holes)
	}
	// The workers and the feeder run on this pass's context, so a cancelled pass stops
	// queuing and stops filling. Each worker closes its own result channel when the work
	// runs out, and the collector drains them all before returning — that is what keeps a
	// cancellation from either blocking a worker on a send nobody reads or returning
	// before a fill that already started has finished.
	type result struct {
		member  Member
		key     Key
		tier    Tier
		release func()
		err     error
	}
	work := make(chan hole)
	results := make(chan result, workers)

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for h := range work {
				member, release, ferr := p.fillReserved(ctx, h.key, h.tier)
				results <- result{member: member, key: h.key, tier: h.tier, release: release, err: ferr}
			}
		}()
	}

	feederDone := make(chan struct{})
	go func() {
		defer close(feederDone)
		defer close(work)
		for _, h := range holes {
			select {
			case work <- h:
			case <-ctx.Done():
				return
			}
		}
	}()

	// Collect until every worker is done. The buffer above is sized to the worker count,
	// so a cancelled pass cannot wedge a worker on a send: at most `workers` results can
	// be in flight, and this loop reads them all.
	go func() {
		wg.Wait()
		close(results)
	}()

	for r := range results {
		if r.err != nil {
			failed++
			log.Warn().Err(r.err).
				Str("template", r.key.Template).
				Int("vcpus", r.key.VCPUs).
				Int("memory_mb", r.key.MemoryMB).
				Str("tier", string(r.tier)).
				Msg("Could not build a warm pool member; the slot stays empty for the next pass")
			continue
		}
		// The maximum is re-checked at admit, so a member that finished building after
		// the pool filled up is discarded rather than silently kept. If that discard
		// fails it is not counted as built: the slot is a hole and the member is a leak
		// the caller must hear about, so it is reported as a failure rather than swallowed.
		// In both outcomes the fill's reservation is released once the member's fate is
		// settled: on admit the pool's own list takes over, and on discard the memory is
		// no longer held. A failed discard retains the release with the cleanup task.
		if !p.admit(r.key, r.tier, r.member) {
			if derr := p.discardOrQueue(ctx, cleanupTask{member: r.member, onSuccess: r.release}); derr != nil {
				failed++
			}
			continue
		}
		built++
		// A Reserver may opt in to handing its reservation over on admit, because it
		// holds the in-flight memory separately from the pool's own list. A Reserver
		// that does not (a budget fake, or an external admission) keeps the original
		// contract: its release is for the member that never enters the pool, and the
		// pool's own count is what carries an admitted member.
		if releaser, ok := p.cfg.Reserver.(interface{ ReleaseOnAdmit() bool }); ok && releaser.ReleaseOnAdmit() && r.release != nil {
			r.release()
		}
	}
	<-feederDone
	return built, failed, ctx.Err()
}

// hole is one member the pool is short: a key and a tier to build.
type hole struct {
	key  Key
	tier Tier
}

// holesFor is one pool's holes, tier by tier: how many members each tier is below its
// declared maximum. It reads the counts and the maximums under the lock and returns
// them together, so a hole is a decision made against one snapshot.
func (p *Pool) holesFor(key Key) []hole {
	p.mu.Lock()
	state, ok := p.pools[key]
	if !ok {
		p.mu.Unlock()
		return nil
	}
	var holes []hole
	for _, tier := range []Tier{TierPaused, TierRunning} {
		list := state.paused
		if tier == TierRunning {
			list = state.running
		}
		for i := len(list); i < state.max[tier]; i++ {
			holes = append(holes, hole{key: key, tier: tier})
		}
	}
	p.mu.Unlock()
	return holes
}

// fillReserved admits one fill before it runs and returns the release for the caller to
// settle once it knows the member's fate.
//
// Reserve runs first, so a node that cannot afford the member never starts its boot. The
// release is handed back to settle once the member's fate is known: called when it is
// admitted (the pool's own count takes over from the in-flight hold) or after it is
// discarded (it never entered the pool). Both paths release it exactly once.
func (p *Pool) fillReserved(ctx context.Context, key Key, tier Tier) (Member, func(), error) {
	release := func() {}
	if p.cfg.Reserver != nil {
		var err error
		release, err = p.cfg.Reserver.Reserve(ctx, key, tier)
		if err != nil {
			return Member{}, nil, fmt.Errorf("pool: the node cannot afford a %s member for %s: %w", tier, key, err)
		}
		if release == nil {
			release = func() {}
		}
	}

	member, err := p.fill(ctx, key, tier)
	if err != nil {
		release()
		return Member{}, nil, err
	}
	return member, release, nil
}

// fill builds one member. The concurrency bound is the worker count in Refill, not a
// ticket taken here: a fill is only ever reached from a refill worker, so the number of
// workers is exactly the number of fills that can run at once. It sets the member's key
// and tier from the request rather than trusting the Filler to repeat them, and refuses
// a member with no identity — an instance nothing can find is not a member.
func (p *Pool) fill(ctx context.Context, key Key, tier Tier) (Member, error) {
	member, err := p.cfg.Filler.Fill(ctx, key, tier)
	if err != nil {
		return Member{}, err
	}
	if member.ID == "" {
		return Member{}, fmt.Errorf("pool: the filler built a %s member for %s with no ID", tier, key)
	}
	member.Key = key
	member.Tier = tier
	return member, nil
}

// admit puts a freshly built member into its pool if the pool still has room below its
// declared maximum, and reports whether it did. It reads the count and the maximum under
// the lock, so the maximum holds against a member that finished building after the pool
// filled up — which is the case that makes it a bound rather than a target.
func (p *Pool) admit(key Key, tier Tier, member Member) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	state, ok := p.pools[key]
	if !ok {
		return false
	}
	list := &state.paused
	if tier == TierRunning {
		list = &state.running
	}
	if len(*list) >= state.max[tier] {
		return false
	}
	*list = append(*list, member)
	return true
}

// RefillEvery refills once per interval until ctx is done, and also whenever a claim
// has asked for one. It is the daemon's shape of the pool: a member taken is replaced
// within one round trip through wake (or one interval, whichever comes first), and the
// loop stops with the daemon instead of outliving it.
//
// The first pass runs immediately, so a daemon that starts on a node whose pools are
// empty fills them before it has to answer a claim — the pool exists so that the first
// create after a restart is warm too, and waiting an interval would make it cold.
func (p *Pool) RefillEvery(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		return fmt.Errorf("pool: refill interval %s is not positive", interval)
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if _, _, err := p.Refill(ctx); err != nil && ctx.Err() == nil {
			log.Warn().Err(err).Msg("Could not refill the warm pools; the next pass will try again")
		}

		select {
		case <-ctx.Done():
			return nil
		case <-p.wake:
			// A claim took a member: refill now rather than wait for the ticker.
		case <-ticker.C:
		}
	}
}
