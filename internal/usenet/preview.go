package usenet

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/yenc"
)

// Articles for the pictures on the seek bar, made ahead of time. Nobody waits
// for them, so they take only what is left over:
//
//   - Only an account on which an article costs nothing is asked (pool.paid),
//     also when there is no other one.
//   - One article at a time, by one BODY to one provider. Nothing is asked for
//     twice, and no other provider after a "no".
//   - It borrows a connection that is open and idle, for about the time of an
//     article, and only while another idle one and places are left for whoever
//     comes. It never dials. Nobody waits for that connection: who finds no idle one
//     dials, as always. Only a play that wants every place of the account at that
//     moment may have to wait for about the time of one article.
//   - For everybody else it is one more reader that has a place.
//   - The connection goes back as it was, idle for as long as before, so none is
//     kept open for previews.
//   - What the provider answers is told to the caller alone. Routing, breaker,
//     remembered misses and timings do not change. A provider that fails is left
//     alone by previews for a while.

const (
	// An article for a preview may take twice as long as those of the account do, but
	// at least and at most so long.
	previewTimeLeast = time.Second
	previewTimeMost  = 3 * time.Second
	// previewPause is how long previews leave an account alone after an error of
	// their own.
	previewPause = 5 * time.Minute
)

// previewReads is what the pools of a fetcher share about such reads.
type previewReads struct {
	busy atomic.Bool

	mu    sync.Mutex
	after map[providerAccount]time.Time // when a login may be asked again (loginOf)
}

func (p *pool) pausePreviews() {
	a := &p.sockets.previews
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.after == nil {
		a.after = make(map[providerAccount]time.Time)
	}
	maps.DeleteFunc(a.after, func(_ providerAccount, until time.Time) bool { return !time.Now().Before(until) })
	a.after[loginOf(p.socketOwner.account)] = time.Now().Add(previewPause)
}

func (p *pool) previewsPaused() bool {
	a := &p.sockets.previews
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Now().Before(a.after[loginOf(p.socketOwner.account)])
}

// PreviewArticle reads one article for a picture on the seek bar, if that costs
// nothing and a connection is to spare. The article is checked like any other: its
// CRC, and that it is the part asked for (core.WithArticlePartValidator). Every
// 256 KiB are first reserved with the allowance in ctx.
//
// Without an answer from a provider the error is ErrNotAvailable, with a time
// (core.SourceRetryAt) if it is only a matter of waiting for a free connection.
// ErrArticleMissing and ErrCorrupt speak of the one provider that was asked, and
// are remembered nowhere.
//
// may is asked last thing before the article is, and an error from it ends the read.
func (f *Fetcher) PreviewArticle(ctx context.Context, messageID string, groups []string, may func() error) (data []byte, article core.ArticlePart, cost core.PreviewCost, err error) {
	id, err := normalizeMessageID(messageID)
	if err != nil {
		return nil, article, cost, err
	}
	if err := ctx.Err(); err != nil {
		return nil, article, cost, err
	}
	if busy := &f.sockets.previews.busy; !busy.CompareAndSwap(false, true) {
		return nil, article, cost, core.ErrNotAvailable
	} else {
		defer busy.Store(false)
	}
	pools, loading := f.previewPools(id)
	if loading {
		return nil, article, cost, core.PreviewLoading(time.Now())
	}
	if len(pools) == 0 {
		return nil, article, cost, core.ErrNotAvailable
	}
	known := f.misses.get(id)
	pools = slices.DeleteFunc(pools, func(p *pool) bool { return slices.Contains(known, p.key) })
	if len(pools) == 0 {
		return nil, article, cost, fmt.Errorf("%s: %w", id, core.ErrArticleMissing)
	}
	err = core.ErrNotAvailable
	for _, p := range pools {
		if !p.previewsWelcome() {
			continue
		}
		c := p.borrowForPreview()
		if c == nil {
			err = core.PreviewLoading(time.Now())
			continue
		}
		start := time.Now()
		var part *yenc.Part
		part, err = f.readPreview(ctx, p, c, id, groups, may, &cost)
		if debuggate.Enabled(ctx, f.log) {
			f.log.Debug("usenet: article for a preview", "provider", providerLabel(p.cfg), "sent", cost.Requests > 0,
				"bytes", cost.Received, "duration", time.Since(start), "outcome", logredact.ErrorKind(err))
		}
		if err == nil {
			article = articlePart(part)
			article.CRCChecked = checkedArticleCRC(part)
			data = part.Data
		}
		break
	}
	return data, article, cost, err
}

