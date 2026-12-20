package debrid

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/retryafter"
)

const (
	// 240 requests per minute leaves room below the measured limit of 300.
	torBoxRequestGap = 250 * time.Millisecond
	// A request-rate lockout was observed to last 60–67 minutes.
	torBoxHostCooldown = 67 * time.Minute
)

type torBoxHostThrottle struct {
	origin string
	until  time.Time
}

func (e *torBoxHostThrottle) Error() string {
	return fmt.Sprintf("TorBox download host asked Ether to try again at %s: %v",
		e.until.UTC().Format("2006-01-02 15:04:05 MST"), ErrRateLimited)
}

func (e *torBoxHostThrottle) RetryAt() time.Time { return e.until }
func (e *torBoxHostThrottle) Unwrap() []error {
	return []error{
		core.ErrSourceUnavailable,
		ErrRateLimited,
		&core.DebridThrottleError{Provider: "TorBox download host", Until: e.until},
	}
}

type torBoxMediaBudget struct {
	mu        sync.Mutex
	hosts     map[string]*torBoxMediaHost
	nextSweep time.Time
}

type torBoxMediaHost struct {
	next, pausedUntil time.Time
	waiters           []*http.Request
	changed           chan struct{}
}

func (h *torBoxMediaHost) signal() {
	close(h.changed)
	h.changed = make(chan struct{})
}

func torBoxPlayback(req *http.Request) bool {
	ctx := req.Context()
	// Discovery probes recover a route for an active stream. Give them the
	// same place in the host queue as playback, while keeping the request gap.
	if ctx.Value(hedgeDialKey{}) != nil || ctx.Value(speedDialKey{}) != nil {
		return false
	}
	if ctx.Value(edgeDiscoveryKey{}) != nil {
		// Discovery uses fetchEdgeProbe, which gateUrgent excludes.
		return callerUrgent(ctx)
	}
	return gateUrgent(ctx) && providerPlayback(ctx)
}

// Waiters share a single clock per hostname across accounts and transports.
// Recheck priority before each admission because a waiting prefetch can be
// promoted when a viewer needs its range.
func (b *torBoxMediaBudget) admit(req *http.Request, host, origin string, now func() time.Time) (*torBoxMediaHost, error) {
	ctx := req.Context()
	b.mu.Lock()
	wall := time.Now()
	if !wall.Before(b.nextSweep) {
		clock := now()
		for k, h := range b.hosts {
			if len(h.waiters) == 0 && !wall.Before(h.next) && !clock.Before(h.pausedUntil) {
				delete(b.hosts, k)
			}
		}
		b.nextSweep = wall.Add(time.Minute)
	}
	h := b.hosts[host]
	if h == nil {
		if b.hosts == nil {
			b.hosts = make(map[string]*torBoxMediaHost)
		}
		h = &torBoxMediaHost{changed: make(chan struct{})}
		b.hosts[host] = h
	}
	h.waiters = append(h.waiters, req)
	defer func() {
		i := slices.Index(h.waiters, req)
		h.waiters = slices.Delete(h.waiters, i, i+1)
		h.signal()
		b.mu.Unlock()
	}()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if now().Before(h.pausedUntil) {
			return nil, &torBoxHostThrottle{origin, h.pausedUntil}
		}
		if expired, ok := ctx.Value(linkExpiredKey{}).(func() bool); ok && expired() {
			return nil, errLinkExpired
		}
		wall = time.Now()
		wait := h.next.Sub(wall)
		if wait <= 0 {
			first := h.waiters[0]
			for _, waiter := range h.waiters {
				if torBoxPlayback(waiter) {
					first = waiter
					break
				}
			}
			if first == req {
				h.next = wall.Add(torBoxRequestGap)
				return h, nil
			}
			// Another waiter has priority. Its departure will wake us.
			wait = torBoxRequestGap
		}
		changed := h.changed
		b.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-changed:
		case <-timer.C:
		}
		timer.Stop()
		b.mu.Lock()
	}
}

func torBoxMediaHostKey(u *url.URL) string {
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

func (b *torBoxMediaBudget) paused(raw string, now time.Time) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return now.Before(b.pauseUntil(torBoxMediaHostKey(u)))
}

func (b *torBoxMediaBudget) pauseUntil(host string) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if h := b.hosts[host]; h != nil {
		return h.pausedUntil
	}
	return time.Time{}
}

