package debrid

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/retryafter"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// Spare reads: single requests beside a play that nobody waits for. A spare
// read shares nothing with a play that outlives it or that a play waits for.
// It has a connection of its own, which is closed at its end; it begins only
// where a play could open more connections beside it; and it ends before any
// other media request goes on. It does not go through the engine's blocks: a
// block has retries, new links, other hosts and pauses, all of which belong to
// the film somebody watches. What a spare read meets is kept here, and only
// spare reads go by it.

const (
	spareTimeout = 20 * time.Second
	spareWatch   = 100 * time.Millisecond // between two looks whether a read in work may go on
	sparePause   = 5 * time.Minute        // after the service has said no, unless it names more
	spareRetry   = 30 * time.Second       // after any other failure, twice as long after each up to sparePause
	// Nobody waits for a spare read, so it keeps to a longer time than a play would.
	sparePauseLimit = 24 * time.Hour
	// So many places stay with the plays beside a spare read: a play can send
	// one more request, and a hedge.
	spareRoom = 2
	// TorBox shuts everybody out for an hour after 300 requests in a minute.
	// Plays send 270 at most, and only below this number a spare read begins.
	spareTorBoxRequests = 120
)

type spareReads struct {
	client *http.Client

	active atomic.Pointer[spareLease] // there is one at a time

	mu     sync.Mutex
	pauses map[string]sparePauses // by mediaRoute key
}

type sparePauses struct {
	until time.Time
	last  time.Duration // since the latest good read
}

type spareReadKey struct{}

// isSpareRead reports a request that plays share nothing with.
func isSpareRead(ctx context.Context) bool {
	return ctx.Value(spareReadKey{}) != nil
}

func (r *spareReads) paused(key string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return now.Before(r.pauses[key].until)
}

// failed keeps spare reads away for a while. no is how long the service itself
// wants to be left alone, 0 when the read failed in another way.
func (r *spareReads) failed(key string, now time.Time, no time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pauses == nil {
		r.pauses = make(map[string]sparePauses)
	}
	p := r.pauses[key]
	if no == 0 {
		p.last = min(max(2*p.last, spareRetry), sparePause)
	}
	p.until = now.Add(max(no, p.last))
	r.pauses[key] = p
}

func (r *spareReads) served(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.pauses, key)
}

func (r *spareReads) begin(stop context.CancelFunc) *spareLease {
	l := &spareLease{ends: []func(){stop}}
	if !r.active.CompareAndSwap(nil, l) {
		return nil
	}
	return l
}

func (r *spareReads) finish(l *spareLease) {
	l.end()
	r.active.Store(nil)
}

// giveWay ends the read in work. When it returns, its connection is closed, and
// nothing of the read is or will be counted.
func (r *spareReads) giveWay() {
	if l := r.active.Load(); l != nil {
		l.end()
	}
}

// playTransport is around every transport but that of spare reads, so that each
// request and each hop of one ends the spare read before it goes out.
type playTransport struct {
	next    http.RoundTripper
	giveWay func()
}

func endsSpare(hc *http.Client, giveWay func()) *http.Client {
	client := *hc
	client.Transport = playTransport{cmp.Or(hc.Transport, defaultMediaTransport), giveWay}
	return &client
}

func (t playTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.giveWay()
	return t.next.RoundTrip(req)
}

// CloseIdleConnections is what http.Client looks for.
func (t playTransport) CloseIdleConnections() {
	if next, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		next.CloseIdleConnections()
	}
}

// spareLease is what one read holds.
type spareLease struct {
	sent atomic.Bool // the service has a request

	mu   sync.Mutex
	over bool
	ends []func()
}

// take keeps what get returns until the end. Between the two nothing can end
// the lease.
func (l *spareLease) take(get func() (release func(), ok bool)) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.over {
		return nil, false
	}
	if release, ok = get(); ok {
		l.ends = append(l.ends, release)
	}
	return release, ok
}

// keep has done called at the end, or at once if that has come.
func (l *spareLease) keep(done func()) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.over {
		done()
		return false
	}
	l.ends = append(l.ends, done)
	return true
}

func (l *spareLease) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.over = true
	for _, done := range l.ends {
		done()
	}
	l.ends = nil
}

type spareConn struct {
	net.Conn
	release func()
}

func (c spareConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}

