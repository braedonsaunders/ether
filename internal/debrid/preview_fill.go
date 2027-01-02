package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/httpclient"
)

// A preview fills only the disk share. It stays out of rangeGet, which
// renews links, retries, and records failures against the play. No play
// waits for its blocks or its connection.

const (
	// So many places stay with the plays: a play can send one more request, and a hedge.
	previewRoom = 2
	// The cache takes a preview only while it has free room, and that moves while a play
	// writes. A block is offered so often before it is given up.
	previewStoreTries = 8
	previewStoreWait  = 250 * time.Millisecond
)

// previewGivesWay cancels the fill without waiting for cleanup. rangeGet
// signals before each attempt can pause or queue, including retries and
// direct links. admitProviderRequest catches hedges and edge probes before
// their first wait. They can start after the original range signaled.
func (e *Engine) previewGivesWay() {
	if active := e.previewPace.active.Load(); active != nil {
		active.stop()
	}
}

type previewRequestKey struct{}

// net/http detaches the dial from cancellation for connection reuse.
// A preview never reuses it. End even a proxy or TLS handshake with the request.
func (e *Engine) wrapPreviewDial(next dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		request := ctx.Value(previewRequestKey{}).(context.Context)
		conn, err := next(request, network, addr)
		if err == nil {
			context.AfterFunc(request, func() { conn.Close() })
		}
		return conn, err
	}
}

// beginPreview takes the only place for such requests. The context ends with the source,
// and when a play wants something. done is nil without a place.
func (s *httpSource) beginPreview(ctx context.Context) (_ context.Context, done func()) {
	e := s.f.e
	key := s.PreviewService()
	e.mu.Lock()
	defer e.mu.Unlock()
	ctx, stop := context.WithCancel(ctx)
	if e.closed || s.ctx.Err() != nil || !e.previewPace.active.CompareAndSwap(nil, &previewRequest{key, stop}) {
		stop()
		return nil, nil
	}
	e.wg.Add(1)
	unbind := context.AfterFunc(s.ctx, stop)
	return ctx, func() {
		unbind()
		stop()
		e.previewPace.active.Store(nil)
		e.wg.Done()
	}
}

// previewCache is a disk cache with a share for previews and an index of what it holds.
type previewCache interface {
	core.SegmentPreviewCache
	core.HeldSegments
	CheckPreviewSegment(id string, segment int, tag [8]byte, size int64) error
}

// FillPreview implements core.PreviewFiller.
func (s *httpSource) FillPreview(ctx context.Context, off, length int64) (cost core.PreviewCost, err error) {
	f, e := s.f, s.f.e
	share, ok := e.cache.(previewCache)
	if !ok || e.passThrough() || off < 0 || off >= f.size || length <= 0 {
		return cost, core.ErrNotAvailable
	}
	ctx, done := s.beginPreview(ctx)
	if done == nil {
		return cost, core.ErrNotAvailable
	}
	defer done()
	// The first connection attempt sets the pace for the next fill. Leave the
	// worker free to decode held frames during the gap.
	if next := e.previewPace.nextFor(s.PreviewService()); e.now().Before(next) {
		return cost, core.PreviewGapUntil(next)
	}
	length = min(length, f.size-off)
	// Check the entire mark before sending even the first missing run.
	for i := off / e.block; i*e.block < off+length; i++ {
		if err := ctx.Err(); err != nil {
			return cost, err
		}
		if err := share.CheckPreviewSegment(f.id, f.segment(i), f.tag, int64(len(f.tag))+f.blockLen(i)); err != nil {
			return cost, err
		}
	}
	first, end, err := f.missingRun(ctx, share, off, length)
	if err != nil || first == end {
		return cost, err
	}
	link, gen, ok := f.previewLink()
	if !ok || !e.previewPlace(link.Provider, link.URL) {
		return cost, core.ErrNotAvailable
	}
	from, to := first*e.block, min(end*e.block, f.size)
	if err := ctx.Err(); err != nil {
		return cost, err
	}
	ctx = context.WithValue(ctx, fetchModeKey{}, fetchPreview)
	body, err := f.askForPreview(ctx, link, gen, from, to-1, &cost)
	if err != nil {
		return cost, err
	}
	defer body.Close()
	traffic := &e.rangeTraffic[fetchPreview]
	defer func() {
		// The totals say what this server loaded, whatever for.
		e.stats.bytes.Add(cost.Received)
		e.stats.addProviderBytes(link.Provider, cost.Received)
		e.logRangeTraffic(ctx, fetchPreview)
	}()
	buf := make([]byte, min(e.block, to-from))
	for idx := first; idx < end; idx++ {
		if err := ctx.Err(); err != nil {
			return cost, err
		}
		if _, now, ok := f.previewLink(); !ok || now != gen {
			return cost, core.ErrNotAvailable
		}
		data := buf[:f.blockLen(idx)]
		n, err := io.ReadFull(body, data)
		cost.Received += int64(n)
		if err == nil {
			err = f.storePreview(ctx, share, idx, data)
		} else {
			err = fmt.Errorf("debrid: preview of %s: %w: %w", f.name(), core.ErrSourceUnavailable, sanitize(err))
		}
		if err == nil {
			traffic.delivered.Add(int64(n))
			continue
		}
		traffic.discarded.Add(int64(n))
		if ctx.Err() != nil && !errors.Is(err, core.ErrPreviewFull) {
			return cost, ctx.Err()
		}
		if !errors.Is(err, core.ErrPreviewTaken) {
			return cost, err
		}
		if !share.HasIndexedSegment(f.id, f.segment(idx)) {
			return cost, core.ErrNotAvailable
		}
	}
	return cost, ctx.Err()
}

