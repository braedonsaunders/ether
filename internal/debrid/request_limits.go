package debrid

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const (
	addsPerMinute = 12

	// TorBox documents 300 requests a minute for an account. One over it
	// refuses all of them for five minutes, so 60 are left for other apps.
	torBoxCallsPerMinute = 240
	// TorBox refuses the link after about 100 in five minutes, as measured by
	// the zurg project. This is its pace of 15 a minute, over the whole window.
	torBoxLinksPerWindow = 75
	torBoxLinkWindow     = 5 * time.Minute

	// Debrid-Link documents a wait of about an hour after floodDetected.
	debridLinkFloodPause = time.Hour
)

// callsPerMinute is the account's budget for requests other than adds.
func (p *accountPacer) callsPerMinute() int {
	switch p.kind {
	case config.DebridRealDebrid:
		// Documented: 250 a minute, refused ones included. The adds, the adds
		// with a cached hint and Keep's own add window come out of it.
		return 250 - addsPerMinute - 2*rdHintedAddsPerMinute
	case config.DebridAllDebrid:
		return 600 - addsPerMinute // documented: 600 a minute
	case config.DebridDebridLink:
		// It documents no number. The Riven project paces itself to 60.
		return 60 - addsPerMinute
	case config.DebridEasyDebrid, config.DebridDebrider:
		return 60 // conservative Ether limit until the upstream budget is known
	}
	return 120
}

// sharedCallsPerMinute is the budget of a kind whose adds and other requests
// count against one limit, or 0. Premiumize and Offcloud document no number;
// theirs are what Debrid Media Manager paces itself to.
func sharedCallsPerMinute(kind string) int {
	switch kind {
	case config.DebridTorBox:
		return torBoxCallsPerMinute
	case config.DebridPremiumize:
		return 300
	case config.DebridOffcloud:
		return 150
	}
	return 0
}

// parallelCalls is how many API calls an account of this kind has in flight
// at most. AllDebrid documents 12 a second; the others are what the zurg
// project runs with. TorBox was measured to refuse at about 40.
func parallelCalls(kind string) int {
	switch kind {
	case config.DebridTorBox:
		return 16
	case config.DebridAllDebrid:
		return 12
	case config.DebridPremiumize, config.DebridDebridLink, config.DebridOffcloud:
		return 8
	}
	return providerParallel
}

// reserveShared takes the request's place in the budget of its kind, if that
// has a shared one, and in TorBox's for links. Play waits for a place; other
// work is refused once two thirds are used, which leaves the rest for Play.
func (p *accountPacer) reserveShared(ctx context.Context, link bool) error {
	limit := sharedCallsPerMinute(p.kind)
	if limit == 0 {
		return nil
	}
	link = link && p.kind == config.DebridTorBox
	background := yieldsToPlay(ctx) || core.KeepWork(ctx)
	for {
		p.mu.Lock()
		now, until := p.clock(), p.until
		var next time.Time
		if !now.Before(until) {
			next = p.sharedSlot(now, limit, link, background)
		}
		p.mu.Unlock()
		switch {
		case now.Before(until):
			return p.throttleErrorAt(until)
		case next.IsZero():
			return nil
		case core.KeepWork(ctx):
			return &core.SourceCooldownError{Account: p.kind, Until: next, Cause: core.ErrWaitingForSlot}
		case background:
			return core.ErrBudgetExhausted
		}
		deadline, ok := core.DebridPlaybackDeadline(ctx)
		if ok && !next.Before(deadline) || next.Sub(now) > providerOpTimeout {
			return p.throttleErrorAt(time.Time{})
		}
		if err := p.slotWait(ctx, next.Sub(now)); errors.Is(err, context.DeadlineExceeded) {
			return p.throttleErrorAt(time.Time{})
		} else if err != nil {
			return err
		}
	}
}

// sharedSlot takes a place in every budget the request counts against, or
// returns when all of them have one. Called under p.mu.
func (p *accountPacer) sharedSlot(now time.Time, limit int, link, background bool) time.Time {
	free := func(times *[]time.Time, limit int, window time.Duration) time.Time {
		limit = p.windowLimit(limit, background)
		if *times = keepWindow(*times, now, window); len(*times) >= limit {
			return (*times)[len(*times)-limit].Add(window)
		}
		return time.Time{}
	}
	next := free(&p.sharedCalls, limit, time.Minute)
	if link {
		if at := free(&p.torBoxLinks, torBoxLinksPerWindow, torBoxLinkWindow); at.After(next) {
			next = at
		}
	}
	if !next.IsZero() {
		return next
	}
	p.sharedCalls = append(p.sharedCalls, now)
	if link {
		p.torBoxLinks = append(p.torBoxLinks, now)
	}
	return time.Time{}
}

// keepLinkWait is when Keep may add again, or zero for now. It asks for a link
// right after an add, and an add whose link is refused costs more readings of
// the account. So no add leaves without one, and Keep then waits for its whole
// share instead of coming back for each link.
func (p *accountPacer) keepLinkWait() time.Time {
	if p.kind != config.DebridTorBox {
		return time.Time{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.torBoxLinks = keepWindow(p.torBoxLinks, p.clock(), torBoxLinkWindow)
	if n := len(p.torBoxLinks); n >= p.windowLimit(torBoxLinksPerWindow, true) {
		return p.torBoxLinks[n-1].Add(torBoxLinkWindow)
	}
	return time.Time{}
}

// windowLimit is this node's part of limit, and of that what work other than
// Play may use.
func (p *accountPacer) windowLimit(limit int, background bool) int {
	if p.share != nil {
		limit = p.share(limit)
	}
	if background {
		limit = limit * 2 / 3
	}
	return max(limit, 1)
}