// dialSpare opens the connection of a spare read. Its place is looked for and
// taken in one step, and given back when the connection closes.
func (e *Engine) dialSpare(next dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		l, _ := ctx.Value(spareReadKey{}).(*spareLease)
		if l == nil {
			return nil, errSpeedDialBusy
		}
		route, _ := ctx.Value(providerMediaKey{}).(mediaRoute)
		release, ok := l.take(func() (func(), bool) { return e.spareSlot(safefetch.OriginalDialAddress(ctx, addr), route, true) })
		if !ok {
			l.end()
			return nil, errSpeedDialBusy
		}
		// The transport may go on with a dial whose request has ended.
		ctx, cancel := context.WithCancel(ctx)
		if !l.keep(cancel) {
			return nil, context.Canceled
		}
		conn, err := next(ctx, network, addr)
		if err != nil {
			cancel()
			release()
			return nil, err
		}
		conn = spareConn{conn, release}
		if !l.keep(func() { conn.Close() }) {
			return nil, context.Canceled
		}
		return conn, nil
	}
}

// spareSlot reports whether there is a place for one connection to addr, and
// with take takes it.
func (e *Engine) spareSlot(addr string, route mediaRoute, take bool) (release func(), ok bool) {
	var host, provider func()
	ok = e.gate.spare(addr, func() bool {
		if host, ok = e.limit.spare(addr, take); !ok {
			return false
		}
		if provider, ok = e.providerMedia.spare(route, take); !ok {
			host()
		}
		return ok
	})
	if !ok {
		return nil, false
	}
	return sync.OnceFunc(func() { host(); provider() }), true
}

// spareLink is the link of the file if a spare read may use it now. It changes
// nothing and asks nobody: a link that has to be renewed is left to a play.
func (f *remoteFile) spareLink() (Payload, bool) {
	p, _, expired := f.linkSnapshot()
	if !f.givesSpare(p) || expired || p.URL == "" {
		return p, false
	}
	if f.e.svc.expired(p) || !f.currentTorBoxLink(p) || !f.e.svc.safeProviderPayloadLinks(p) {
		return p, false
	}
	return p, f.undisturbed(p)
}

// givesSpare reports that spare reads can ever serve the film. In a cluster the
// plays on the other servers are out of sight.
func (f *remoteFile) givesSpare(p Payload) bool {
	return f.e.svc != nil && f.e.svc.clusterNode() == nil && !p.IsDirect() && !p.IsPluginProvider() && !p.isCompressedZip()
}

// undisturbed reports that nothing pauses the account, the host or the file.
func (f *remoteFile) undisturbed(p Payload) bool {
	account := f.e.svc.entryByID(p.Provider)
	return account != nil && account.blocked(f.e.now()) == nil && f.e.spareHost(p.Provider, p.URL) && f.checkMediaPause(p.Provider, p.URL) == nil
}

// spareHost reports that nothing speaks against a spare read from the host of
// raw: no pause of any kind, no trouble with the connections to it.
func (e *Engine) spareHost(provider, raw string) bool {
	return !e.spare.paused(e.mediaRoute(provider).key, e.now()) &&
		e.checkMediaPause(provider, raw) == nil && e.checkBackgroundMediaPause(provider, raw) == nil &&
		!e.torBoxHostPaused(provider, raw) && !e.backoff.troubled(urlHost(raw))
}

// spareRoomAt reports that a request to the host of raw would find its place.
func (e *Engine) spareRoomAt(provider, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || e.torBoxMedia.lately(torBoxMediaHostKey(u)) >= spareTorBoxRequests {
		return false
	}
	_, ok := e.spareSlot(dialAddr(raw), e.mediaRoute(provider), false)
	return ok
}

// SpareService implements core.SpareReader.
func (s *httpSource) SpareService() string {
	link, _, _ := s.f.linkSnapshot()
	return s.f.e.mediaRoute(link.Provider).key
}

// SpareReady implements core.SpareReader.
func (s *httpSource) SpareReady() (now, ever bool) {
	link, ok := s.f.spareLink()
	return ok && s.ctx.Err() == nil && s.f.e.spare.active.Load() == nil && s.f.e.spareRoomAt(link.Provider, link.URL), s.f.givesSpare(link)
}

