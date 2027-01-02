package usenet

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type bodyCapacitySpillKey struct{}
type bodySpillClaimKey struct{}

var errBodyCapacitySpill = errors.New("usenet: BODY moved to a provider with a free connection")

func claimBodySpill(ctx context.Context, primary *pool, prio core.Priority, pools []*pool, known []string) (int, func()) {
	until := burstUntil(ctx)
	hint := core.ProviderMissHintFrom(ctx)
	for i, p := range pools {
		if p.cfg.Backfill || p.cfg.Metered && core.IsStartupArticle(ctx) ||
			p.cfg.Priority <= primary.cfg.Priority || slices.Contains(known, p.key) {
			continue
		}
		if hint != nil && !hint.LacksWholeFile(primary.key) && hint.LacksWholeFile(p.key) {
			continue
		}
		for {
			claims := p.bodySpillClaims.Load()
			if prio == core.PriorityLive && p.spare(prio, until) <= 0 ||
				prio != core.PriorityLive && !p.quiet(prio, until) {
				break
			}
			if p.bodySpillClaims.CompareAndSwap(claims, claims+1) {
				return i, sync.OnceFunc(func() {
					p.bodySpillClaims.Add(-1)
					p.sockets.signalBodyCapacity()
				})
			}
		}
	}
	return -1, nil
}

// Cross-tier spillover. Priority tiers are strict while the first usable
// primary provider can start a request at once. When it cannot (every slot
// held or already spoken for by queued work), the request goes to the first
// lower-priority, non-backfill provider that can, instead of queueing behind
// the busy one while a second account idles. Viewer (live) requests spill to
// any such provider with a free slot. Speculative readahead and prefetch
// spill only onto a quiet provider: no viewer work and nothing queued there,
// and at least half its slots still free after this request, so a spill can
// never crowd out the live requests the secondary exists to absorb. Backfill
// accounts stay out of ordinary spill routing. Playback assist can promote
// them under the separate rules below.

// serves reports whether a request could be answered here at all, by the
// same checks get makes: idle sockets may be used (no credential lockout or
// command backoff), and either new dials are allowed or an idle socket is
// left (connect backoff pauses dials only).
func (p *pool) serves() bool {
	if p.brk.idleAllowed() != nil {
		return false
	}
	if p.brk.allow() == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.idle) > 0
}

// EveryProviderServes reports whether each configured provider can be asked
// now, so that a "no" of all who answer is one of all there are.
func (f *Fetcher) EveryProviderServes() bool {
	pools, _ := f.providerSet()
	return len(pools) > 0 && !slices.ContainsFunc(pools, func(p *pool) bool { return !p.serves() })
}

// spare is how many more requests at prio this pool could start right now
// without queueing: free semaphore slots minus queued BODY work at the same
// or a more urgent priority. It is zero when the pool cannot serve (see
// serves), and while a handshake backoff would make a fresh connection wait
// and no idle connection is left. until is the readahead burst deadline
// (see BodyPartBurst), zero otherwise.
func (p *pool) spare(prio core.Priority, until time.Time) int {
	if !p.serves() {
		return 0
	}
	prio = clampPriority(prio)
	n := p.sem.available(prio, until) - int(p.bodySpillClaims.Load())
	if n <= 0 {
		return 0
	}
	p.bodyMu.Lock()
	for q := core.PriorityLive; q <= prio; q++ {
		n -= len(p.bodyQueue[q])
	}
	p.bodyMu.Unlock()
	if n <= 0 {
		return 0
	}
	p.mu.Lock()
	if len(p.idle) == 0 && time.Now().Before(p.limit.pausedUntil(prio)) {
		n = 0
	}
	p.mu.Unlock()
	return n
}

// quiet reports whether speculative work at prio may borrow this pool: it
// serves no live request, nothing waits or is queued on it, and at least
// half its slots stay free after one more request.
func (p *pool) quiet(prio core.Priority, until time.Time) bool {
	s := p.sem.stats()
	if s.Live > 0 || s.Waiting[0]+s.Waiting[1]+s.Waiting[2] > 0 || 2*(s.InUse+int(p.bodySpillClaims.Load())+1) > s.Size {
		return false
	}
	p.bodyMu.Lock()
	queued := len(p.bodyQueue[0]) + len(p.bodyQueue[1]) + len(p.bodyQueue[2])
	p.bodyMu.Unlock()
	return queued == 0 && p.spare(prio, until) > 0
}

// overtakenAfter is how long an article is under way at least before it says
// anything about its provider.
const overtakenAfter = 500 * time.Millisecond

// noteArrived marks the articles that have been under way for at least twice as
// long as from took to deliver one of size bytes, and still have less than that.
// So a small article says nothing about a large one that comes along well. The
// mark is gone with the article: it says what a provider does now and is no
// verdict on it.
func (f *Fetcher) noteArrived(from *pool, size int64, took time.Duration) {
	pools, _ := f.providerSet()
	if len(pools) < 2 {
		return
	}
	now := time.Now()
	for _, p := range pools {
		p.bodyMu.Lock()
		for _, b := range p.bodyFlights {
			if b.started && !b.behind && now.Sub(b.startedAt) >= max(2*took, overtakenAfter) && b.received.Load() < size {
				if p == from {
					b.outrun = true
				} else {
					b.overtaken = true
				}
			}
		}
		p.bodyMu.Unlock()
	}
}