// previewPools returns the accounts that may be asked for a preview, in the
// order of their tiers. loading: the article is on its way already.
func (f *Fetcher) previewPools(id string) (pools []*pool, loading bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, tier := range f.tiers {
		for _, p := range tier {
			if p.loads(id) {
				return nil, true
			}
			if f.previewMayAskLocked(p) {
				pools = append(pools, p)
			}
		}
	}
	return pools, false
}

// previewMayAskLocked is the one rule about accounts. A login that is set up
// twice, on another port perhaps, costs money if one of the two says so, also if that
// one is switched off. In a cluster the plays of the other servers are out of sight.
func (f *Fetcher) previewMayAskLocked(p *pool) bool {
	return !f.closed && f.share == nil && slices.Contains(f.pools, p) &&
		!slices.ContainsFunc(f.configured, func(cfg config.UsenetProvider) bool {
			return (cfg.Backfill || cfg.Metered) && loginOf(accountFor(cfg)) == loginOf(p.socketOwner.account)
		})
}

// loginOf leaves out the port: a provider has several for the same account.
func loginOf(a providerAccount) providerAccount {
	a.port = 0
	return a
}

// loads reports whether anybody is fetching the article here.
func (p *pool) loads(id string) bool {
	p.bodyMu.Lock()
	defer p.bodyMu.Unlock()
	for key := range p.bodyFlights {
		if key.id == id {
			return true
		}
	}
	return false
}

// previewsWelcome reports whether nothing speaks against the provider itself.
func (p *pool) previewsWelcome() bool {
	return p.articleTime() <= previewTimeMost && !p.previewsPaused() && p.brk.allow() == nil && !p.brk.silent() && p.bodyBackoff(core.PriorityPrefetch) == nil
}

// articleTime is how long an article takes here, 0 until measured. Only the first one
// that a connection was asked for counts. The time of others, asked for before it had
// arrived, includes the wait for those before them.
func (p *pool) articleTime() time.Duration {
	p.latMu.Lock()
	defer p.latMu.Unlock()
	var sum time.Duration
	n := 0
	for _, s := range p.solo {
		if s.fetch > 0 {
			sum += s.fetch
			n++
		}
	}
	return sum / time.Duration(max(n, 1))
}

// silent is askedLast without taking the turn that ends it.
func (b *breaker) silent() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.now().Before(b.silentUntil)
}

// queued reports whether a play or its read-ahead has work that no connection
// has taken yet.
func (p *pool) queued() bool {
	p.bodyMu.Lock()
	n := len(p.bodyQueue[core.PriorityLive]) + len(p.bodyQueue[core.PriorityReadahead])
	p.bodyMu.Unlock()
	waiting := p.bodyAdmission.stats().Waiting
	return n+waiting[core.PriorityLive]+waiting[core.PriorityReadahead] > 0
}

// borrowForPreview takes a place and an idle connection, or nothing if they are
// not to spare.
func (p *pool) borrowForPreview() *Conn {
	if p.brk.idleAllowed() != nil || p.queued() || !p.sem.tryAcquirePreview() {
		return nil
	}
	var c *Conn
	floor := p.idleFloor() // takes the lock of the places, which goes before this one
	p.mu.Lock()
	// The one below it is for the next who comes, so it has to be good too. A free
	// place instead would mean a dial, which the server may refuse.
	if n := len(p.idle); !p.closed && n > 1 && p.readyLocked(p.idle[n-1], floor) && p.readyLocked(p.idle[n-2], floor) {
		c = p.idle[n-1]
		p.idle[n-1] = nil
		p.idle = p.idle[:n-1]
		p.bodyWG.Add(1) // under mu: closeMode sets closed under mu before it Waits
	}
	p.mu.Unlock()
	if c == nil {
		p.sem.releasePreview()
	}
	return c
}

