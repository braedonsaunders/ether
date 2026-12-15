package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/sync/semaphore"
)

// Only buffer finite catalogue responses. Playback, exports and event streams
// need to keep writing as data arrives and have their own deadlines.
func catalogueDeadline(surface string, next http.Handler, admission, sqliteBulkAdmission, sqliteBulkRender *semaphore.Weighted, sqliteReadGate *store.CatalogueReadGate) http.Handler {
	budget := 15 * time.Second
	if surface == "console" {
		// The preview may wait for the viewer's first personalization model.
		budget = 45 * time.Second
	}
	withDeadline := func(gate, render *semaphore.Weighted) http.Handler {
		run := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if gate != nil {
				release := sync.OnceFunc(func() { gate.Release(1) })
				// Early returns and timed-out handlers still release on exit.
				defer release()
				if render != nil {
					ctx := r.Context()
					rendering := false
					defer func() {
						if rendering {
							render.Release(1)
						}
					}()
					begin := sync.OnceValue(func() error {
						release()
						perftrace.CataloguePhase(ctx, "page_assembly_wait")
						if err := render.Acquire(ctx, 1); err != nil {
							return err
						}
						rendering = true
						perftrace.CataloguePhase(ctx, "page_assembly")
						return nil
					})
					r = r.WithContext(frontend.WithCataloguePageAssembly(ctx, begin))
				}
			}
			ctx := r.Context()
			if sqliteReadGate != nil && surface == "jellyfin" && jellyfinReadLeaseRoute(r.URL.Path) {
				ctx, finish := sqliteReadGate.LeaseContext(ctx)
				defer finish()
				r = r.WithContext(frontend.WithCatalogueReadsFinish(ctx, finish))
			}
			perftrace.CataloguePhase(r.Context(), "handler")
			next.ServeHTTP(w, r)
		})
		return http.TimeoutHandler(run, budget, http.StatusText(http.StatusGatewayTimeout))
	}
	regular := withDeadline(admission, nil)
	bulk := withDeadline(sqliteBulkAdmission, sqliteBulkRender)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !catalogueDeadlineRoute(surface, r) {
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		handler, gate := regular, admission
		admissionBudget := budget
		if sqliteReadGate != nil {
			ctx = sqliteReadGate.Context(ctx)
			if sqliteBulkAdmission != nil && surface == "jellyfin" && mediaBrowserCataloguePath(surface, r.URL.Path) == "items" {
				ctx = store.WithBulkCatalogueRead(ctx)
				handler, gate = bulk, sqliteBulkAdmission
				admissionBudget = 2 * budget
			}
		}
		if surface != "console" {
			ctx = store.WithCatalogueRead(ctx)
		}
		if gate != nil {
			perftrace.CataloguePhase(ctx, "admission")
			wait, cancel := context.WithTimeout(ctx, admissionBudget)
			defer cancel()
			err := gate.Acquire(wait, 1)
			if err != nil {
				perftrace.CataloguePhase(ctx, "admission_timeout")
				http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
				return
			}
			if gate == sqliteBulkAdmission {
				// The listing and assembly share the remaining overall time.
				// A root request may wait past the ordinary execution budget.
				ctx = wait
			}
		}
		// Start the catalogue work budget after admission. The parent request
		// still bounds both stages if the client cancels or sets a deadline.
		ctx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		handler.ServeHTTP(w, r.WithContext(ctx))
		if outcome, ok := ctx.Value(catalogueOutcomeKey{}).(*catalogueOutcome); ok {
			switch {
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				outcome.reason = "catalogue_deadline"
			case errors.Is(ctx.Err(), context.Canceled):
				outcome.reason = "request_canceled"
			}
		}
	})
}

func catalogueDeadlineRoute(surface string, r *http.Request) bool {
	path := r.URL.Path
	if surface == "console" {
		return r.Method == http.MethodPost && strings.HasPrefix(path, "/ether/api/pages/") && strings.HasSuffix(path, "/preview")
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch surface {
	case "plex":
		return path == "/library/sections" || strings.HasPrefix(path, "/library/sections/") ||
			path == "/hubs" || strings.HasPrefix(path, "/hubs/") ||
			(strings.HasPrefix(path, "/library/metadata/") && (strings.HasSuffix(path, "/children") || strings.HasSuffix(path, "/allLeaves")))
	case "jellyfin", "emby":
		path = mediaBrowserCataloguePath(surface, path)
		return path == "userviews" || path == "items" || path == "items/latest" ||
			path == "items/resume" || path == "useritems/resume" || path == "shows/nextup" ||
			(strings.HasPrefix(path, "shows/") && (strings.HasSuffix(path, "/seasons") || strings.HasSuffix(path, "/episodes"))) ||
			(strings.HasPrefix(path, "users/") && (strings.HasSuffix(path, "/items") || strings.HasSuffix(path, "/views") ||
				strings.HasSuffix(path, "/items/latest") || strings.HasSuffix(path, "/items/resume")))
	case "silo":
		path = strings.TrimPrefix(path, "/silo")
		return path == "/api/v2/catalog" || path == "/api/v2/user/libraries" ||
			path == "/api/v2/home/sections" || strings.HasPrefix(path, "/api/v2/home/sections/") ||
			strings.HasPrefix(path, "/api/v2/library/") || strings.HasPrefix(path, "/api/v2/catalog/series/")
	case "vela":
		path = strings.TrimPrefix(path, "/vela/v0")
		return path == "/bootstrap" || path == "/libraries" || strings.HasPrefix(path, "/libraries/") ||
			path == "/rows" || strings.HasPrefix(path, "/rows/") ||
			(strings.HasPrefix(path, "/titles/") && strings.HasSuffix(path, "/children"))
	case "stremio":
		// The first component after the mount is the credential.
		_, resource, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(path, "/stremio/"), "/"), "/")
		return strings.HasPrefix(resource, "catalog/")
	case "xtream":
		return strings.TrimPrefix(path, "/xtream") == "/player_api.php"
	}
	return false
}

func mediaBrowserCataloguePath(surface, path string) string {
	path = strings.TrimPrefix(strings.ToLower(path), "/"+surface+"/")
	return strings.TrimPrefix(path, "/")
}

func jellyfinReadLeaseRoute(path string) bool {
	path = mediaBrowserCataloguePath("jellyfin", path)
	return path == "items/latest" || strings.HasPrefix(path, "users/") &&
		(strings.HasSuffix(path, "/items") || strings.HasSuffix(path, "/items/latest"))
}