// missingRun returns the first blocks in a row, end not included, that are neither here
// nor on their way to a play. It goes by the index of the disk alone, as HeldFrom does: a
// look at the disk holds the block's lock, and a play's write and read would wait for it.
func (f *remoteFile) missingRun(ctx context.Context, disk core.HeldSegments, off, length int64) (first, end int64, err error) {
	for idx := off / f.e.block; idx*f.e.block < off+length; idx++ {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		f.bmu.Lock()
		here := f.flights[idx] != nil || f.heldBlockLocked(idx) != nil
		f.bmu.Unlock()
		switch {
		case here || disk.HasIndexedSegment(f.id, f.segment(idx)):
			if first != end {
				return first, end, nil
			}
		case first == end:
			first, end = idx, idx+1
		default:
			end++
		}
	}
	return first, end, nil
}

// A play can fetch previews only from a provider account on a standalone server.
func (svc *Service) previewAccount(p Payload) *entry {
	if svc == nil || svc.clusterNode() != nil || p.IsDirect() || p.IsPluginProvider() || p.isCompressedZip() {
		return nil
	}
	return svc.entryByID(p.Provider)
}

// previewLink is the link of the file if a preview may use it now. It asks nobody and
// changes nothing: a link that has to be renewed is left to a play. In a cluster the
// plays on the other servers are out of sight.
func (f *remoteFile) previewLink() (p Payload, gen int, ok bool) {
	svc := f.e.svc
	p, gen, expired := f.linkSnapshot()
	account := svc.previewAccount(p)
	if account == nil || p.URL == "" {
		return p, gen, false
	}
	f.mu.Lock()
	refused := f.previewRefused == gen
	f.mu.Unlock()
	if expired || refused || svc.expired(p) || !f.currentTorBoxLink(p) || !svc.safeProviderPayloadLinks(p) {
		return p, gen, false
	}
	return p, gen, account.blocked(f.e.now()) == nil &&
		f.checkMediaPause(p.Provider, p.URL) == nil && f.e.previewHost(p.Provider, p.URL)
}

// previewHost reports that nothing speaks against the host of raw: no pause of any kind,
// and connections to it work.
func (e *Engine) previewHost(provider, raw string) bool {
	return e.checkMediaPause(provider, raw) == nil && e.checkBackgroundMediaPause(provider, raw) == nil &&
		!e.torBoxHostPaused(provider, raw) && !e.backoff.down(urlHost(raw))
}

