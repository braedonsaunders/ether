package debrid

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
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

type providerMediaCredentialKey struct{}
type providerMediaRedirectKey struct{}

type providerRedirectTransport struct {
	next             http.RoundTripper
	key, tokenTarget string
	debrider         bool
}

type protectedMediaBody struct {
	io.ReadCloser
	ctx context.Context
	key string
}

func (b protectedMediaBody) Read(p []byte) (n int, err error) {
	n, err = b.ReadCloser.Read(p)
	scrubProviderError(b.ctx, &err, b.key)
	return n, err
}

func (b protectedMediaBody) Close() (err error) {
	err = b.ReadCloser.Close()
	scrubProviderError(b.ctx, &err, b.key)
	return err
}

func (t providerRedirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := guardProviderURL(t.key, req.URL.String(), true); err != nil {
		return nil, err
	}
	out := req
	redirected, _ := req.Context().Value(providerMediaRedirectKey{}).(bool)
	if !redirected && t.tokenTarget != "" && req.URL.String() == t.tokenTarget {
		out = req.Clone(req.Context())
		if t.debrider {
			out.URL.RawQuery = url.Values{"api_key": {t.key}}.Encode()
		} else {
			raw, ok := torBoxTokenSlot(t.tokenTarget, "", t.key)
			if !ok || t.key == "" {
				return nil, errProviderCredentialEcho
			}
			dest, err := url.Parse(raw)
			if err != nil {
				return nil, errMalformedProviderLink
			}
			out.URL = dest
		}
		out.Header.Del("Referer")
	}
	resp, err := t.next.RoundTrip(out)
	if err != nil {
		scrubProviderError(req.Context(), &err, t.key)
	}
	if resp != nil && out != req {
		resp.Request = req
	}
	if resp != nil && resp.Body != nil && t.tokenTarget != "" {
		resp.Body = protectedMediaBody{resp.Body, req.Context(), t.key}
	}
	if err == nil && resp != nil && resp.StatusCode/100 == 3 {
		// The HTTP client parses Location before CheckRedirect. Reject
		// malformed values here before net/http quotes them in errors.
		if err := guardProviderURL("", resp.Header.Get("Location"), false); err != nil {
			if resp.Body != nil {
				resp.Body.Close()
			}
			return nil, errMalformedProviderLink
		}
	}
	if resp != nil && t.key != "" {
		for name, values := range resp.Header {
			for _, v := range values {
				if providerCredentialEcho(t.key, v) {
					delete(resp.Header, name)
					break
				}
			}
		}
		if providerCredentialEcho(t.key, resp.Status) {
			resp.Status = http.StatusText(resp.StatusCode)
		}
	}
	return resp, err
}

func providerMediaClient(client *http.Client, key, tokenTarget string) *http.Client {
	wrapped := *client
	if key != "" {
		previous := wrapped.CheckRedirect
		wrapped.CheckRedirect = func(next *http.Request, via []*http.Request) error {
			next.Header.Del("Referer")
			*next = *next.WithContext(context.WithValue(next.Context(), providerMediaRedirectKey{}, true))
			if providerCredentialEcho(key, next.URL.String()) {
				return http.ErrUseLastResponse
			}
			if previous != nil {
				return previous(next, via)
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		}
	}
	next := wrapped.Transport
	if next == nil {
		next = defaultMediaTransport
	}
	wrapped.Transport = providerRedirectTransport{next: next, key: key, tokenTarget: tokenTarget}
	return &wrapped
}

func (e *Engine) doMediaRequest(hc *http.Client, req *http.Request) (*http.Response, error) {
	route, _ := req.Context().Value(providerMediaKey{}).(mediaRoute)
	key, _ := req.Context().Value(providerMediaCredentialKey{}).(string)
	if p, ok := req.Context().Value(torBoxMediaProofKey{}).(Payload); ok {
		key = e.svc.torBoxTokenAccount(p)
		if route.key != config.DebridTorBox || p.URL != req.URL.String() || !e.svc.verifyProviderLink(p, key) {
			return nil, errProviderCredentialEcho
		}
	}
	if err := guardProviderURL(key, req.URL.String(), true); err != nil {
		return nil, err
	}
	client := *hc
	if route.key == config.DebridTorBox {
		atConnection := e.ownedPrimary && (hc == e.hc || hc == e.hcReplay || req.Context().Value(speedDialKey{}) != nil) ||
			e.ownedHedge && (hc == e.hedge || hc == e.hedgeReplay)
		client = *e.torBoxMedia.client(hc, e.now, atConnection, e.noteMediaRequest)
	} else {
		next := hc.Transport
		if next == nil {
			next = defaultMediaTransport
		}
		client.Transport = mediaRequestLogger{next, e}
		if route.key == config.DebridDebrider {
			authenticated, err := debriderMediaClient(&client, req, key)
			if err != nil {
				return nil, err
			}
			client = *authenticated
		}
	}
	var tokenTarget string
	if route.key == config.DebridTorBox {
		tokenTarget, _ = req.Context().Value(torBoxTokenTargetKey{}).(string)
	}
	resp, err := providerMediaClient(&client, key, tokenTarget).Do(req)
	if errors.Is(err, errMalformedProviderLink) {
		return nil, errMalformedProviderLink
	}
	if err != nil {
		err = sanitize(err)
		scrubProviderError(req.Context(), &err, key)
	}
	return resp, err
}

func (e *Engine) torBoxHostPaused(provider, raw string) bool {
	return e.mediaRoute(provider).key == config.DebridTorBox && e.torBoxMedia.paused(raw, e.now())
}

func (e *Engine) torBoxBackground(ctx context.Context, provider string) bool {
	return !gateUrgent(ctx) && e.mediaRoute(provider).key == config.DebridTorBox
}
