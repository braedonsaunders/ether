package stremio

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/stremiolinks"
)

func (i *instance) meta(w http.ResponseWriter, r *http.Request) {
	credential, viewer := i.signedIn(w, r)
	if viewer == nil {
		return
	}
	var err error
	typ, raw := r.PathValue("type"), r.PathValue("id")
	if !strings.HasSuffix(raw, ".json") {
		http.NotFound(w, r)
		return
	}
	rawID := strings.TrimSuffix(raw, ".json")
	device := deviceFor(credential)
	ctx := r.Context()
	var key frontend.RatingKey
	var refs frontend.KindRefKeys
	if ref := frontend.ItemRef(rawID); ref.Valid() {
		refs, _ = i.host.KindStreams.(frontend.KindRefKeys)
		if refs == nil {
			http.NotFound(w, r)
			return
		}
		key, err = refs.KeyForRef(ctx, viewer, ref)
	} else {
		key, err = i.resolveCatalogID(r, viewer, device, typ, rawID, false)
		if err == nil {
			ctx = frontend.WithColdDetail(ctx, key)
		}
	}
	if err != nil {
		writeMetaLookupError(w, r, err)
		return
	}

	detail, err := i.host.Experience.Item(ctx, frontend.ItemRequest{Viewer: viewer, Device: device, Key: key})
	if err != nil {
		writeMetaLookupError(w, r, err)
		return
	}

	meta := i.buildMeta(r, credential, viewer, device, typ, rawID, detail)
	response := map[string]any{"meta": meta}
	if typ == "series" && key.IsLocalFileKey() {
		meta["videos"] = []map[string]any{{"id": rawID, "title": detail.Title.Title, "season": 1, "episode": 1}}
	} else if typ == "series" {
		videos, partial, err := i.seriesVideos(r.Context(), viewer, device, key, detail.Title, refs)
		if partial {
			response["cacheMaxAge"] = 0
		}
		if err != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		meta["videos"] = videos
	}
	writeJSON(w, response)
}

func writeMetaLookupError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrUnauthorized) || errors.Is(err, ids.ErrInvalid) {
		http.NotFound(w, r)
		return
	}
	http.Error(w, "Unavailable", http.StatusServiceUnavailable)
}

func (i *instance) buildMeta(r *http.Request, credential string, viewer *frontend.Viewer, device frontend.Device, typ, rawID string, detail frontend.ItemDetail) map[string]any {
	title := detail.Title
	meta := map[string]any{"id": rawID, "type": typ, "name": title.Title, "description": stremioDescription(r, i.host.Experience, viewer, title), "genres": title.Genres}
	if title.Year > 0 {
		meta["releaseInfo"] = strconv.Itoa(title.Year)
	}
	if poster := i.artwork(r, credential, viewer, device, []frontend.Title{title})[title.Key]; poster != "" {
		meta["poster"] = poster
	}
	if trailers, streams := stremiolinks.Trailers(detail.Extras); len(trailers) > 0 {
		meta["trailers"] = trailers
		meta["trailerStreams"] = streams
	}
	if links := stremiolinks.For(typ, title); len(links) > 0 {
		meta["links"] = links
	}
	return meta
}

// pluginItemRefs resolves the plugin IDs needed by one page of titles.
func pluginItemRefs(ctx context.Context, viewer *frontend.Viewer, refs frontend.KindRefKeys, keys []frontend.RatingKey) (map[frontend.RatingKey]frontend.ItemRef, error) {
	if refs == nil || viewer == nil || len(keys) == 0 {
		return nil, nil
	}
	return refs.RefsForKeys(ctx, viewer, keys)
}

// Give the complete list its normal wait. Only a failed catalogue load
// may fall back to visible episodes already stored for this show.
func (i *instance) seriesVideos(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, key frontend.RatingKey, title frontend.Title, refs frontend.KindRefKeys) ([]map[string]any, bool, error) {
	videos, err := i.metaVideos(ctx, viewer, device, key, title, refs, 500)
	if err == nil || ctx.Err() != nil || key.Kind() != frontend.KindShow || key.IsPluginKey() ||
		errors.Is(err, frontend.ErrUnauthorized) || errors.Is(err, frontend.ErrNotFound) {
		return videos, false, err
	}
	// One snapshot: an earlier episode can arrive and shift every page offset.
	preview, pending := frontend.WithPendingEpisodeList(frontend.WithColdPublicationWait(ctx, 0), key)
	stored, readErr := i.metaVideos(preview, viewer, device, key, title, refs, 0)
	if readErr != nil || len(stored) == 0 {
		return nil, false, err
	}
	return stored, pending(), nil
}

func (i *instance) metaVideos(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, key frontend.RatingKey, title frontend.Title, refs frontend.KindRefKeys, limit int) ([]map[string]any, error) {
	videos := make([]map[string]any, 0)
	for offset := 0; ; {
		page, err := i.host.Experience.Children(ctx, viewer, device, key, frontend.ItemQuery{Offset: offset, Limit: limit, Recursive: true})
		if err != nil {
			return nil, err
		}

		var childRefs map[frontend.RatingKey]frontend.ItemRef
		if refs != nil {
			keys := make([]frontend.RatingKey, 0, len(page.Items))
			for _, child := range page.Items {
				keys = append(keys, child.Key)
			}
			childRefs, err = pluginItemRefs(ctx, viewer, refs, keys)
			if err != nil {
				return nil, err
			}
		}
		for _, child := range page.Items {
			var id string
			if refs != nil {
				if title.MediaClass != "" && child.MediaClass != "" && child.MediaClass != title.MediaClass {
					continue
				}
				id = string(childRefs[child.Key])
			} else if child.Type == "episode" {
				// Keep the stream ID stable when displayed episode numbers change.
				id = catalogKeyPrefix + child.Key.String()
			}
			if id != "" {
				videos = append(videos, map[string]any{"id": id, "title": child.Title, "season": child.Season, "episode": child.Episode, "overview": child.Summary})
			}
		}
		offset += len(page.Items)
		if limit == 0 || len(page.Items) == 0 || offset >= page.Total {
			return videos, nil
		}
	}
}

// stremioDescription puts the match header at the start of the only prose
// field Stremio renders, and names provider ratings there. Stremio's
// imdbRating field would mislabel a non-IMDb score, so it stays unused.
func stremioDescription(r *http.Request, exp frontend.Experience, viewer *frontend.Viewer, title frontend.Title) string {
	description := title.Summary
	source, ok := exp.(frontend.DetailFactsSource)
	if !ok || r == nil || viewer == nil {
		return description
	}
	facts := source.DetailFacts(frontend.WithReaderLanguage(r.Context(), r.Header.Get("Accept-Language")), viewer, title)
	if facts.Header != "" {
		if strings.TrimSpace(description) == "" {
			description = facts.Header
		} else {
			description = facts.Header + "\n\n" + description
		}
	}
	if !facts.RatingsKnown || len(facts.Sources) == 0 {
		return description
	}
	parts := make([]string, 0, len(facts.Sources))
	for _, rating := range facts.Sources {
		if rating.Name != "" && rating.Display != "" {
			parts = append(parts, rating.Name+" "+rating.Display)
		}
	}
	if len(parts) == 0 {
		return description
	}
	line := strings.Join(parts, " · ")
	if strings.TrimSpace(description) == "" {
		return line
	}
	return description + "\n\n" + line
}