var defaultMediaTransport = newDebridClient(0).Transport

func (b *torBoxMediaBudget) client(hc *http.Client, now func() time.Time, atConnection bool, sent func(*http.Request)) *http.Client {
	// Keep the existing transports and their pools. The wrapper sees each
	// redirect hop before the guard rewrites addresses for safe dialing.
	client := *hc
	next := hc.Transport
	if next == nil {
		next = defaultMediaTransport
	}
	client.Transport = torBoxMediaTransport{b, next, now, atConnection, sent}
	return &client
}

type torBoxMediaTransport struct {
	budget       *torBoxMediaBudget
	next         http.RoundTripper
	now          func() time.Time
	atConnection bool
	sent         func(*http.Request)
}

func (t torBoxMediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	host := torBoxMediaHostKey(req.URL)
	origin := (&url.URL{Scheme: req.URL.Scheme, Host: req.URL.Host}).String()
	b := t.budget
	if until := b.pauseUntil(host); t.now().Before(until) {
		return nil, &torBoxHostThrottle{origin, until}
	}
	ctx, cancel := context.WithCancelCause(req.Context())
	queued := req.WithContext(ctx)
	var h *torBoxMediaHost
	admit := func() error {
		var err error
		h, err = b.admit(queued, host, origin, t.now)
		if err == nil && t.sent != nil {
			t.sent(req)
		}
		return err
	}
	// Engine-owned transports report every connection handoff, including
	// HTTP/1 stale-socket retries and HTTP/2 stream retries. Injected
	// round trippers may send without reporting a connection.
	first := !t.atConnection
	if first {
		if err := admit(); err != nil {
			cancel(err)
			return nil, err
		}
	}
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if first {
			first = false
			return
		}
		if err := admit(); err != nil {
			cancel(err)
			// HTTP/1 handed this attempt an exclusive socket. Returning
			// from the hook can still start its write, so close the socket
			// here. HTTP/2 checks the canceled stream without closing peers.
			if conn, ok := info.Conn.(*tls.Conn); !ok || conn.ConnectionState().NegotiatedProtocol != "h2" {
				if info.Conn != nil {
					info.Conn.Close()
				}
			}
		}
	}}
	resp, err := t.next.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if cause := context.Cause(ctx); cause != nil {
		if resp != nil {
			resp.Body.Close()
		}
		cancel(cause)
		return nil, cause
	}
	if err != nil {
		cancel(err)
		return nil, err
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		resp.Body = cancelOnClose{resp.Body, func() { cancel(nil) }}
		return resp, nil
	}

	now := t.now()
	delay, ok := retryafter.Parse(resp.Header.Get("Retry-After"), now, 0)
	if !ok {
		delay = torBoxHostCooldown
	}
	until := now.Add(delay)
	b.mu.Lock()
	// Sweep can retire a host while a very long request is in flight.
	// Apply its response to whichever state currently owns the hostname.
	if current := b.hosts[host]; current != nil {
		h = current
	} else {
		b.hosts[host] = h
	}
	if h.pausedUntil.After(until) {
		until = h.pausedUntil
	}
	h.pausedUntil = until
	h.signal()
	b.mu.Unlock()
	resp.Body.Close()
	cancel(nil)
	return nil, &torBoxHostThrottle{origin, until}
}

func (e *Engine) doMediaRequest(hc *http.Client, req *http.Request) (*http.Response, error) {
	if route, _ := req.Context().Value(providerMediaKey{}).(mediaRoute); route.key == config.DebridTorBox {
		atConnection := e.ownedPrimary && (hc == e.hc || hc == e.hcReplay || req.Context().Value(speedDialKey{}) != nil) ||
			e.ownedHedge && (hc == e.hedge || hc == e.hedgeReplay)
		return e.torBoxMedia.client(hc, e.now, atConnection, e.noteMediaRequest).Do(req)
	}
	client := *hc
	next := hc.Transport
	if next == nil {
		next = defaultMediaTransport
	}
	client.Transport = mediaRequestLogger{next, e}
	return client.Do(req)
}

func (e *Engine) torBoxHostPaused(provider, raw string) bool {
	return e.mediaRoute(provider).key == config.DebridTorBox && e.torBoxMedia.paused(raw, e.now())
}

func (e *Engine) torBoxBackground(ctx context.Context, provider string) bool {
	return !gateUrgent(ctx) && e.mediaRoute(provider).key == config.DebridTorBox
}
