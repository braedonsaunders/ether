package app

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

var smallCatalogueHost = sync.OnceValue(func() bool {
	capacity := hoststat.ResolveMemoryCapacity("", hoststat.PhysicalMemory()).Effective()
	return capacity > 0 && capacity <= 2<<30
})

// Main and shared mounts construct observation wrappers per request.
var smallHostHomeWorkers = make(chan struct{}, 3)

func smallHostHomeRoute(surface string, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch surface {
	case "jellyfin", "emby":
		path := mediaBrowserCataloguePath(surface, r.URL.Path)
		return mediaBrowserLatestPath(path) || path == "userviews" ||
			strings.HasPrefix(path, "users/") && strings.HasSuffix(path, "/views")
	case "plex":
		switch r.URL.Path {
		case "/hubs", "/hubs/promoted", "/hubs/search", "/hubs/search/voice",
			"/library/sections", "/library/sections/all", "/search", "/library/search":
			return true
		}
		section, ok := strings.CutPrefix(r.URL.Path, "/hubs/sections/")
		return ok && section != "" &&
			(!strings.Contains(section, "/") || strings.Count(section, "/") == 1 && strings.HasSuffix(section, "/promoted"))
	}
	return false
}

func plexHubOverview(surface string, r *http.Request) bool {
	if surface != "plex" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	if r.URL.Path == "/hubs" || r.URL.Path == "/hubs/promoted" {
		return true
	}
	section, ok := strings.CutPrefix(r.URL.Path, "/hubs/sections/")
	section = strings.TrimSuffix(section, "/promoted")
	return ok && section != "" && !strings.Contains(section, "/")
}

type homeRegistrationKey struct{}

// The timeout bounds the HTTP response. Home builders in each protocol own
// their full refresh lifetime. Other small-host Plex reads keep their
// existing allowance to finish filling their caches.
func homeResponseHandler(surface string, next http.Handler, smallHost, hub bool) http.Handler {
	responseBudget, refreshBudget := 3*time.Second, 30*time.Second
	firstPaintBudget := responseBudget
	if hub {
		responseBudget = 1900 * time.Millisecond
		firstPaintBudget = 12 * time.Second
	}
	timed := http.TimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Plex viewers are admitted for the lookup. A cold first-paint
		// wait must leave that capacity available for cache hits and joins.
		if !hub {
			select {
			case smallHostHomeWorkers <- struct{}{}:
				defer func() { <-smallHostHomeWorkers }()
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		parent := r.Context()
		if !hub && surface == "plex" {
			parent = context.WithoutCancel(parent)
		}
		ctx := parent
		if hub || surface != "plex" {
			ctx = frontend.WithHomeResponseBudget(ctx, responseBudget)
		} else {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(parent, refreshBudget)
			defer cancel()
		}
		if smallHost {
			ctx = frontend.WithSmallHostHomeRead(ctx)
		}
		// The response observer can finish while the refresh still renders.
		var details perftrace.Request
		registration, _ := ctx.Value(homeRegistrationKey{}).(*atomic.Pointer[string])
		if registration != nil {
			ctx = perftrace.WithRequest(ctx, &details)
		} else {
			ctx = perftrace.WithRequest(ctx, nil)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
		if registration != nil {
			selected := details.Registration
			registration.Store(&selected)
		}
	}), firstPaintBudget, "")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var partial atomic.Pointer[[]byte]
		ctx := frontend.WithHomePartial(r.Context(), func(body []byte) { partial.Store(&body) })
		outer := perftrace.FromContext(ctx)
		var registration atomic.Pointer[string]
		if outer != nil {
			ctx = context.WithValue(ctx, homeRegistrationKey{}, &registration)
		}
		timed.ServeHTTP(&homeFallbackWriter{ResponseWriter: w, request: r, surface: surface, partial: &partial}, r.WithContext(ctx))
		if registration := registration.Load(); registration != nil {
			outer.Registration = *registration
		}
	})
}

type homeFallbackWriter struct {
	http.ResponseWriter
	request  *http.Request
	surface  string
	partial  *atomic.Pointer[[]byte]
	replaced bool
}

func (w *homeFallbackWriter) WriteHeader(code int) {
	if code != http.StatusServiceUnavailable && code != http.StatusGatewayTimeout {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.replaced = true
	h := w.Header()
	h.Set("X-Ether-Home-Partial", "1")
	for _, name := range []string{"Content-Length", "Content-Encoding", "Retry-After", "X-Ether-Media-Error",
		"X-Plex-Container-Start", "X-Plex-Container-Total-Size", "X-Plex-Content-Original-Length"} {
		h.Del(name)
	}
	h.Set("Cache-Control", "no-store")
	if w.surface == "plex" {
		var body []byte
		if partial := w.partial.Load(); partial != nil {
			body = *partial
		}
		plex.WritePartialHome(w.ResponseWriter, w.request, body)
		return
	}
	body := []byte(`{"Items":[],"TotalRecordCount":0}`)
	if mediaBrowserLatestPath(mediaBrowserCataloguePath(w.surface, w.request.URL.Path)) {
		body = []byte("[]")
	} else if w.surface == "jellyfin" {
		body = []byte(`{"Items":[],"TotalRecordCount":0,"StartIndex":0}`)
	}
	if partial := w.partial.Load(); partial != nil {
		body = *partial
	}
	h.Set("Content-Type", "application/json; charset=utf-8")
	w.ResponseWriter.WriteHeader(http.StatusOK)
	if w.request.Method != http.MethodHead {
		_, _ = w.ResponseWriter.Write(body)
	}
}

func (w *homeFallbackWriter) Write(p []byte) (int, error) {
	if w.replaced {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}
