package stremio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitsort "github.com/braedonsaunders/ether/internal/frontend/kit/sort"
)

func deviceFor(credential string) frontend.Device {
	h := sha256.Sum256([]byte(credential))
	return frontend.Device{ID: "stremio-" + hex.EncodeToString(h[:16]), Client: "Stremio", Product: "Stremio"}
}

const libraryCatalogPrefix = "ether-lib-"

func libraryCatalogID(viewID string) string { return libraryCatalogPrefix + viewID }

// libraryIDFromCatalog returns the library view id for an ether-lib-<id>
// catalog id, or "" when the id names something else.
func libraryIDFromCatalog(catalogID string) string {
	if !strings.HasPrefix(catalogID, libraryCatalogPrefix) {
		return ""
	}
	return strings.TrimPrefix(catalogID, libraryCatalogPrefix)
}

// stremioLibraryType maps a published library's Stremio presentation to a type
// Stremio accepts. Empty means the library has no honest Stremio presentation
// and is not listed (for example a books library).
func stremioLibraryType(view frontend.View) string {
	if view.Native != "" {
		switch view.Native {
		case "movie", "series", "channel", "tv":
			return view.Native
		}
		return ""
	}
	// Native is empty for a view synthesised without a protocol presentation;
	// fall back to the projected media type only when it maps cleanly.
	switch view.Type {
	case "movie":
		return "movie"
	case "show":
		return "series"
	default:
		return ""
	}
}

// stremioMetaID is the Stremio id for a catalog row: tmdb:<id> for a catalogue
// title with a TMDB ID, ether:<key> for a provider-only title, or the plugin
// item's pk: ItemRef. An unaddressable row is omitted.
func stremioMetaID(title frontend.Title, ref frontend.ItemRef) string {
	if title.IDs.TMDB > 0 && !title.Key.Allocated() {
		return "tmdb:" + strconv.FormatInt(title.IDs.TMDB, 10)
	}
	if ref != "" {
		return string(ref)
	}
	if title.Key.Valid() && (title.Key.Kind() == frontend.KindMovie || title.Key.Kind() == frontend.KindShow) {
		return catalogKeyPrefix + title.Key.String()
	}
	return ""
}