// readyLocked reports whether takeIdle would give this connection to a play, and
// the server has not closed it. p.mu must be held.
func (p *pool) readyLocked(c *Conn, floor int) bool {
	expired := time.Since(c.idleSince) > p.o.IdleTimeout && p.live > floor
	return !expired && !c.idlePeerClosed()
}

// putBackPreview returns a connection as it was: it has been idle for as long as
// before, so previews keep none open.
func (p *pool) putBackPreview(c *Conn) {
	defer p.bodyWG.Done()
	p.mu.Lock()
	over := c.Broken() || p.closed || p.live-p.limit.dialing > p.effectiveLocked()
	if over {
		p.live--
		p.limit.closing++
	} else {
		at := len(p.idle)
		for at > 0 && p.idle[at-1].idleSince.After(c.idleSince) {
			at--
		}
		p.idle = slices.Insert(p.idle, at, c)
		if len(p.idle) == 1 && p.idleWake != nil {
			close(p.idleWake)
			p.idleWake = make(chan struct{})
		}
	}
	p.mu.Unlock()
	p.sem.releasePreview()
	if over {
		p.finishClose(c, !c.Broken())
	}
}

// readPreview sends the one BODY and gives the connection back.
func (f *Fetcher) readPreview(ctx context.Context, p *pool, c *Conn, id string, groups []string, may func() error, cost *core.PreviewCost) (part *yenc.Part, err error) {
	defer p.putBackPreview(c)
	rctx, cancel := context.WithTimeout(ctx, min(max(2*p.articleTime(), previewTimeLeast), previewTimeMost))
	defer cancel()
	defer context.AfterFunc(p.abortCtx, cancel)()
	before := c.wireBytes()
	part, err = f.previewBody(rctx, p, c, id, groups, may, &cost.Requests)
	cost.Received = c.wireBytes() - before
	switch {
	case err == nil:
		if err = validateArticleSlot(ctx, part); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
		return part, nil
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case p.abortCtx.Err() != nil:
		return nil, core.ErrNotAvailable
	case errors.Is(err, ErrNoSuchArticle):
		return nil, fmt.Errorf("%s: %w: %w", id, core.ErrArticleMissing, err)
	case errors.Is(err, ErrCorrupt), errors.Is(err, ErrArticleDecodeLimit),
		errors.Is(err, core.ErrNotAvailable), errors.Is(err, core.ErrBudgetExhausted):
		return nil, err
	}
	p.pausePreviews()
	return nil, fmt.Errorf("%s: %w: %w", providerLabel(p.cfg), core.ErrSourceUnavailable, err)
}

func (f *Fetcher) previewBody(ctx context.Context, p *pool, c *Conn, id string, groups []string, may func() error, sent *int) (part *yenc.Part, err error) {
	// The settings may have changed since the account was chosen.
	still := func() error {
		f.mu.RLock()
		ok := f.previewMayAskLocked(p)
		f.mu.RUnlock()
		if !ok {
			return core.ErrNotAvailable
		}
		return may()
	}
	err = p.readMeteredBody(ctx, c, func() (err error) {
		if err := still(); err != nil {
			return err
		}
		c.uses++
		if p.o.UseGroup && len(groups) > 0 && !slices.Contains(groups, c.CurrentGroup()) {
			if err := c.Group(ctx, groups[0]); err != nil && !errors.Is(err, ErrNoSuchGroup) {
				return err
			}
			if err := still(); err != nil {
				return err
			}
		}
		*sent++
		limit := articleDecodeLimit(ctx)
		// Not BodyDecode: that one reads on for a while when its time is over.
		part, err = c.bodyDecode(ctx, id, &yenc.DecodeOptions{MaxSize: articleDecodeSize(p.o.MaxArticleSize, limit)}, nil, nil)
		return articleDecodeError(err, p.o.MaxArticleSize, limit)
	})
	return part, err
}
