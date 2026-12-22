package usenet

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/yenc"
)

const (
	// startupRaceAfter is how many providers must have refused the article,
	// in this pass or remembered from a recent one, to start the race.
	startupRaceAfter = 1
	// startupRacePaidDelay is the head start of the unmetered providers over
	// block and metered accounts. It ends early once they have all answered.
	startupRacePaidDelay = time.Second
	// startupRaceTimeout bounds the wait for a provider to start sending,
	// counted again from when the paid accounts are asked: they often have to
	// dial first. The provider that did start is read to the end like any
	// other BODY.
	startupRaceTimeout = 3 * time.Second
)

// startupRaceWanted reports whether a pass for this read may race: only the
// opening BODY reads of a copy carry the marker, and metered, cache-fill or
// background reads never race.
func startupRaceWanted(ctx context.Context, kind string) bool {
	return kind == "fetch-body" && core.IsStartupArticle(ctx) &&
		!core.MeteredUsenetBody(ctx) && !core.IsUsenetCacheFill(ctx) && !core.IsBackgroundCheck(ctx)
}

type raceMiss struct {
	p   *pool
	err error
}

// raceOutcome is what the asked providers answered to BODY. Only their own
// "no such article" is a miss. Errors, silence and answers that came after
// the winner are undecided: the ordinary loop asks those providers itself.
type raceOutcome struct {
	asked   int
	missing []raceMiss
	present []*pool // started sending
	winner  *pool   // delivered part
	part    *yenc.Part
}

type raceAnswer struct {
	p       *pool
	part    *yenc.Part
	started bool
	err     error
}

// startupBodyRace sends BODY for an opening article to every provider in rest
// that could answer, all at once, unmetered accounts first. STAT is not used:
// providers say yes to it for articles they then refuse to send, and a BODY
// refusal is as cheap. The first provider to start sending wins and no other
// article is decoded. It returns when the winner is done, when all have
// answered, or when startupRaceTimeout passes without a winner.
// Providers already known to miss, locked out, backing off or cooling down
// are not asked.
func (f *Fetcher) startupBodyRace(ctx context.Context, id string, groups []string, prio core.Priority, rest []*pool, known []string) (out raceOutcome) {
	var free, paid []*pool
	for _, p := range rest {
		if slices.Contains(known, p.key) || p.brk.accountCooldown() != nil || p.brk.allow() != nil {
			continue
		}
		if p.cfg.Backfill || p.cfg.Metered {
			paid = append(paid, p)
		} else {
			free = append(free, p)
		}
	}
	if len(free)+len(paid) < 2 {
		return out
	}
	started := time.Now()
	// A loser still waiting for its reply finishes on its own within the
	// timeout, so its connection stays usable.
	base, cancelAll := context.WithCancel(context.WithoutCancel(ctx))
	stopCaller := context.AfterFunc(ctx, cancelAll)
	defer stopCaller()

	var mu sync.Mutex
	var winner *pool
	expired := false
	cancels := map[*pool]context.CancelFunc{}
	claim := func(p *pool) bool {
		mu.Lock()
		defer mu.Unlock()
		if winner == p {
			return true // its connection broke and the pool is trying again
		}
		if winner != nil || expired {
			return false
		}
		winner = p
		return true
	}
	timeout := time.AfterFunc(startupRaceTimeout, func() {
		mu.Lock()
		defer mu.Unlock()
		expired = true
		for p, cancel := range cancels {
			if p != winner {
				cancel()
			}
		}
	})

	answers := make(chan raceAnswer, len(free)+len(paid))
	var wg sync.WaitGroup
	ask := func(pools []*pool) {
		mu.Lock()
		defer mu.Unlock()
		if winner != nil || expired {
			return
		}
		for _, p := range pools {
			rctx, cancel := context.WithCancel(base)
			cancels[p] = cancel
			out.asked++
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer cancel()
				a := raceAnswer{p: p}
				begin := func() bool {
					a.started = true
					return claim(p)
				}
				a.part, a.err = f.raceBody(rctx, cancel, p, id, groups, prio, begin)
				answers <- a
			}()
		}
	}
	askPaid := func() {
		timeout.Reset(startupRaceTimeout)
		ask(paid)
		paid = nil
	}
	ask(free)
	if len(free) == 0 {
		askPaid()
	}
	// Holding wg open here keeps the cleanup from running before a late ask.
	wg.Add(1)
	defer func() {
		wg.Done()
		go func() {
			wg.Wait()
			timeout.Stop()
			cancelAll()
		}()
	}()
	head := time.NewTimer(startupRacePaidDelay)
	defer head.Stop()

	note := func(a raceAnswer) {
		if a.started {
			out.present = append(out.present, a.p)
		}
		switch {
		case a.err == nil:
			out.winner, out.part = a.p, a.part
		case errors.Is(a.err, ErrNoSuchArticle):
			out.missing = append(out.missing, raceMiss{a.p, a.err})
		}
	}
	answered := 0
	for answered < out.asked || len(paid) > 0 {
		if answered == out.asked {
			askPaid()
			continue
		}
		select {
		case <-ctx.Done():
			// Keep the refusals that already arrived: the next read of this
			// article must not ask those providers again.
			for {
				select {
				case a := <-answers:
					note(a)
					continue
				default:
				}
				return out
			}
		case <-head.C:
			if len(paid) > 0 {
				askPaid()
			}
		case a := <-answers:
			answered++
			note(a)
		}
		mu.Lock()
		over := winner != nil && (out.winner != nil || slices.Contains(out.present, winner))
		if expired {
			paid = nil
		}
		mu.Unlock()
		if over {
			break // the winner delivered or failed
		}
	}
	if debuggate.Enabled(ctx, f.log) {
		f.log.Debug("usenet: startup body race",
			"asked", out.asked,
			"missing", len(out.missing),
			"undecided", out.asked-len(out.missing)-len(out.present),
			"served", out.winner != nil,
			"duration", time.Since(started),
		)
	}
	return out
}