// itemRefs maps each plugin-keyed title to its ItemRef through the optional
// frontend.KindRefKeys seam. Catalogue titles never need one.
func (i *instance) itemRefs(r *http.Request, viewer *frontend.Viewer, titles []frontend.Title) map[frontend.RatingKey]frontend.ItemRef {
	refs, ok := i.host.KindStreams.(frontend.KindRefKeys)
	if !ok || viewer == nil {
		return nil
	}
	keys := make([]frontend.RatingKey, 0, len(titles))
	for _, title := range titles {
		if title.IDs.TMDB <= 0 && title.Key.IsPluginKey() {
			keys = append(keys, title.Key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	out, err := refs.RefsForKeys(r.Context(), viewer, keys)
	if err != nil {
		return nil
	}
	return out
}

func (i *instance) catalog(w http.ResponseWriter, r *http.Request) {
	credential := r.PathValue("credential")
	viewer, err := i.host.Identity.Resolve(r.Context(), credential)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	i.observeClient(r, credential, viewer)
	typ, id := r.PathValue("type"), r.PathValue("id")
	catalogID := strings.TrimSuffix(id, ".json")
	purpose := map[string]frontend.RowPurpose{"ether-continue": frontend.RowContinue, "ether-recent": frontend.RowRecentlyReleased, "ether-recommendations": frontend.RowRecommendation}[catalogID]
	libID := libraryIDFromCatalog(catalogID)
	collectionKey := collectionKeyFromCatalog(catalogID)
	if (typ != "movie" && typ != "series") || (purpose == "" && libID == "" && collectionKey == 0 && !((typ == "movie" && catalogID == "ether-movies") || (typ == "series" && catalogID == "ether-series"))) {
		http.NotFound(w, r)
		return
	}
	views, viewErr := i.host.Experience.Views(r.Context(), viewer)
	if viewErr != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	allowed := false
	for _, view := range views {
		if stremioLibraryType(view) != typ {
			continue
		}
		if purpose != "" || collectionKey != 0 || libID != "" && view.ID == libID || catalogID == "ether-movies" || catalogID == "ether-series" {
			allowed = true
			break
		}
	}
	if !allowed {
		http.NotFound(w, r)
		return
	}
	extra := r.URL.Query()
	if raw := r.PathValue("extra"); raw != "" {
		if !strings.HasSuffix(raw, ".json") {
			http.NotFound(w, r)
			return
		}
		extra, err = url.ParseQuery(strings.TrimSuffix(raw, ".json"))
		if err != nil {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
	} else if !strings.HasSuffix(id, ".json") {
		http.NotFound(w, r)
		return
	}
	q := frontend.ItemQuery{Limit: 100}
	if skip := extra.Get("skip"); skip != "" {
		q.Offset, err = strconv.Atoi(skip)
		if err != nil || q.Offset < 0 || q.Offset > 10000 {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
	}
	if genre := extra.Get("genre"); genre != "" {
		q.Filter.Genres = []string{genre}
	}
	device := deviceFor(credential)
	fresh, cacheKey := i.catalogCacheKey(viewer, typ, catalogID, extra, q)
	recorder, reportsRows := i.host.Experience.(frontend.DeliveredRowRecorder)
	if page, ok := i.cachedCatalog(cacheKey, fresh); ok && collectionKey == 0 {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(page.body)
		if reportsRows {
			recorder.RecordDeliveredRows(viewer, page.impressions)
		}
		return
	}
	var titles []frontend.Title
	previewTitles := map[frontend.RatingKey]bool{}
	var impressions []frontend.NeutralImpression
	var sources map[frontend.RatingKey]int
	if purpose == frontend.RowRecentlyReleased {
		q.Sort, _ = kitsort.Order("PremiereDate")
		q.Desc = true
		titles, err = i.libraryPage(r, viewer, device, typ, q)
	} else if purpose != "" {
		var rows []frontend.Row
		req := frontend.RowRequest{Viewer: viewer, Device: device, Placement: frontend.PlacementHome, Purpose: purpose, Limit: 100}
		if purpose == frontend.RowRecommendation {
			// Recommendations is the Home page's watch rows, flattened in
			// page order; the request takes every row, not one purpose.
			req.Purpose = ""
		}
		rows, err = i.homeRows(r.Context(), req)
		if err == nil {
			if reportsRows {
				sources = make(map[frontend.RatingKey]int)
			}
			seen := map[frontend.RatingKey]bool{}
			end := q.Offset + q.Limit
		rows:
			for _, row := range rows {
				if !catalogRow(purpose, row) {
					continue
				}
				if reportsRows {
					impressions = append(impressions, frontend.NeutralImpression{RowID: row.ID, Kind: row.Kind,
						Title: row.Title, Purpose: row.Purpose, Rank: len(impressions), Situation: row.Situation})
				}
				items := row.Items
				if len(row.Entries) > 0 {
					items = nil
					for _, entry := range row.Entries {
						if entry.Kind == frontend.RowEntryTitle && entry.Title != nil {
							items = append(items, *entry.Title)
						}
					}
				}
				var promotedShows map[frontend.RatingKey]frontend.Title
				if typ == "series" {
					if batch, ok := i.host.Experience.(frontend.TitleBatchReader); ok {
						var need []frontend.RatingKey
						for _, title := range items {
							if _, ok := promoteSeries(title); !ok && title.ShowKey != 0 {
								need = append(need, title.ShowKey)
							}
						}
						if len(need) > 0 {
							if shows, berr := batch.BatchTitles(r.Context(), viewer, need); berr == nil {
								promotedShows = make(map[frontend.RatingKey]frontend.Title, len(shows))
								for _, sh := range shows {
									promotedShows[sh.Key] = sh
								}
							}
						}
					}
				}
				for _, title := range items {
					if typ == "series" {
						promoted, ok := promoteSeries(title)
						if !ok {
							if promotedShows != nil {
								sh, found := promotedShows[title.ShowKey]
								if !found {
									continue
								}
								title = sh
							} else {
								detail, e := i.host.Experience.Item(frontend.WithNoContainerExpand(r.Context()), frontend.ItemRequest{Viewer: viewer, Device: device, Key: title.ShowKey})
								if e != nil {
									continue
								}
								title = detail.Title
							}
						} else {
							title = promoted
						}
					}
					if string(title.Type) != map[string]string{"movie": "movie", "series": "show"}[typ] || seen[title.Key] {
						continue
					}
					if sources != nil {
						sources[title.Key] = len(impressions) - 1
					}
					previewTitles[title.Key] = row.PreviewOnFocus
					seen[title.Key] = true
					titles = append(titles, title)
					if len(titles) == end {
						break rows
					}
				}
			}
			if q.Offset >= len(titles) {
				titles = nil
			} else {
				titles = titles[q.Offset:]
				if len(titles) > q.Limit {
					titles = titles[:q.Limit]
				}
			}
		}
	} else if collectionKey != 0 {
		q.Types = []frontend.MediaType{collectionMediaType(typ)}
		page, e := i.host.Experience.Children(r.Context(), viewer, device, collectionKey, q)
		if errors.Is(e, frontend.ErrNotFound) || errors.Is(e, frontend.ErrUnauthorized) {
			http.NotFound(w, r)
			return
		}
		err, titles = e, page.Items
	} else if query := extra.Get("search"); query != "" {
		scopedLib := false
		if libID != "" {
			if sr, ok := i.host.Experience.(frontend.LibraryScopeReader); ok {
				if _, scoped, se := sr.LibraryBrowseFilter(r.Context(), viewer, libID, frontend.Filter{}); se == nil && scoped {
					scopedLib = true
				}
			}
		}
		if scopedLib {
			q.Filter.Query = query
			page, e := i.host.Experience.LibraryItems(r.Context(), viewer, device, libID, q)
			err, titles = e, page.Items
		} else {
			q.Types = []frontend.MediaType{collectionMediaType(typ)}
			page, e := i.host.Experience.Search(r.Context(), viewer, device, query, q)
			err, titles = e, page.Page.Items
		}
	} else if libID != "" {
		page, e := i.host.Experience.LibraryItems(r.Context(), viewer, device, libID, q)
		err, titles = e, page.Items
	} else {
		titles, err = i.libraryPage(r, viewer, device, typ, q)
	}
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	metas := make([]map[string]any, 0, len(titles))
	posters := i.artwork(r, credential, viewer, device, titles)
	var previewItems []frontend.Title
	for _, title := range titles {
		if previewTitles[title.Key] {
			previewItems = append(previewItems, title)
		}
	}
	backdrops := i.backdropArtwork(r, credential, viewer, device, previewItems)
	refs := i.itemRefs(r, viewer, titles)
	for _, title := range titles {
		id := stremioMetaID(title, refs[title.Key])
		if id == "" {
			continue
		}
		meta := map[string]any{"id": id, "type": typ, "name": title.Title, "description": title.Summary}
		if title.Year > 0 {
			meta["releaseInfo"] = strconv.Itoa(title.Year)
		}
		if poster := posters[title.Key]; poster != "" {
			meta["poster"] = poster
		}
		if backdrop := backdrops[title.Key]; backdrop != "" {
			meta["poster"] = backdrop
			meta["posterShape"] = "landscape"
		}
		if source, ok := sources[title.Key]; ok {
			impressions[source].Items = append(impressions[source].Items, title.Key)
		}
		metas = append(metas, meta)
	}
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(map[string]any{"metas": metas}); err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	impressions = slices.DeleteFunc(impressions, func(imp frontend.NeutralImpression) bool { return len(imp.Items) == 0 })
	if collectionKey == 0 {
		i.storeCatalog(cacheKey, fresh, body.Bytes(), impressions)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body.Bytes())
	if reportsRows {
		recorder.RecordDeliveredRows(viewer, impressions)
	}
}

func (i *instance) libraryPage(r *http.Request, viewer *frontend.Viewer, device frontend.Device, typ string, q frontend.ItemQuery) ([]frontend.Title, error) {
	views, err := i.host.Experience.Views(r.Context(), viewer)
	if err != nil {
		return nil, err
	}
	want := map[string]string{"movie": "movie", "series": "show"}[typ]
	var wanted []frontend.View
	for _, view := range views {
		if string(view.Type) == want {
			wanted = append(wanted, view)
		}
	}
	var titles []frontend.Title
	offset := q.Offset
	for n, view := range wanted {
		query := q
		query.Offset = offset
		query.Limit = q.Limit - len(titles)
		// Stremio pages by skip alone. Counting a filter's matches reads
		// every title it admits, so the page is asked for without a total.
		query.NoTotal = true
		page, err := i.host.Experience.LibraryItems(r.Context(), viewer, device, view.ID, query)
		if err != nil {
			return nil, err
		}
		titles = append(titles, page.Items...)
		if len(titles) >= q.Limit {
			break
		}
		if len(page.Items) == 0 && offset > 0 && n < len(wanted)-1 {
			// The skip lies past this view. Only its total says how much
			// of the skip the next view still owes.
			query.NoTotal = false
			if page, err = i.host.Experience.LibraryItems(r.Context(), viewer, device, view.ID, query); err != nil {
				return nil, err
			}
		}
		offset = max(0, offset-page.Total)
	}
	return titles, nil
}

// catalogRow reports whether a Home row feeds the catalogue for purpose.
// Continue Watching reads the Continue row. Recommendations reads every
// watch row on the Home page except the ones other catalogues or apps
// own (Continue, Next Up, Live, listening rows) and plugin surfaces.
func catalogRow(purpose frontend.RowPurpose, row frontend.Row) bool {
	if purpose != frontend.RowRecommendation {
		return row.Purpose == purpose
	}
	if row.Layout.Present.Surface != nil {
		return false
	}
	if experience := row.Layout.Present.Experience; experience != "" && experience != "watch" {
		return false
	}
	switch row.Purpose {
	case frontend.RowContinue, frontend.RowNextUp, frontend.RowLive, frontend.RowRecentContexts, frontend.RowLiked:
		return false
	}
	return true
}

type rowSnapshot interface {
	SnapshotRows(context.Context, frontend.RowRequest) ([]frontend.Row, error)
}

func (i *instance) homeRows(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
	if snap, ok := i.host.Experience.(rowSnapshot); ok {
		return snap.SnapshotRows(ctx, req)
	}
	return i.host.Experience.Rows(ctx, req)
}

// promoteSeries turns an episode row into its show when the row already
// carries the show identity. Missing show facts fall back to an item read.
func promoteSeries(title frontend.Title) (frontend.Title, bool) {
	if string(title.Type) != "episode" || title.ShowKey == 0 {
		return title, true
	}
	if title.ShowIDs.TMDB <= 0 {
		return title, false
	}
	show := title
	show.Key = title.ShowKey
	show.Type = "show"
	show.IDs = title.ShowIDs
	if title.ShowTitle != "" {
		show.Title = title.ShowTitle
	}
	if title.ShowYear > 0 {
		show.Year = title.ShowYear
	}
	return show, true
}

func (i *instance) catalogCacheKey(viewer *frontend.Viewer, typ, catalogID string, extra url.Values, q frontend.ItemQuery) (frontend.PageFreshness, string) {
	var fresh frontend.PageFreshness
	if i.host.PageFreshness != nil {
		fresh = i.host.PageFreshness()
	}
	genre := ""
	if len(q.Filter.Genres) > 0 {
		genre = q.Filter.Genres[0]
	}
	key := strings.Join([]string{
		strconv.FormatInt(viewer.ID, 10), typ, catalogID, strconv.Itoa(q.Offset), genre, extra.Get("search"),
	}, "|")
	return fresh, key
}

func (i *instance) cachedCatalog(key string, fresh frontend.PageFreshness) (catalogPage, bool) {
	if i.host.PageFreshness == nil {
		return catalogPage{}, false
	}
	i.pages.mu.Lock()
	defer i.pages.mu.Unlock()
	ent, ok := i.pages.entries[key]
	if !ok || ent.fresh != fresh || time.Since(ent.at) >= catalogPageTTL {
		if ok {
			delete(i.pages.entries, key)
		}
		return catalogPage{}, false
	}
	return ent, true
}

func (i *instance) storeCatalog(key string, fresh frontend.PageFreshness, body []byte, impressions []frontend.NeutralImpression) {
	if i.host.PageFreshness == nil {
		return
	}
	now := time.Now()
	i.pages.mu.Lock()
	defer i.pages.mu.Unlock()
	if i.pages.entries == nil {
		i.pages.entries = map[string]catalogPage{}
	}
	if len(i.pages.entries) >= 128 {
		for k, ent := range i.pages.entries {
			if now.Sub(ent.at) >= catalogPageTTL {
				delete(i.pages.entries, k)
			}
		}
		if len(i.pages.entries) >= 128 {
			i.pages.entries = map[string]catalogPage{}
		}
	}
	i.pages.entries[key] = catalogPage{fresh: fresh, at: now, body: append([]byte(nil), body...), impressions: impressions}
}