// ReadSpareContext implements core.SpareReader.
func (s *httpSource) ReadSpareContext(ctx context.Context, p []byte, off int64) error {
	f, e := s.f, s.f.e
	if off < 0 || len(p) == 0 || off+int64(len(p)) > f.size {
		return core.ErrNotAvailable
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return core.ErrNotAvailable
	}
	e.wg.Add(1)
	e.mu.Unlock()
	defer e.wg.Done()
	ctx, cancel := context.WithTimeout(ctx, spareTimeout)
	defer cancel()
	lease := e.spare.begin(cancel)
	if lease == nil {
		return core.ErrNotAvailable
	}
	defer e.spare.finish(lease)
	// It ends with the film, and so with the engine.
	defer context.AfterFunc(s.ctx, lease.end)()
	if s.ctx.Err() != nil {
		return core.ErrNotAvailable
	}
	link, ok := f.spareLink()
	if !ok || !e.spareRoomAt(link.Provider, link.URL) {
		return core.ErrNotAvailable
	}
	watched := make(chan struct{})
	defer func() { cancel(); <-watched }()
	go func() {
		defer close(watched)
		tick := time.NewTicker(spareWatch)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if !f.undisturbed(link) {
					lease.end()
					return
				}
			}
		}
	}()
	service := e.mediaRoute(link.Provider).key
	no, err := e.fetchSpare(ctx, lease, link, p, off)
	if err == nil {
		e.spare.served(service)
		return nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		// It was stopped from here, which says nothing about the service.
		if lease.sent.Load() {
			return context.Canceled
		}
		return core.ErrNotAvailable
	}
	e.spare.failed(service, e.now(), no)
	return err
}

// hopTransport tells of each request before it goes out.
type hopTransport struct {
	next http.RoundTripper
	tell func(*http.Request)
}

func (t hopTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.tell(req)
	return t.next.RoundTrip(req)
}

// fetchSpare sends the one request. With an error it returns how long the
// service wants to be left alone, 0 if it did not say no.
func (e *Engine) fetchSpare(ctx context.Context, lease *spareLease, link Payload, p []byte, off int64) (no time.Duration, err error) {
	ctx = core.WithUnattendedMedia(core.WithReadOrigin(ctx, "preview.spare", "thumbnails of the whole film"))
	ctx = e.svc.withProviderLinkDNS(e.providerMediaContext(ctx, link.Provider, link.URL), link, link.URL)
	ctx = context.WithValue(ctx, spareReadKey{}, lease)
	ctx = context.WithValue(ctx, fetchModeKey{}, fetchSpare)
	ctx = context.WithValue(ctx, videoRangeKey{}, true) // a page instead of the film is an error
	torBox := e.mediaRoute(link.Provider).key == config.DebridTorBox
	start, end, size := link.wireRange(off, off+int64(len(p))-1)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL, nil)
	if err != nil {
		return no, fmt.Errorf("debrid: bad media URL: %w", core.ErrSourceUnavailable)
	}
	var hop *http.Request // the latest, as redirects make more
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		lease.sent.Store(true)
		if torBox {
			e.torBoxMedia.noteSpare(torBoxMediaHostKey(hop.URL), hop)
		}
	}}))
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	req.Header.Set("User-Agent", httpclient.UserAgent())
	// A redirect to a host that has no room or trouble is a failure like another:
	// the link may lead there each time.
	client := checkedHops(e.spare.client, link.OnReplayEdge, func(raw string) bool {
		return e.spareHost(link.Provider, raw) && e.spareRoomAt(link.Provider, raw)
	})
	client.Transport = hopTransport{client.Transport, func(req *http.Request) { hop = req }}
	resp, err := e.doMediaRequest(client, req)
	if err != nil {
		return no, fmt.Errorf("debrid: media request: %w: %w", core.ErrSourceUnavailable, err)
	}
	body := newStallBody(resp.Body, e.stall, func() { resp.Body.Close() }, func() {})
	defer body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		after, named := retryafter.Parse(resp.Header.Get("Retry-After"), e.now(), sparePauseLimit)
		switch {
		case named:
			no = max(after, sparePause)
		case torBox && resp.StatusCode == http.StatusTooManyRequests:
			no = torBoxHostCooldown
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
			no = sparePause
		}
		return no, fmt.Errorf("debrid: HTTP %d: %w", resp.StatusCode, core.ErrSourceUnavailable)
	}
	if err := checkPartialResponse(resp, start, end, size); err != nil {
		return no, err
	}
	n, err := io.ReadFull(body, p)
	e.stats.bytes.Add(int64(n))
	e.stats.addProviderBytes(link.Provider, int64(n))
	return no, err
}