// previewPlace reports that the plays keep their places beside one more request to the
// host of raw.
func (e *Engine) previewPlace(provider, raw string) bool {
	addr := dialAddr(raw)
	return addr != "" && e.gate.leavesRoom(addr) && e.mediaGate.leavesRoom(mediaBudget) &&
		e.limit.leavesRoom(addr) && e.providerMedia.leavesRoom(e.mediaRoute(provider))
}

// previewTransport sees each checked hop, including the first one. Each
// has a fresh connection. Reserve the whole run before handing it over.
// Release only a reservation that never became a request. A write still
// in progress when a play cuts in counts, even if it later fails.
type previewTransport struct {
	file  *remoteFile
	from  int64
	gen   int
	next  http.RoundTripper
	cost  *core.PreviewCost
	bytes int64
}

func (t *previewTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	route, _ := ctx.Value(providerMediaKey{}).(mediaRoute)
	f := t.file
	host := torBoxMediaHostKey(req.URL)
	first := t.cost.Requests == 0
	if err := f.admitPreview(ctx, route.key, host); err != nil {
		return nil, err
	}
	share := f.e.cache.(previewCache)
	blocks := (t.bytes-1)/f.e.block + 1
	// A play may have taken some pieces. Never alter a checked Range.
	if !first {
		link, gen, ok := f.previewLink()
		if !ok || gen != t.gen || !f.e.previewHost(link.Provider, req.URL.String()) || !f.e.previewPlace(link.Provider, req.URL.String()) {
			return nil, core.ErrNotAvailable
		}
		start, end, err := f.missingRun(ctx, share, t.from, t.bytes)
		if err != nil {
			return nil, err
		}
		if start*f.e.block != t.from || end-start != blocks {
			return nil, core.ErrNotAvailable
		}
	}
	if err := share.PreviewRoom(f.id, f.tag, t.bytes+blocks*int64(len(f.tag))); err != nil {
		return nil, err
	}
	settle, err := core.ReserveBackground(ctx, "bytes", route.key, t.bytes)
	if err != nil {
		return nil, err
	}
	var sent atomic.Pointer[time.Time]
	var denied atomic.Pointer[error]
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if err := f.admitPreview(req.Context(), route.key, host); err != nil {
				denied.Store(&err)
				if info.Conn != nil {
					info.Conn.Close()
				}
				return
			}
			now := f.e.now()
			sent.Store(&now)
		},
	})
	if first {
		f.e.previewPace.start(f.e.now(), route.key)
	}
	resp, err := t.next.RoundTrip(req.WithContext(ctx))
	if at := sent.Load(); at != nil {
		f.e.previewPace.sent(*at, route.key, host)
		f.e.noteMediaRequest(req)
		t.cost.Requests++
		t.cost.Asked += t.bytes
		settle(t.bytes)
	} else {
		settle(0)
		if refusal := denied.Load(); refusal != nil {
			if resp != nil {
				resp.Body.Close()
			}
			return nil, *refusal
		}
	}
	return resp, err
}

