package debrid

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/retryafter"
)

const (
	previewGap         = 5 * time.Second
	previewSlowGap     = 2 * time.Minute
	previewPause       = 5 * time.Minute
	previewTorBoxLimit = 120
)

// beginPreview admits just one fill. Only that fill reads or writes the
// connection and send times. Plays can report a refusal without waiting for it.
type previewPace struct {
	active atomic.Pointer[previewRequest]
	next   time.Time
	// Redirects count too. Keep enough sends for the full host limit.
	recent [previewTorBoxLimit]struct {
		host string
		at   time.Time
	}
	index    int
	services sync.Map // mediaRoute.key -> *previewHold, only after a refusal
}

type previewHold struct {
	until     atomic.Pointer[time.Time]
	slow      atomic.Bool // remains set until restart
	nextFetch time.Time   // only the fill touches this
	link      bool        // a server of plain media links, no debrid service
}

type previewRequest struct {
	key  string
	stop context.CancelFunc
}

// Parse the wire reply once. A TorBox client without an engine still
// needs the deadline for its host budget. Local refusals never enter here.
func (p *previewPace) refused(key string, resp *http.Response, now time.Time) (time.Time, bool) {
	slow := resp.StatusCode == http.StatusTooManyRequests
	after, named := retryafter.Parse(resp.Header.Get("Retry-After"), now, 0)
	if !named {
		after = previewPause
		if slow && key == config.DebridTorBox {
			after = torBoxHostCooldown
		}
	}
	until := now.Add(after)
	if p == nil || key == "" {
		return until, named
	}
	value, known := p.services.LoadOrStore(key, &previewHold{link: isLinkKey(key)})
	hold := value.(*previewHold)
	if !known && hold.link {
		defer p.forgetLinks()
	}
	if slow {
		hold.slow.Store(true)
	}
	for old := hold.until.Load(); old == nil || old.Before(until); old = hold.until.Load() {
		if hold.until.CompareAndSwap(old, &until) {
			break
		}
	}
	if active := p.active.Load(); active != nil && active.key == key {
		active.stop()
	}
	return until, named
}

func mediaRefused(resp *http.Response) bool {
	return resp != nil && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable)
}

// Only the admitted fill checks the gap. Each redirect still checks
// for a fresh refusal, a play in flight and room in the host's minute.
func (p *previewPace) nextFor(key string) time.Time {
	if next := p.slowUntil(key); next.After(p.next) {
		return next
	}
	return p.next
}

// slowUntil is when a service that has refused may be asked for the next preview.
func (p *previewPace) slowUntil(key string) time.Time {
	if value, ok := p.services.Load(key); ok {
		return value.(*previewHold).nextFetch
	}
	return time.Time{}
}

// Check before dialing and at handoff.
func (f *remoteFile) admitPreview(ctx context.Context, key, host string) error {
	e := f.e
	now := e.now()
	if f.delivery.snapshot(now).InFlight > 0 {
		return core.PreviewLoading(now)
	}
	if value, ok := e.previewPace.services.Load(key); ok {
		if until := value.(*previewHold).until.Load(); until != nil && now.Before(*until) {
			return core.ErrNotAvailable
		}
	}
	if key == config.DebridTorBox && !e.previewTorBoxQuiet(host, now) {
		return core.ErrNotAvailable
	}
	return ctx.Err()
}

// Count plays and previews together here only. A preview never pushes
// a play over the free-request threshold or joins the host queue.
func (e *Engine) previewTorBoxQuiet(host string, now time.Time) bool {
	n := e.linkPlays.recent(host, now)
	for _, r := range e.previewPace.recent {
		if r.host == host && now.Sub(r.at) < torBoxRequestWindow {
			n++
		}
	}
	b := &e.torBoxMedia
	if !b.mu.TryLock() {
		return false
	}
	defer b.mu.Unlock()
	if h := b.hosts[host]; h != nil {
		for _, r := range h.sent {
			if now.Sub(r.at) < torBoxRequestWindow {
				n++
			}
		}
	}
	return n < previewTorBoxLimit
}

func (p *previewPace) start(at time.Time, key string) {
	p.next = at.Add(previewGap)
	if value, ok := p.services.Load(key); ok && value.(*previewHold).slow.Load() {
		value.(*previewHold).nextFetch = at.Add(previewSlowGap)
	}
}

func (p *previewPace) sent(at time.Time, key, host string) {
	if key == config.DebridTorBox {
		r := &p.recent[p.index]
		r.host, r.at = host, at
		p.index = (p.index + 1) % len(p.recent)
	}
}