// overtaken reports whether most of what this provider has been sending for a
// while was overtaken by another one. An article its own provider outran as
// well is on a bad connection, not at a slow provider.
func (p *pool) overtaken() bool {
	p.bodyMu.Lock()
	defer p.bodyMu.Unlock()
	marked, all := 0, 0
	for _, b := range p.bodyFlights {
		if b.started && !b.behind && time.Since(b.startedAt) >= overtakenAfter {
			all++
			if b.overtaken && !b.outrun {
				marked++
			}
		}
	}
	return 2*marked > all
}

// routeReq describes one request for route.
type routeReq struct {
	prio core.Priority // the slot priority the request will take
	// health marks STAT/availability routing: providers whose STAT has been
	// failing real BODY downloads are ordered behind STAT-trusted providers.
	health bool
	// joinable, when set, reports that a pool already has this article in
	// flight; a request joins that work rather than spill away from it.
	joinable func(*pool) bool
	// race, when set, asks several providers for a BODY at once and keeps
	// the winner's part (startup_race.go).
	race func(ctx context.Context, rest []*pool, known []string) raceOutcome
}

// route returns the providers to try for one request: order(), with a
// lower-tier provider moved to the front when the first usable primary is
// saturated (see above). spill is that provider, or nil when tiers stayed
// strict. known lists pool keys already known to lack the article; those
// and providers that cannot serve are not considered usable.
func (f *Fetcher) route(ctx context.Context, req routeReq, known []string) (pools []*pool, spill *pool) {
	pools, balanced := f.orderSnapshot()
	return routePools(ctx, req, known, pools, balanced)
}

// promotePool preserves the fallback order behind the selected pool.
func promotePool(pools []*pool, i int) []*pool {
	if i == 0 {
		return pools
	}
	out := make([]*pool, 0, len(pools))
	out = append(out, pools[i])
	out = append(out, pools[:i]...)
	return append(out, pools[i+1:]...)
}

func routePools(ctx context.Context, req routeReq, known []string, pools []*pool, balanced bool) ([]*pool, *pool) {
	prio := req.prio
	// Providers past their learned retention for this post go behind the
	// others first; the STAT-trust and miss-hint orderings below are stable.
	pools, _ = demoteBeyondRetention(postAge(core.PostedAtFrom(ctx)), pools)
	if req.health {
		pools = demoteUntrustedStatPools(pools)
	}
	var hint *core.ProviderMissHint
	if !req.health && !core.IsBackgroundCheck(ctx) {
		hint = core.ProviderMissHintFrom(ctx)
		pools = demoteMissed(hint, pools, balanced)
	}
	usable := func(p *pool) bool {
		return !slices.Contains(known, p.key) && p.serves()
	}
	head := -1
	for i, p := range pools {
		if p.cfg.Backfill {
			break
		}
		if usable(p) {
			head = i
			break
		}
	}
	if head < 0 {
		return pools, nil
	}
	until := burstUntil(ctx)
	first := pools[head]
	if req.joinable != nil && req.joinable(first) {
		return promotePool(pools, head), nil
	}
	if prio != core.PriorityPrefetch && first.overtaken() {
		// Somebody waits for this one or soon will, and what is asked here right
		// now comes much later than elsewhere, whether a connection is free or not.
		for i := head + 1; i < len(pools); i++ {
			p := pools[i]
			if p.paid() || !usable(p) || p.overtaken() || hint != nil && !hint.LacksWholeFile(first.key) && hint.LacksWholeFile(p.key) ||
				p.retention.lacks(postAge(core.PostedAtFrom(ctx))) || req.health && p.statTrust.isUntrusted() {
				continue
			}
			return promotePool(pools, i), p
		}
	}
	if first.spare(prio, until) > 0 {
		return promotePool(pools, head), nil
	}
	var assist core.UsenetThroughputRoute
	if !req.health && prio != core.PriorityPrefetch && !core.IsBackgroundCheck(ctx) {
		assist = core.UsenetThroughputRouteFrom(ctx)
	}
	age := postAge(core.PostedAtFrom(ctx))
	preferred := hint != nil && !hint.Demoted(first.key)
	for i := head + 1; i < len(pools); i++ {
		p := pools[i]
		if p.cfg.Backfill && (!assist.AllowBackfill || p.cfg.Metered || p.retention.lacks(age)) {
			continue
		}
		if !usable(p) {
			continue
		}
		if req.health && !first.statTrust.isUntrusted() && p.statTrust.isUntrusted() {
			continue
		}
		sameTier := samePoolTier(p, first, balanced) && (!req.health || p.statTrust.isUntrusted() == first.statTrust.isUntrusted())
		if hint != nil && ((!hint.LacksWholeFile(first.key) && hint.LacksWholeFile(p.key)) ||
			(sameTier && preferred && hint.Demoted(p.key))) {
			continue
		}
		ok := p.spare(prio, until) > 0
		lends := assist.Borrow && !sameTier && !p.cfg.Metered
		if !sameTier && !lends && prio != core.PriorityLive {
			ok = p.quiet(prio, until)
		}
		if !ok {
			continue
		}
		out := promotePool(pools, i)
		if sameTier {
			// Load balancing inside a tier, not a spill.
			return out, nil
		}
		if lends && assist.Borrowed != nil {
			tier := core.UsenetAssistRegular
			if p.cfg.Backfill {
				tier = core.UsenetAssistBackfill
			}
			assist.Borrowed(providerLabel(first.cfg), providerLabel(p.cfg), tier)
		}
		return out, p
	}
	return promotePool(pools, head), nil
}

// routePriority is the slot priority a BODY request will actually take:
// background health checks run at prefetch whatever the caller asked (STAT
// uses commandPriority).
func routePriority(ctx context.Context, prio core.Priority) core.Priority {
	if core.IsBackgroundCheck(ctx) {
		return core.PriorityPrefetch
	}
	return prio
}