// askForPreview asks for the file's bytes from first to last. An answer
// that says something about the link itself keeps previews away from it. What a service
// says about its load is told to the caller. No play hears of either.
func (f *remoteFile) askForPreview(ctx context.Context, link Payload, gen int, first, last int64, cost *core.PreviewCost) (io.ReadCloser, error) {
	e := f.e
	ctx = core.WithReadOrigin(ctx, "preview.fill", "thumbnails ahead of time")
	ctx = e.svc.withProviderLinkDNS(e.providerMediaContext(ctx, link.Provider, link.URL), link, link.URL)
	ctx = context.WithValue(ctx, videoRangeKey{}, true) // a page instead of the film is an error
	start, end, size := link.wireRange(first, last)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("debrid: bad media URL: %w", core.ErrSourceUnavailable)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	req.Header.Set("User-Agent", httpclient.UserAgent())
	notNow := false // the link leads to a host that has no place at the moment
	client := checkedHops(e.previewClient, link.OnReplayEdge, func(raw string) bool {
		notNow = !e.previewHost(link.Provider, raw) || !e.previewPlace(link.Provider, raw)
		return !notNow
	})
	client.Transport = &previewTransport{file: f, from: first, gen: gen, next: client.Transport, cost: cost, bytes: last - first + 1}
	request, stop := context.WithCancel(ctx)
	request = context.WithValue(request, previewRequestKey{}, request)
	resp, err := e.doMediaRequest(client, req.WithContext(request))
	if err != nil {
		stop()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if retry, ok := errors.AsType[core.PreviewGapUntil](err); ok {
			return nil, retry
		}
		for _, refusal := range []error{core.ErrNotAvailable, core.ErrPreviewBusy, core.ErrPreviewFull, core.ErrBudgetExhausted} {
			if errors.Is(err, refusal) {
				return nil, refusal
			}
		}
		return nil, fmt.Errorf("debrid: media request: %w: %w", core.ErrSourceUnavailable, err)
	}
	status := resp.StatusCode
	if status == http.StatusPartialContent {
		if err = checkPartialResponse(resp, start, end, size); err == nil {
			return newStallBody(resp.Body, e.stall, stop, func() {}), nil
		}
	}
	resp.Body.Close()
	stop()
	switch {
	case status/100 == 3 && notNow:
		return nil, core.ErrNotAvailable
	case mediaRefused(resp):
		return nil, e.previewThrottle(link.Provider, resp)
	case status >= 500 || status == http.StatusNoContent:
		return nil, fmt.Errorf("debrid: HTTP %d: %w", status, core.ErrSourceUnavailable)
	}
	f.mu.Lock()
	f.previewRefused = gen
	f.mu.Unlock()
	if err == nil {
		err = fmt.Errorf("debrid: HTTP %d: %w", status, core.ErrSourceUnavailable)
	}
	return nil, err
}

// previewThrottle is the error for a service that wants to be left alone, with its time
// if there is one.
func (e *Engine) previewThrottle(provider string, resp *http.Response) error {
	route := e.mediaRoute(provider)
	until, named := e.previewPace.refused(route.key, resp, e.now())
	if resp.StatusCode == http.StatusTooManyRequests {
		refusal := &core.DebridThrottleError{Provider: route.name}
		if named {
			refusal.Until = until
		} else if route.key == config.DebridTorBox {
			refusal.Until, refusal.Assumed = until, true
		}
		return fmt.Errorf("debrid: HTTP 429: %w: %w", core.ErrSourceUnavailable, refusal)
	}
	err := fmt.Errorf("debrid: HTTP %d: %w: %w", resp.StatusCode, core.ErrSourceUnavailable, core.ErrPreviewRefused)
	if named {
		return &core.SourceCooldownError{Account: route.name, Until: until, Cause: err}
	}
	return err
}

// storePreview puts a block into the cache's share for previews. Its place may be taken:
// by the same block from a play, by one of another file of the pack, which the held read
// tells apart, or by one that the index doesn't vouch for since the server started. No
// held read gets the last kind, so the picture can't be made.
func (f *remoteFile) storePreview(ctx context.Context, share previewCache, idx int64, data []byte) error {
	// The whole block arrived. Let the offer finish even when a play
	// cuts in, but never wait or try again after cancellation.
	offer := context.WithoutCancel(ctx)
	for try := 1; ; try++ {
		err := share.PutPreviewParts(offer, f.id, f.segment(idx), f.tag, f.tag[:], data)
		if !errors.Is(err, core.ErrPreviewBusy) || try == previewStoreTries || ctx.Err() != nil {
			return err
		}
		if err := sleep(ctx, f.e.previewWait); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// DeliveredToPlay implements core.PreviewFiller. The cache knows which blocks were
// fetched for previews, and gives each back once.
func (s *httpSource) DeliveredToPlay(off, length int64) {
	f := s.f
	share, ok := f.e.cache.(core.SegmentPreviewCache)
	if !ok || length <= 0 {
		return
	}
	for idx := off / f.e.block; idx*f.e.block < off+length; idx++ {
		share.PromotePreview(f.id, f.segment(idx), f.tag)
	}
}
