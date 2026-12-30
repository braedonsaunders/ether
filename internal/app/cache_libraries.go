package app

import (
	"context"
	"net/http"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

// libraryCacheUse is what one library's titles take in the cache now.
type libraryCacheUse struct {
	LibraryID core.LibraryID `json:"id"`
	Name      string         `json:"name"`
	Used      int64          `json:"used"`
	// Files is set on a plugin library, the only kind with limits of its own.
	Files *libraryCacheFiles `json:"files,omitempty"`
}

type libraryCacheFiles struct {
	MaxBytes   int64 `json:"maxBytes"`
	TTLSeconds int64 `json:"ttlSeconds"`
}

type librariesCacheUse struct {
	Used      int64             `json:"used"`   // everything, each file once
	Budget    int64             `json:"budget"` // shared by all libraries
	Other     int64             `json:"other"`  // in none of the libraries
	Reading   bool              `json:"reading,omitempty"`
	Libraries []libraryCacheUse `json:"libraries"`
}

// ownFilesOnly reports a library that only holds the owner's own files, which
// Ether opens where they are and never caches.
func (a *App) ownFilesOnly(lib core.Library) bool {
	return lib.FolderOnly() || a.pluginsRT != nil && a.pluginsRT.kindCatalog.OpensOwnFiles(lib)
}

// handleCacheUse lists every library that can have cached files, with the
// space they take. A title in two libraries counts for both, but once in the
// total.
func (c *librariesConsole) handleCacheUse(w http.ResponseWriter, r *http.Request) {
	libs, err := c.app.libraries.List(r.Context())
	if err != nil {
		libError(w, http.StatusInternalServerError, "Could not read the libraries")
		return
	}
	libs = slices.DeleteFunc(libs, func(lib core.Library) bool {
		// Plugin collections share the files of the owning plugin library.
		return c.app.ownFilesOnly(lib) || lib.Source != core.LibraryPlugin && lib.IsPluginBacked()
	})
	items, blobs, _ := c.services()
	if items != nil {
		if ctx, err := items.WithConsoleKinds(r.Context(), libs); err == nil {
			r = r.WithContext(ctx)
		}
	}
	out := librariesCacheUse{Reading: blobs == nil || c.app.cache.AccountingPending(), Libraries: []libraryCacheUse{}}
	out.Used, out.Budget = c.app.cache.SegmentUsage()
	streamed, assigned, err := c.app.streamedByLibrary(r.Context(), libs)
	if err != nil {
		libError(w, http.StatusInternalServerError, "Could not read library cache usage")
		return
	}
	if blobs != nil {
		retained, _, err := blobs.DiskSpace()
		out.Reading = out.Reading || err != nil
		out.Used += retained
	}
	for _, lib := range libs {
		use := libraryCacheUse{LibraryID: lib.ID, Name: lib.Name, Used: streamed[lib.ID]}
		if lib.Source == core.LibraryPlugin && blobs != nil {
			if ns, ok := c.namespace(w, r, lib); ok {
				files, _ := ns.Stats()
				use.Used += files
				assigned += files
				quota := ns.Quota()
				use.Files = &libraryCacheFiles{MaxBytes: quota.MaxBytes, TTLSeconds: int64(quota.TTL.Seconds())}
			} else {
				return // namespace has answered
			}
		}
		out.Libraries = append(out.Libraries, use)
	}
	out.Other = max(0, out.Used-assigned)
	libJSON(w, http.StatusOK, out)
}

// streamedByLibrary sums the cached streams of each library's titles. assigned
// counts each stream that is in at least one library once.
func (a *App) streamedByLibrary(ctx context.Context, libs []core.Library) (map[core.LibraryID]int64, int64, error) {
	bytes := map[core.RatingKey]int64{}
	for _, release := range a.cache.Releases() {
		if release.Bytes == 0 {
			continue
		}
		var key core.RatingKey
		if release.Reason != nil {
			key = release.Reason.RatingKey
		}
		if key == 0 && a.resolver != nil {
			_, key, _ = a.resolver.LookupReleaseMeta(release.ReleaseID)
		}
		if key != 0 {
			bytes[key] += release.Bytes
		}
	}
	var titles []core.Title
	var pluginKeys []core.RatingKey
	for key := range bytes {
		if key.IsPluginKey() {
			pluginKeys = append(pluginKeys, key)
		} else {
			titles = append(titles, core.Title{Key: key})
		}
	}
	videos, err := a.libProfiles.videoTitles(ctx, titles)
	if err != nil {
		return nil, 0, err
	}
	byLibrary := make(map[core.LibraryID]int64, len(libs))
	assigned := int64(0)
	seen := make(map[core.RatingKey]bool, len(videos))
	for _, lib := range libs {
		byLibrary[lib.ID] = 0
		if lib.Source == core.LibraryPlugin || len(videos) == 0 {
			continue
		}
		// Keep only one library's membership answers in memory at a time.
		members, err := a.libProfiles.videoMembers(ctx, lib, videos)
		if err != nil {
			return nil, 0, err
		}
		for key, member := range members {
			if !member {
				continue
			}
			byLibrary[lib.ID] += bytes[key]
			if !seen[key] {
				assigned += bytes[key]
				seen[key] = true
			}
		}
	}
	// Plugin items (including parts and chapters) have a single owner.
	if len(pluginKeys) > 0 && a.pluginsRT != nil && a.pluginsRT.kindCatalog != nil {
		items, err := a.pluginsRT.kindCatalog.ItemsMany(pluginitems.WithDeferredArtwork(ctx), pluginKeys)
		if err != nil {
			return nil, 0, err
		}
		for key, item := range items {
			if _, listed := byLibrary[item.Library.ID]; listed {
				byLibrary[item.Library.ID] += bytes[key]
				assigned += bytes[key]
			}
		}
	}
	return byLibrary, assigned, nil
}