// raceBody asks p for one article on a connection of its own. begin is called
// when p starts sending and reports whether this body is wanted. An unwanted
// body is read to its end on an unmetered account, which keeps the
// connection, and cut off on a paid one.
func (f *Fetcher) raceBody(ctx context.Context, cancel context.CancelFunc, p *pool, id string, groups []string, prio core.Priority, begin func() bool) (*yenc.Part, error) {
	debug := debuggate.Enabled(ctx, f.log)
	start := time.Now()
	paid := p.cfg.Backfill || p.cfg.Metered
	lost, bodyStarted := false, false
	var part *yenc.Part
	var wire int64
	err := p.withConn(ctx, prio, false, 2, func(ctx context.Context, c *Conn) error {
		if p.o.UseGroup && len(groups) > 0 && !slices.Contains(groups, c.CurrentGroup()) {
			if err := c.Group(ctx, groups[0]); err != nil && !errors.Is(err, ErrNoSuchGroup) {
				return err
			}
		}
		before := c.wireBytes()
		defer func() { wire += c.wireBytes() - before }()
		if sp := core.SourceProgressFrom(ctx); sp != nil && sp.Received != nil {
			// Playback drops a source that receives nothing for a while.
			c.wireConn.onRead = sp.Received
			defer func() { c.wireConn.onRead = nil }()
		}
		br, err := c.body(ctx, id, nil, nil)
		if err != nil {
			return err
		}
		bodyStarted = true
		if lost || !begin() {
			lost = true
			c.wireConn.onRead = nil
			if paid {
				c.broken = true
				br.finish(errBodyRaceSettled)
			} else {
				_ = br.Close()
			}
			// The pool must not count this as a failure of the provider.
			cancel()
			return errBodyRaceSettled
		}
		limit := articleDecodeLimit(ctx)
		part, err = c.decodeOpen(ctx, id, br, &yenc.DecodeOptions{MaxSize: articleDecodeSize(p.o.MaxArticleSize, limit)})
		return articleDecodeError(err, p.o.MaxArticleSize, limit)
	})
	if lost {
		return nil, errBodyRaceSettled
	}
	p.statTrust.noteBodyResult(id, err, bodyStarted, ctx)
	switch {
	case err == nil:
		p.brk.success()
		p.articles.Add(1)
		err = validateArticleSlot(ctx, part)
	case errors.Is(err, ErrNoSuchArticle):
		p.bodyMisses.Add(1)
		var pe *ProtocolError
		if errors.As(err, &pe) && pe.Code == 451 {
			p.bodyTakedowns.Add(1)
		}
	}
	if debug {
		f.logBodyFetch(p, prio, part, "wire_bytes", wire, time.Since(start), 0, false, err)
	}
	if err != nil {
		return nil, err
	}
	return part, nil
}

// sharesBackbone reports whether any of pools is on p's known backbone.
func sharesBackbone(p *pool, pools []*pool) bool {
	b := p.backbone()
	return b != "" && slices.ContainsFunc(pools, func(o *pool) bool { return o.backbone() == b })
}
