package mediabrowser

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

type mediaHomeCache struct {
	mu      sync.Mutex
	entries map[string]*mediaHomeEntry
}

type mediaHomeEntry struct {
	hard, soft frontend.PageFreshness
	at         time.Time
	flight     *mediaHomeFlight
	page       *mediaHomePage
	partial    *mediaHomePage
	failedAt   time.Time
}

type mediaHomeFlight struct {
	cancel  context.CancelFunc
	updated chan struct{}
}

type mediaHomePage struct {
	header  http.Header
	code    int
	body    []byte
	until   time.Time
	checks  responseexpiry.Checks
	deliver func(*http.Request)
}

func mediaHomeStamps(f frontend.PageFreshness) (frontend.PageFreshness, frontend.PageFreshness) {
	soft := frontend.PageFreshness{Images: f.Images, Screens: f.Screens}
	f.Images, f.Screens = 0, 0
	return f, soft
}

// The route already ran authentication and checked the current viewer before
// admitting a detached job. Include client shape and origin in its key.
func (i *instance) homeRoute(next http.HandlerFunc, latest bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, _, err := i.viewer(r)
		if err != nil || !frontend.HasHomeResponseBudget(r.Context()) || i.host.PageFreshness == nil {
			next(w, r)
			return
		}
		viewer, _ := json.Marshal(v)
		address, _, _ := net.SplitHostPort(r.RemoteAddr)
		if i.host.ClientIP != nil {
			ip, _ := i.host.ClientIP(r)
			address = ip.String()
		}
		origin, _ := resolveRequestOrigin(r, i.host.Origin)
		key := fmt.Sprintf("%s|%v|%s|%v|%s", browseCacheKey(frontend.PageFreshness{}, r), origin, address, device(r), viewer)
		hard, soft := mediaHomeStamps(i.host.PageFreshness())
		c := &i.homeBuilds
		c.mu.Lock()
		if c.entries == nil {
			c.entries = make(map[string]*mediaHomeEntry)
		}
		e := c.entries[key]
		if e == nil {
			if len(c.entries) >= browseCacheLimit {
				var oldest string
				var at time.Time
				for k, candidate := range c.entries {
					if candidate.flight == nil && (oldest == "" || candidate.at.Before(at)) {
						oldest, at = k, candidate.at
					}
				}
				if oldest == "" {
					c.mu.Unlock()
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				delete(c.entries, oldest)
			}
			e = &mediaHomeEntry{hard: hard, soft: soft, at: time.Now()}
			c.entries[key] = e
		}
		if e.hard != hard {
			e.hard, e.soft, e.page, e.partial = hard, soft, nil, nil
			e.failedAt = time.Time{}
			if e.flight != nil {
				e.flight.cancel()
			}
		}
		page := e.page
		c.mu.Unlock()
		valid := page != nil && responseexpiry.Valid(page.until, i.host.BrowseClock()) && page.checks.Valid(r.Context())

		c.mu.Lock()
		if e.hard != hard || c.entries[key] != e {
			c.mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if e.page == page && !valid {
			e.page = nil
		}
		if r.Method == http.MethodGet && e.flight == nil && time.Since(e.failedAt) >= 5*time.Second &&
			(e.page == nil || e.soft != soft || time.Since(e.at) >= time.Minute) {
			ctx, cancel := context.WithCancel(i.life)
			f := &mediaHomeFlight{cancel: cancel, updated: make(chan struct{})}
			e.flight = f
			e.soft = soft
			p, _ := r.Context().Value(principalKey{}).(principal)
			ctx = reqmemo.With(frontend.WithRequestMemo(frontend.WithQuietIdentity(context.WithValue(ctx, principalKey{}, p))))
			template := r.Clone(ctx)
			template.Method = http.MethodGet
			if !i.startBackground(func(context.Context) { i.buildMediaHome(ctx, template, next, e, f) }) {
				cancel()
				e.flight = nil
			}
		}
		c.mu.Unlock()

		cutoff, stop := frontend.HomeResponseCutoff(r.Context())
		defer stop()
		expired := false
		for {
			c.mu.Lock()
			page, partial, flight := e.page, e.partial, e.flight
			var updated <-chan struct{}
			if flight != nil {
				updated = flight.updated
			}
			if e.hard != hard {
				c.mu.Unlock()
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			c.mu.Unlock()
			if page != nil && (page.code != http.StatusOK || responseexpiry.Valid(page.until, i.host.BrowseClock()) && page.checks.Valid(r.Context())) {
				for name, values := range page.header {
					w.Header()[name] = values
				}
				w.WriteHeader(page.code)
				if r.Method != http.MethodHead {
					_, err := w.Write(page.body)
					if err == nil && page.deliver != nil && r.Context().Err() == nil {
						page.deliver(r)
					}
				}
				return
			}
			var body []byte
			if partial != nil && responseexpiry.Valid(partial.until, i.host.BrowseClock()) && partial.checks.Valid(r.Context()) {
				body = partial.body
				frontend.PublishHomePartial(r.Context(), body)
			}
			if updated != nil && !expired {
				select {
				case <-updated:
					continue
				case <-cutoff:
					expired = true
					continue
				case <-r.Context().Done():
					return
				}
			}
			if len(body) == 0 {
				if latest {
					body = []byte("[]")
				} else {
					body, _ = json.Marshal(i.queryResult([]any{}, 0, 0))
				}
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			if r.Method != http.MethodHead {
				_, _ = w.Write(body)
			}
			return
		}
	}
}

type mediaHomeWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (w *mediaHomeWriter) Header() http.Header { return w.header }
func (w *mediaHomeWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}
func (w *mediaHomeWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(p)
}

func (i *instance) buildMediaHome(parent context.Context, r *http.Request, next http.HandlerFunc, e *mediaHomeEntry, f *mediaHomeFlight) {
	c := &i.homeBuilds
	published := false
	defer func() {
		if err := recover(); err != nil && i.host.Log != nil {
			i.host.Log.Error("Home build failed", "route", r.URL.Path, "error", err)
		}
		superseded := parent.Err() != nil
		f.cancel()
		c.mu.Lock()
		e.flight = nil
		if !published && !superseded {
			e.failedAt = time.Now()
		}
		close(f.updated)
		c.mu.Unlock()
	}()
	ctx, finish, ok := frontend.StartHomeBuild(parent, func(row string) {
		if i.host.Log != nil {
			i.host.Log.Warn("Home took too long to build", "protocol", i.protocol, "route", r.URL.Path, "row", row, "problem", "home-build-timeout")
		}
	})
	if !ok {
		return
	}
	defer finish()
	ctx, expiry := i.host.TrackScopedBrowseExpiry(ctx)
	var pending atomic.Bool
	ctx = frontend.WithFullHomeWorkPending(ctx, func() { pending.Store(true) })
	var deliver func(*http.Request)
	ctx = context.WithValue(ctx, mediaHomeDeliveryKey{}, &deliver)
	ctx = frontend.WithHomePartial(ctx, func(body []byte) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ctx.Err() == nil && len(body) <= browseCacheMaxBody {
			e.partial = &mediaHomePage{body: body, until: expiry.Until(), checks: expiry.Checks()}
			close(f.updated)
			f.updated = make(chan struct{})
		}
	})
	w := &mediaHomeWriter{header: make(http.Header)}
	next(w, r.WithContext(ctx))
	until, err := expiry.Resolve(ctx)
	checks := expiry.Checks()
	if err != nil || !checks.Valid(ctx) || !responseexpiry.Valid(until, i.host.BrowseClock()) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || w.code == 0 {
		return
	}
	if pending.Load() || w.code >= 500 {
		if w.code == http.StatusOK {
			e.partial = &mediaHomePage{body: w.body.Bytes(), until: until, checks: checks}
		}
		return
	}
	e.page = &mediaHomePage{header: w.header, code: w.code, body: w.body.Bytes(), until: until, checks: checks, deliver: deliver}
	published = true
	e.partial = nil
	e.at = time.Now()
}

func publishMediaHomeRow(r *http.Request, body any) {
	if frontend.FullHomeBuild(r.Context()) {
		if data, err := json.Marshal(body); err == nil {
			frontend.PublishHomePartial(r.Context(), data)
		}
	}
}

type mediaHomeDeliveryKey struct{}

func readMediaHomeRow[T any](r *http.Request, name string, read func(*http.Request) T) (T, bool) {
	if !frontend.FullHomeBuild(r.Context()) {
		return read(r), true
	}
	frontend.SetHomeBuildStage(r.Context(), name)
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	row := read(r.WithContext(ctx))
	if ctx.Err() == nil {
		return row, true
	}
	frontend.ReportHomeWorkPending(r.Context())
	var empty T
	return empty, false
}
