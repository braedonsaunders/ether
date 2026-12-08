package newznab

import (
	"context"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// DefaultMaxPerHost bounds concurrent requests to any single indexer origin
// (scheme://host:port), so a shared proxy such as Prowlarr, Jackett or
// FlareSolverr with dozens of configured feeds is not hit with all of them at
// once. Eight keeps a 20-feed Prowlarr search to three short waves, so
// first-play search time barely moves while Prowlarr is never flooded.
const DefaultMaxPerHost = 8

// HostLimiter bounds in-flight HTTP requests per origin (scheme://host:port).
// Idle host entries are dropped once their last holder or waiter leaves.
type HostLimiter struct {
	limit  int
	mu     sync.Mutex
	hosts  map[string]*hostGate
	pacers map[string]*pacer
}

type hostGate struct {
	sem        chan struct{}
	background chan struct{}
	indexers   map[string]struct{}
	refs       int
}

// NewHostLimiter returns a per-host concurrency limiter. limit == 0 uses
// DefaultMaxPerHost; limit < 0 disables limiting.
func NewHostLimiter(limit int) *HostLimiter {
	if limit == 0 {
		limit = DefaultMaxPerHost
	}
	return &HostLimiter{limit: limit}
}

// pacer shares learned pacing across all clients on an origin, independently
// of the lifetime of its in-flight concurrency gate.
func (l *HostLimiter) pacer(key string) *pacer {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pacers == nil {
		l.pacers = make(map[string]*pacer)
	}
	p := l.pacers[key]
	if p == nil {
		p = &pacer{}
		l.pacers[key] = p
	}
	return p
}

func (c *Client) waitForPacer(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	started := time.Now()
	err := c.hosts.pacer(key).wait(ctx, paceClassFor(ctx), c.paceHeadroom(ctx))
	noteLocalWait(ctx, time.Since(started))
	return err
}

// Acquire claims one slot for rawURL's origin. Background requests for
// distinct indexers queue at the origin ceiling until ctx ends. A second
// background request for the same indexer is refused, including while queued.
// The returned release func is safe to call more than once.
func (l *HostLimiter) Acquire(ctx context.Context, rawURL, indexerID string) (func(), error) {
	if l == nil || l.limit < 0 {
		return func() {}, nil
	}
	key := hostKey(rawURL)
	if key == "" {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	background := backgroundSearch(ctx)
	l.mu.Lock()
	if l.hosts == nil {
		l.hosts = make(map[string]*hostGate)
	}
	g := l.hosts[key]
	if g == nil {
		g = &hostGate{
			sem: make(chan struct{}, l.limit),
			// Background work alone cannot fill the final Play slot.
			background: make(chan struct{}, max(1, l.limit-1)),
			indexers:   make(map[string]struct{}),
		}
		l.hosts[key] = g
	}
	if background {
		if _, busy := g.indexers[indexerID]; busy {
			l.mu.Unlock()
			return nil, core.ErrIndexerHostBusy
		}
		g.indexers[indexerID] = struct{}{}
	}
	g.refs++
	l.mu.Unlock()

	deref := func() {
		l.mu.Lock()
		if background {
			delete(g.indexers, indexerID)
		}
		g.refs--
		if g.refs == 0 {
			delete(l.hosts, key)
		}
		l.mu.Unlock()
	}

	if background {
		select {
		case g.background <- struct{}{}:
		case <-ctx.Done():
			deref()
			return nil, ctx.Err()
		}
	}
	select {
	case g.sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-g.sem
				if background {
					<-g.background
				}
				deref()
			})
		}, nil
	case <-ctx.Done():
		if background {
			<-g.background
		}
		deref()
		return nil, ctx.Err()
	}
}

func hostKey(rawURL string) string {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}
	if len(raw) >= len("stremio://") && strings.EqualFold(raw[:len("stremio://")], "stremio://") {
		raw = "https://" + raw[len("stremio://"):]
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// paceKey identifies the upstream rate-limit domain for rawURL. Direct
// indexers (no feed path beyond /api or /api/v1/api) collapse to hostKey so
// multiple accounts on the same indexer share pacing. Proxy feeds such as
// Prowlarr (http://prowlarr:9696/19) or Jackett (/api/v2.0/indexers/<id>/...)
// retain their configured feed base path when rawURL shares that origin, so
// one throttled upstream feed does not pace unrelated feeds on the same proxy.
func paceKey(rawURL, configURL string) string {
	origin := hostKey(rawURL)
	if origin == "" {
		return ""
	}
	if configURL != "" && hostKey(configURL) == origin {
		if fp := feedPacePath(configURL); fp != "" {
			return origin + fp
		}
	}
	return origin
}

func feedPacePath(rawURL string) string {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}
	if len(raw) >= len("stremio://") && strings.EqualFold(raw[:len("stremio://")], "stremio://") {
		raw = "https://" + raw[len("stremio://"):]
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	p := strings.TrimRight(u.Path, "/")
	lower := strings.ToLower(p)
	switch {
	case strings.HasSuffix(lower, "/api/v1/api"):
		p = p[:len(p)-len("/api/v1/api")]
	case strings.HasSuffix(lower, "/api"):
		p = p[:len(p)-len("/api")]
	}
	p = strings.TrimRight(p, "/")
	if p == "" {
		return ""
	}
	return strings.ToLower(p)
}

func (c *Client) paceKey(rawURL string) string {
	return paceKey(rawURL, c.Config().URL)
}

type heldHostKey struct{}

// heldHost is the host slot a context already holds. turn is true while a
// pacer departure taken for it has not been used by a request yet.
type heldHost struct {
	key     string
	paceKey string
	turn    atomic.Bool
}

// acquireHost paces the request and claims one slot on c.hosts for rawURL,
// unless ctx already holds a slot for the same normalized origin. A request
// under a held slot uses the departure its holder was paced for once; any
// further request on it (a fallback path) is paced again.
func (c *Client) acquireHost(ctx context.Context, rawURL string) (context.Context, func(), error) {
	key := hostKey(rawURL)
	pKey := c.paceKey(rawURL)
	if held, _ := ctx.Value(heldHostKey{}).(*heldHost); held != nil && key != "" && held.key == key {
		if !held.turn.CompareAndSwap(true, false) {
			if err := c.waitForPacer(ctx, pKey); err != nil {
				return ctx, nil, err
			}
		}
		return ctx, func() {}, nil
	}
	// Pace before taking a host slot so a waiting request never holds one.
	if err := c.waitForPacer(ctx, pKey); err != nil {
		return ctx, nil, err
	}
	return c.acquireHostPaced(ctx, rawURL, true)
}

// acquireHostPaced claims the host slot for a request whose pacer turn was
// already taken. turn reports that the turn is still unused, for the first
// request made under the returned context.
func (c *Client) acquireHostPaced(ctx context.Context, rawURL string, turn bool) (context.Context, func(), error) {
	key := hostKey(rawURL)
	if key == "" {
		return ctx, func() {}, nil
	}
	if held, _ := ctx.Value(heldHostKey{}).(*heldHost); held != nil && held.key == key {
		return ctx, func() {}, nil
	}
	release := func() {}
	if c.hosts != nil {
		var err error
		if release, err = c.hosts.Acquire(ctx, rawURL, c.indexerID()); err != nil {
			return ctx, nil, err
		}
	}
	h := &heldHost{key: key, paceKey: c.paceKey(rawURL)}
	h.turn.Store(turn)
	return context.WithValue(ctx, heldHostKey{}, h), release, nil
}
