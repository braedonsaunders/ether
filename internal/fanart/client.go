package fanart

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/retryafter"
	"golang.org/x/sync/singleflight"
)

const (
	maxResponse = 8 << 20
	cacheCap    = 1024
	cacheTTL    = 10 * time.Minute
)

// Provider bodies and transport errors can contain credentials and are never
// returned.
var (
	ErrKeyRequired     = errors.New("Enter a Fanart.tv API key.")
	ErrUnauthorized    = errors.New("Fanart.tv rejected the API key.")
	ErrUnavailable     = errors.New("Could not connect to Fanart.tv.")
	ErrInvalidResponse = errors.New("Fanart.tv returned an invalid response.")
	ErrRateLimited     = errors.New("Fanart.tv rate limit was reached. Try again later.")
)

type Option func(*Client)

// WithBaseURL overrides the Fanart.tv API base URL (used in tests).
func WithBaseURL(baseURL string) Option {
	return func(c *Client) {
		c.transport.baseURL = strings.TrimRight(baseURL, "/")
	}
}

// WithNow overrides the clock used for cache expiry (used in tests).
func WithNow(now func() time.Time) Option {
	return func(c *Client) {
		if now != nil {
			c.now = now
		}
	}
}

type transport struct {
	baseURL  string
	http     *http.Client
	inFlight chan struct{}
	dispatch chan struct{}
	next     time.Time // guarded by dispatch
	cooldown atomic.Int64
}

var upstream = newTransport()

func newTransport() *transport {
	c := egress.Client(egress.CapMetadata, 15*time.Second)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &transport{http: c, inFlight: make(chan struct{}, 4), dispatch: make(chan struct{}, 1)}
}

func (t *transport) pace(ctx context.Context) error {
	select {
	case t.dispatch <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-t.dispatch }()
	if t.cooldown.Load() > time.Now().Unix() {
		return ErrRateLimited
	}
	if delay := time.Until(t.next); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if t.cooldown.Load() > time.Now().Unix() {
		return ErrRateLimited
	}
	t.next = time.Now().Add(100 * time.Millisecond)
	return nil
}

func (t *transport) get(ctx context.Context, path, key string) ([]byte, error) {
	if strings.TrimSpace(key) == "" {
		return nil, ErrKeyRequired
	}
	base := strings.TrimRight(t.baseURL, "/")
	if base == "" {
		base = EffectiveBaseURL()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", httpclient.UserAgent())
	req.Header.Set("api-key", key)
	select {
	case t.inFlight <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-t.inFlight }()
	if err := t.pace(ctx); err != nil {
		return nil, err
	}
	res, err := t.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, ErrUnauthorized
	case http.StatusNotFound:
		return nil, core.ErrNotFound
	case http.StatusTooManyRequests:
		now := time.Now()
		delay, ok := retryafter.Parse(res.Header.Get("Retry-After"), now, 0)
		if !ok {
			delay = time.Minute
		}
		until := now.Add(max(time.Second, delay)).Unix() + 1
		for old := t.cooldown.Load(); until > old && !t.cooldown.CompareAndSwap(old, until); old = t.cooldown.Load() {
		}
		return nil, ErrRateLimited
	default:
		return nil, ErrUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil || len(raw) > maxResponse || !json.Valid(raw) {
		return nil, ErrInvalidResponse
	}
	return raw, nil
}

type cacheEntry struct {
	data     []byte
	notFound bool
	expires  time.Time
}

// Client fetches artwork from Fanart.tv v3 with singleflight coalescing and a
// bounded in-memory TTL cache.
type Client struct {
	transport *transport
	now       func() time.Time
	flight    singleflight.Group

	mu    sync.Mutex
	cache map[string]cacheEntry
}

// NewClient constructs a Fanart.tv client.
func NewClient(opts ...Option) *Client {
	c := &Client{
		transport: newTransport(),
		now:       time.Now,
		cache:     make(map[string]cacheEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Test verifies a Fanart.tv API key against /movies/603 (The Matrix).
func Test(ctx context.Context, key string) error {
	return testWith(ctx, upstream, key)
}

// Test verifies a Fanart.tv API key using this client's transport.
func (c *Client) Test(ctx context.Context, key string) error {
	return testWith(ctx, c.transport, key)
}

func testWith(ctx context.Context, t *transport, key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return ErrKeyRequired
	}
	raw, err := t.get(ctx, "/movies/603", key)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return ErrUnavailable
		}
		return err
	}
	if len(raw) == 0 {
		return ErrInvalidResponse
	}
	return nil
}

func (c *Client) getCached(key string, now time.Time) (cacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.cache[key]
	if !ok {
		return cacheEntry{}, false
	}
	if !now.Before(entry.expires) {
		delete(c.cache, key)
		return cacheEntry{}, false
	}
	return entry, true
}

func (c *Client) putCached(key string, entry cacheEntry, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cache) >= cacheCap {
		for k, v := range c.cache {
			if !now.Before(v.expires) {
				delete(c.cache, k)
			}
		}
		if len(c.cache) >= cacheCap {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range c.cache {
				if oldestExp.IsZero() || v.expires.Before(oldestExp) {
					oldestKey, oldestExp = k, v.expires
				}
			}
			delete(c.cache, oldestKey)
		}
	}
	entry.expires = now.Add(cacheTTL)
	c.cache[key] = entry
}

func (c *Client) fetchJSON(ctx context.Context, path, apiKey string) ([]byte, error) {
	now := c.now()
	if entry, ok := c.getCached(path, now); ok {
		if entry.notFound {
			return nil, core.ErrNotFound
		}
		return entry.data, nil
	}
	v, err, _ := c.flight.Do(path, func() (any, error) {
		if entry, ok := c.getCached(path, c.now()); ok {
			if entry.notFound {
				return nil, core.ErrNotFound
			}
			return entry.data, nil
		}
		raw, err := c.transport.get(ctx, path, apiKey)
		if errors.Is(err, core.ErrNotFound) {
			c.putCached(path, cacheEntry{notFound: true}, c.now())
			return nil, core.ErrNotFound
		}
		if err != nil {
			// Do not cache transient failures (5xx, 429, network errors).
			return nil, err
		}
		c.putCached(path, cacheEntry{data: raw}, c.now())
		return raw, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}
