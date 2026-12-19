package app

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const (
	arrRootsRetry   = time.Minute
	arrRootsRefresh = time.Hour
)

type arrReportedRootSnapshot struct {
	url   string
	kind  string
	paths []string
}

// Arr reports its own paths even when this node cannot map or read them.
// Keep these separate from the discovered mappings used for playback.
type arrReportedRoots struct {
	mu        sync.Mutex
	wake      chan struct{}
	requested map[string]bool
	snapshots map[string]arrReportedRootSnapshot
}

func (c *arrReportedRoots) request(source string) {
	c.mu.Lock()
	c.requested[source] = true
	c.mu.Unlock()
	c.signal()
}

func (c *arrReportedRoots) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *arrReportedRoots) snapshot(row config.ArrIntegration) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.snapshots[core.ArrCatalogueSourcePrefix+row.ID]
	return s.paths, ok && s.url == row.URL && s.kind == row.Kind
}

func (a *App) runArrReportedRoots(ctx context.Context, cache *arrReportedRoots) {
	type attempt struct {
		url, kind, apiKey string
		next              time.Time
	}
	attempts := map[string]attempt{}
	timer := time.NewTimer(arrRootsRefresh)
	defer timer.Stop()

	for ctx.Err() == nil {
		cache.mu.Lock()
		requested := cache.requested
		cache.requested = make(map[string]bool)
		cache.mu.Unlock()

		connections := a.activeArrSources()
		for source := range attempts {
			if _, active := connections[source]; !active {
				delete(attempts, source)
				cache.mu.Lock()
				delete(cache.snapshots, source)
				cache.mu.Unlock()
			}
		}
		for source, row := range connections {
			if ctx.Err() != nil {
				return
			}
			last := attempts[source]
			if !requested[source] && last.url == row.URL && last.kind == row.Kind &&
				last.apiKey == row.APIKey && time.Now().Before(last.next) {
				continue
			}
			fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			folders, err := collections.ReadArrRootFolders(fetchCtx, row)
			cancel()
			interval := arrRootsRetry
			if err == nil {
				paths := make([]string, 0, len(folders))
				for _, folder := range folders {
					paths = append(paths, folder.Path)
				}
				cache.mu.Lock()
				cache.snapshots[source] = arrReportedRootSnapshot{url: row.URL, kind: row.Kind, paths: paths}
				cache.mu.Unlock()
				interval = arrRootsRefresh
			}
			attempts[source] = attempt{url: row.URL, kind: row.Kind, apiKey: row.APIKey, next: time.Now().Add(interval)}
		}

		wait := arrRootsRefresh
		for _, last := range attempts {
			wait = min(wait, time.Until(last.next))
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-cache.wake:
		}
	}
}
