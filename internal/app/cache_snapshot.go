package app

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/core"
)

const cacheSnapshotInterval = 5 * time.Second
const cacheSnapshotWait = 2 * time.Second

type cacheSnapshots struct {
	mu         sync.Mutex
	generation uint64
	summary    cacheSnapshot
	withFiles  cacheSnapshot
}

// Both variants are guarded by cacheSnapshots.mu.
type cacheSnapshot struct {
	refreshDone       chan struct{}
	refreshGeneration uint64
	published         *cacheSnapshotPayload
}

type cacheSnapshotPayload struct {
	body      []byte
	completed time.Time
}

func (a *App) invalidateCacheSnapshots() {
	snapshots := &a.cacheSnapshots
	snapshots.mu.Lock()
	snapshots.generation++
	snapshots.summary.published = nil
	snapshots.withFiles.published = nil
	snapshots.mu.Unlock()
}

func (a *App) serveCacheSnapshot(w http.ResponseWriter, r *http.Request, includeFiles bool) {
	last := a.readCacheSnapshot(r.Context(), includeFiles)
	w.Header().Set("Cache-Control", "no-store")
	if last == nil {
		w.Header().Set("Retry-After", "1")
		libJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "cache_snapshot_pending"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(last.body)
}

func (a *App) readCacheSnapshot(ctx context.Context, includeFiles bool) *cacheSnapshotPayload {
	snapshots := &a.cacheSnapshots
	snapshot := &snapshots.summary
	if includeFiles {
		snapshot = &snapshots.withFiles
	}
	waitCtx, cancel := context.WithTimeout(ctx, cacheSnapshotWait)
	defer cancel()
	for waitCtx.Err() == nil {
		snapshots.mu.Lock()
		last := snapshot.published
		if (last == nil || time.Since(last.completed) >= cacheSnapshotInterval) && snapshot.refreshDone == nil {
			a.startCacheSnapshotRefresh(snapshot, includeFiles)
		}
		done, generation := snapshot.refreshDone, snapshot.refreshGeneration
		snapshots.mu.Unlock()
		if last != nil || done == nil {
			return last
		}

		select {
		case <-done:
			snapshots.mu.Lock()
			last = snapshot.published
			invalidated := snapshots.generation != generation
			snapshots.mu.Unlock()
			if last != nil || !invalidated {
				return last
			}
			// The finished build was invalidated. Use the remaining wait
			// budget for a build of the current generation.
		case <-waitCtx.Done():
			return nil
		}
	}
	return nil
}

// startCacheSnapshotRefresh starts at most one build per variant. The caller
// holds cacheSnapshots.mu until the refresh has been registered.
func (a *App) startCacheSnapshotRefresh(snapshot *cacheSnapshot, includeFiles bool) {
	snapshots := &a.cacheSnapshots
	generation := snapshots.generation
	done := make(chan struct{})
	snapshot.refreshDone = done
	snapshot.refreshGeneration = generation
	if !a.background.Start(func(ctx context.Context) {
		body, err := a.buildCacheSnapshot(ctx, includeFiles)
		if err != nil {
			a.log.Warn("cache: could not encode console snapshot", "err", err)
		}

		snapshots.mu.Lock()
		if err == nil && ctx.Err() == nil && snapshots.generation == generation {
			snapshot.published = &cacheSnapshotPayload{body: body, completed: time.Now()}
		}
		snapshot.refreshDone = nil
		close(done)
		snapshots.mu.Unlock()
	}) {
		snapshot.refreshDone = nil
		close(done)
	}
}

// Build and encode off the request path. Reads here can contend with cache
// writers, verify retained preload slots, or enumerate all cached releases.
func (a *App) buildCacheSnapshot(ctx context.Context, includeFiles bool) ([]byte, error) {
	used, budget := a.cache.Usage()
	releases := a.cache.Releases()
	preload := a.cachefill.Status()

	preloadKeys := make(map[string]core.RatingKey, len(preload.Items))
	for _, it := range preload.Items {
		if it.ReleaseID != "" && it.Key != 0 {
			preloadKeys[it.ReleaseID] = it.Key
		}
	}

	live := map[string]*core.PlaySession{}
	for _, session := range append(a.playback.Sessions(), a.playback.RemoteSessions(ctx)...) {
		if session.Resolution == nil || session.Resolution.Release.ID == "" {
			continue
		}
		id := session.Resolution.Release.ID
		if previous := live[id]; previous == nil || core.SessionActiveStream(session) ||
			(!core.SessionActiveStream(previous) && core.SessionPaused(session)) {
			live[id] = session
		}
	}

	for i := range releases {
		reason := releases[i].Reason
		if reason == nil {
			continue
		}
		id := releases[i].ReleaseID
		// Stored playback causes describe when bytes were fetched. Only the
		// current session snapshot can establish whether they are in use now.
		var played core.CacheCause
		reason.Causes = slices.DeleteFunc(reason.Causes, func(c core.CacheCause) bool {
			if c.Code != core.CacheCausePlaying && c.Code != core.CacheCausePaused {
				return false
			}
			if played.Code == "" || (!c.FirstSeen.IsZero() && (played.FirstSeen.IsZero() || c.FirstSeen.Before(played.FirstSeen))) {
				played = core.CacheCause{Code: core.CacheCausePlayed, FirstSeen: c.FirstSeen}
			}
			return true
		})
		reason.AddCause(played)
		if session, ok := live[id]; ok {
			switch state := core.PlaySessionLiveness(session); state {
			case core.SessionLivenessPlaying, core.SessionLivenessPaused:
				reason.AddCause(core.CacheCause{Code: string(state), FirstSeen: session.StartedAt})
			}
			if reason.Origin == "" && session.Origin != "" {
				reason.Origin = session.Origin
			}
			if session.Resolution != nil {
				if reason.RatingKey == 0 && session.Resolution.Title != 0 {
					reason.RatingKey = session.Resolution.Title
				}
				if reason.Indexer == "" && session.Resolution.Release.Indexer != "" {
					reason.Indexer = session.Resolution.Release.Indexer
				}
				if reason.Source == "" && session.Resolution.Release.Name != "" {
					reason.Source = session.Resolution.Release.Name
				}
				if reason.Info == nil && hasReleaseInfo(session.Resolution.Release.Info) {
					info := session.Resolution.Release.Info
					reason.Info = &info
				}
			}
		}
		if reason.RatingKey == 0 {
			if key, ok := preloadKeys[id]; ok {
				reason.RatingKey = key
			}
		}
		if a.resolver != nil {
			if rel, titleKey, ok := a.resolver.LookupReleaseMeta(id); ok {
				if reason.RatingKey == 0 && titleKey != 0 {
					reason.RatingKey = titleKey
				}
				if reason.Indexer == "" && rel.Indexer != "" {
					reason.Indexer = rel.Indexer
				}
				if reason.Source == "" && rel.Name != "" {
					reason.Source = rel.Name
				}
				if reason.Origin == "" {
					reason.Origin = rel.DeliveryOrigin()
				}
				if reason.Info == nil && hasReleaseInfo(rel.Info) {
					info := rel.Info
					reason.Info = &info
				}
			}
		}
	}
	protected := a.protectedReleases()
	var pinnedBytes int64
	for _, item := range releases {
		if len(item.Pins) > 0 || protected[item.ReleaseID] {
			pinnedBytes += item.Bytes
		}
	}
	if a.mediaFiles != nil {
		pinnedBytes += a.mediaFiles.ProtectedBytes()
	}
	var files []map[string]any
	if includeFiles && a.mediaFiles != nil {
		names := map[string]string{}
		if a.libraries != nil {
			libs, _ := a.libraries.List(ctx)
			for _, lib := range libs {
				names[lib.Key] = lib.Name
			}
		}
		for _, f := range a.mediaFiles.Files() {
			library := names[f.LibraryKey]
			if library == "" {
				library = f.LibraryKey
			}
			name, _, _ := strings.Cut(f.Name, "?")
			name, _, _ = strings.Cut(name, "#")
			name = path.Base(strings.ReplaceAll(name, "\\", "/"))
			if name == "." || name == "/" || name == "" {
				name = string(f.Ref)
			}
			files = append(files, map[string]any{"libraryKey": f.LibraryKey, "library": library, "ref": f.Ref, "name": name, "size": f.Size, "lastOpen": f.LastOpen, "inUse": f.InUse, "retained": f.Retained})
		}
	}
	var posterBytes int64
	var posterCount int
	if a.overlays != nil {
		posterBytes, posterCount = a.overlays.DiskUsage()
	}
	return json.Marshal(map[string]any{"files": files, "policy": admin.RedactCache(a.runningCacheConfig()), "shared": a.cache.Shared(), "clustered": a.clustered(), "storageError": a.cache.StorageError(), "restartRequired": a.cacheRestartRequired(), "used": used, "budget": budget, "memory": a.memoryCache.Stats(), "posters": map[string]any{"bytes": posterBytes, "count": posterCount}, "directory": a.cache.Directory(), "protectedBytes": pinnedBytes, "releases": releases, "metrics": a.cache.Metrics(), "prefetch": a.prefetch.Stats(), "preload": preload})
}
