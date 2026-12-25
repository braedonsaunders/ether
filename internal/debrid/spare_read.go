package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/retryafter"
)

// Spare reads: single requests beside a play that nobody waits for. They do not
// go through the engine's blocks, because a block has retries, new links, other
// hosts and pauses, all of which belong to the film somebody watches. What a
// spare read meets is kept here, and only spare reads go by it.

const (
	spareTimeout = 20 * time.Second
	sparePause   = 5 * time.Minute // after any failure, unless the service names more
	// Nobody waits for a spare read, so it keeps to a longer time than a play would.
	sparePauseLimit = 24 * time.Hour
	// TorBox shuts everybody out for an hour after too many requests. Spare
	// reads leave more than half of what it allows to plays and other programs.
	spareTorBoxRequests = 120
)

type spareReadKey struct{}

// isSpareRead reports a request whose outcome must not be noted where a play
// would go by it.
func isSpareRead(ctx context.Context) bool { return ctx.Value(spareReadKey{}) == true }

type spareReads struct {
	mu    sync.Mutex
	until map[string]time.Time // by mediaRoute key
}

func (r *spareReads) paused(key string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return now.Before(r.until[key])
}

func (r *spareReads) pause(key string, until time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.until == nil {
		r.until = make(map[string]time.Time)
	}
	if until.After(r.until[key]) {
		r.until[key] = until
	}
}

// spareLink is the link of the file if a spare read may use it now. It changes
// nothing and asks nobody: a link that has to be renewed is left to a play.
func (f *remoteFile) spareLink() (Payload, bool) {
	p, _, expired := f.linkSnapshot()
	if expired || p.URL == "" || p.IsDirect() || p.IsPluginProvider() || f.e.svc == nil {
		return p, false
	}
	account := f.e.svc.entryByID(p.Provider)
	if account == nil || account.blocked(f.e.now()) != nil || f.e.svc.expired(p) || !f.currentTorBoxLink(p) || !f.e.svc.safeProviderPayloadLinks(p) {
		return p, false
	}
	return p, f.e.spareHost(p.Provider, p.URL) && f.checkMediaPause(p.Provider, p.URL) == nil
}

// spareHost reports that nothing speaks against a spare read from the host of
// raw: no pause of any kind, no trouble with the connections to it. A host that
// is down to one connection has none to spare anyway.
func (e *Engine) spareHost(provider, raw string) bool {
	return !e.spare.paused(e.mediaRoute(provider).key, e.now()) &&
		e.checkMediaPause(provider, raw) == nil && e.checkBackgroundMediaPause(provider, raw) == nil &&
		!e.torBoxHostPaused(provider, raw) && !e.backoff.troubled(urlHost(raw)) &&
		e.torBoxMedia.lately(raw) < spareTorBoxRequests
}

// SpareReady implements core.SpareReader.
func (s *httpSource) SpareReady() bool {
	link, ok := s.f.spareLink()
	return ok && s.f.e.mediaGate.spare(mediaBudget) && s.f.e.gate.spare(dialAddr(link.URL))
}

// ReadSpareContext implements core.SpareReader.
func (s *httpSource) ReadSpareContext(ctx context.Context, p []byte, off int64) error {
	f, e := s.f, s.f.e
	if off < 0 || len(p) == 0 || off+int64(len(p)) > f.size {
		return core.ErrNotAvailable
	}
	link, ok := f.spareLink()
	if !ok {
		return core.ErrNotAvailable
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, spareTimeout)
	defer cancel()
	var gaveWay atomic.Bool
	yield := func() { gaveWay.Store(true); cancel() }
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	take := func(g *hostGate, addr string) bool {
		release, ok := g.trySpare(addr, yield)
		if ok {
			releases = append(releases, release)
		}
		return ok
	}
	admitted := map[string]bool{}
	admit := func(raw string) bool {
		addr := dialAddr(raw)
		if admitted[addr] {
			return true
		}
		admitted[addr] = addr != "" && e.spareHost(link.Provider, raw) && take(e.gate, addr)
		if !admitted[addr] {
			gaveWay.Store(true) // so the refused redirect is no failure
		}
		return admitted[addr]
	}
	if !take(e.mediaGate, mediaBudget) || !admit(link.URL) {
		return core.ErrNotAvailable
	}
	rctx := core.WithUnattendedMedia(core.WithReadOrigin(ctx, "preview.spare", "thumbnails of the whole film"))
	rctx = e.svc.withProviderLinkDNS(e.providerMediaContext(rctx, link.Provider, link.URL), link, link.URL)
	rctx = context.WithValue(rctx, spareReadKey{}, true)
	rctx = context.WithValue(rctx, speedDialKey{}, true) // a free connection or none
	rctx = context.WithValue(rctx, fetchModeKey{}, fetchSpare)
	rctx = context.WithValue(rctx, videoRangeKey{}, true) // a page instead of the film is an error
	start, end, size := link.wireRange(off, off+int64(len(p))-1)
	resp, _, err := e.send(rctx, e.spareClient(link.OnReplayEdge, admit), link.URL, start, end, nil)
	if errors.Is(err, errSpeedDialBusy) {
		return core.ErrNotAvailable
	}
	var named time.Time
	if err == nil {
		named, err = readSpareBody(resp, p, start, end, size, e.stall, cancel, e.now())
	} else if refused := (*torBoxHostThrottle)(nil); errors.As(err, &refused) {
		named = refused.until
	}
	if err != nil && (gaveWay.Load() || parent.Err() != nil) {
		return context.Canceled // it was stopped from here, which says nothing about the service
	}
	if err != nil {
		until := e.now().Add(sparePause)
		if named.After(until) {
			until = named
		}
		e.spare.pause(e.mediaRoute(link.Provider).key, until)
	}
	return err
}

// readSpareBody fills p from the answer if it is the range that was asked for.
// Else it returns until when the service wants to be left alone, if it says so.
func readSpareBody(resp *http.Response, p []byte, start, end, size int64, stall time.Duration, stop context.CancelFunc, now time.Time) (named time.Time, err error) {
	body := newStallBody(resp.Body, stall, stop, func() {})
	defer body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		if after, ok := retryafter.Parse(resp.Header.Get("Retry-After"), now, sparePauseLimit); ok {
			named = now.Add(after)
		}
		return named, fmt.Errorf("debrid: HTTP %d: %w", resp.StatusCode, core.ErrSourceUnavailable)
	}
	if err := checkPartialResponse(resp, start, end, size); err != nil {
		return named, err
	}
	_, err = io.ReadFull(body, p)
	return named, err
}
