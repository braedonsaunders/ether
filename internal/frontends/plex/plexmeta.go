package plex

import (
	"context"
	"net/url"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type plexMetaCtxKey struct{}

type plexMetaBatch struct {
	keys  map[frontend.RatingKey]struct{}
	rows  map[frontend.RatingKey]frontend.CachedMetadataOverlay
	guids map[frontend.RatingKey]string
	// guidsUnread and rowsUnread: some could not be read, so what isn't there may still be
	// known.
	guidsUnread, rowsUnread bool
}

func (b plexMetaBatch) incomplete() bool { return b.guidsUnread || b.rowsUnread }

// unread reports whether what Plex says of a title could not be read.
func (b plexMetaBatch) unread(key frontend.RatingKey) bool {
	if b.guids[key] == "" {
		return b.guidsUnread
	}
	_, ok := b.rows[key]
	return !ok && b.rowsUnread
}

// readManyGUIDs and readManyMetadata are CachedMany with its error, from a source that
// tells it.
func readManyGUIDs(ctx context.Context, source frontend.LibraryGUIDs, keys []frontend.RatingKey) (map[frontend.RatingKey]string, error) {
	if reader, ok := source.(frontend.LibraryGUIDReader); ok {
		return reader.ReadMany(ctx, keys)
	}
	return source.CachedMany(ctx, keys), nil
}

func readManyMetadata(ctx context.Context, source frontend.LibraryMetadata, keys []frontend.RatingKey) (map[frontend.RatingKey]frontend.CachedMetadataOverlay, error) {
	if reader, ok := source.(frontend.LibraryMetadataReader); ok {
		return reader.ReadMany(ctx, keys)
	}
	return source.CachedMany(ctx, keys), nil
}

func plexMetaKeySet(keys []frontend.RatingKey) map[frontend.RatingKey]struct{} {
	set := make(map[frontend.RatingKey]struct{}, len(keys))
	for _, key := range keys {
		set[key] = struct{}{}
	}
	return set
}

func (b plexMetaBatch) covers(keys []frontend.RatingKey) bool {
	for _, key := range keys {
		if _, ok := b.keys[key]; !ok {
			return false
		}
	}
	return true
}

func (s *Server) plexMetaOn() bool {
	if s == nil || s.libraryMetadata() == nil || !s.hasConfig() {
		return false
	}
	cfg := s.cfg()
	return cfg.Plex.Claimed && cfg.Plex.PlexMetadataOn()
}

// provenKeys are the titles whose Plex identity is proven. Nothing is used of the metadata
// of another one (plexMetaCached), and each costs a slow disk several reads.
func provenKeys(keys []frontend.RatingKey, guids map[frontend.RatingKey]string) []frontend.RatingKey {
	return slices.DeleteFunc(slices.Clone(keys), func(key frontend.RatingKey) bool { return guids[key] == "" })
}

// readPlexMeta reads what Plex says of titles. usable are those of keys that it is needed
// of, or all of them while that isn't known.
func (s *Server) readPlexMeta(ctx context.Context, keys, usable []frontend.RatingKey, searchIdentity bool) plexMetaBatch {
	if !s.plexMetaOn() {
		return plexMetaBatch{}
	}
	page, _ := ctx.Value(hubTitlePageKey{}).(hubTitlePage)
	if !searchIdentity && page.plexMeta.covers(keys) {
		return page.plexMeta
	}
	rows, err := readManyMetadata(ctx, s.libraryMetadata(), usable)
	return plexMetaBatch{keys: plexMetaKeySet(keys), rows: rows, rowsUnread: err != nil}
}

// attachPlexMeta gives the page what was read of keys. schedule=false (stored-only list
// pages) only shows what is cached: a section walk must not mint refresh work — and its
// writes — for every page it passes.
func (s *Server) attachPlexMeta(ctx context.Context, keys []frontend.RatingKey, guids map[frontend.RatingKey]string, schedule bool, batch plexMetaBatch) context.Context {
	if batch.keys == nil {
		return ctx
	}
	batch.guids = guids
	if !schedule {
		return context.WithValue(ctx, plexMetaCtxKey{}, batch)
	}
	now := s.now()
	refresh := make([]frontend.RatingKey, 0, len(keys))
	seen := map[frontend.RatingKey]bool{}
	for _, k := range keys {
		if k == 0 || seen[k] {
			continue
		}
		seen[k] = true
		guid := guids[k]
		if guid == "" {
			continue
		}
		row, ok := batch.rows[k]
		if !ok || row.Stale(now) || row.GUID != guid {
			refresh = append(refresh, k)
		}
	}
	s.libraryMetadata().Schedule(refresh...)
	return context.WithValue(ctx, plexMetaCtxKey{}, batch)
}

// withCachedPlexMeta batches the overlays and their identity proofs for
// queue and playlist rows, which render their own item IDs.
func (s *Server) withCachedPlexMeta(ctx context.Context, titles []frontend.Title) context.Context {
	if !s.plexMetaOn() || len(titles) == 0 {
		return ctx
	}
	return context.WithValue(ctx, plexMetaCtxKey{}, s.readPlexTitles(ctx, renderTitleKeys(titles)))
}

// readPlexTitles reads what Plex says of titles whose identity is proven. A read that
// fails is tried once more: a whole page hangs on it.
func (s *Server) readPlexTitles(ctx context.Context, keys []frontend.RatingKey) plexMetaBatch {
	batch := s.readPlexTitlesOnce(ctx, keys)
	if batch.incomplete() && ctx.Err() == nil {
		batch = s.readPlexTitlesOnce(ctx, keys)
	}
	return batch
}

func (s *Server) readPlexTitlesOnce(ctx context.Context, keys []frontend.RatingKey) plexMetaBatch {
	var guids map[frontend.RatingKey]string
	var err error
	if source := s.libraryGUIDs(); source != nil {
		guids, err = readManyGUIDs(ctx, source, keys)
	}
	batch := s.readPlexMeta(ctx, keys, provenKeys(keys, guids), false)
	batch.guids, batch.guidsUnread = guids, err != nil
	return batch
}

func (s *Server) plexMetaCached(ctx context.Context, k frontend.RatingKey) (frontend.CachedMetadataOverlay, bool) {
	if !s.plexMetaOn() || k == 0 {
		return frontend.CachedMetadataOverlay{}, false
	}
	var (
		row  frontend.CachedMetadataOverlay
		ok   bool
		guid string
	)
	if batch, has := ctx.Value(plexMetaCtxKey{}).(plexMetaBatch); has {
		row, ok = batch.rows[k]
		guid = batch.guids[k]
	} else {
		row, ok = s.libraryMetadata().Cached(ctx, k)
		if guidSrc := s.libraryGUIDs(); guidSrc != nil {
			guid = guidSrc.Cached(ctx, k)
		}
	}
	if !ok || row.Empty() || guid == "" || row.GUID != guid {
		return frontend.CachedMetadataOverlay{}, false
	}
	return row, true
}

func (s *Server) plexMetaOverlay(ctx context.Context, k frontend.RatingKey) (frontend.CachedMetadataOverlay, bool) {
	return s.plexMetaCached(ctx, k)
}

func (s *Server) plexMetaRatingAllowed(ctx context.Context, u *frontend.Viewer, t *frontend.Title) bool {
	if !s.needPlexRatingFilter(u) || t == nil {
		return true
	}
	batch, has := ctx.Value(plexMetaCtxKey{}).(plexMetaBatch)
	if !has || !batch.covers([]frontend.RatingKey{t.Key}) {
		batch = s.readPlexTitles(ctx, []frontend.RatingKey{t.Key})
		ctx = context.WithValue(ctx, plexMetaCtxKey{}, batch)
	}
	if batch.unread(t.Key) {
		// The page is read again, and so is a row that is cut from it
		// (shelfSnapshotRevision).
		if buildingHomeScreen(ctx) {
			if pr := FromContext(ctx); pr != nil && pr.cardsUnread != nil {
				pr.cardsUnread.Store(true)
			}
			homeRowLeftOut(ctx, 0)
		} else {
			responseexpiry.From(ctx).MarkUnread()
			responseexpiry.Note(ctx, responseexpiry.Never)
		}
		return false
	}
	row, ok := s.plexMetaCached(ctx, t.Key)
	return s.plexMetaRatingOK(u, t, row, ok)
}

func (s *Server) needPlexRatingFilter(u *frontend.Viewer) bool {
	return u != nil && u.MaxContentRating != "" && s.plexMetaOn()
}

func (s *Server) plexMetaRatingOK(u *frontend.Viewer, t *frontend.Title, row frontend.CachedMetadataOverlay, ok bool) bool {
	if !ok {
		return true
	}
	return frontend.MetadataOverlayTitleAllowed(u, t, row.ContentRating)
}

// withRatingBatch admits a title list using the same cached overlays as rendering.
func (s *Server) withRatingBatch(ctx context.Context, u *frontend.User, titles []frontend.Title) context.Context {
	if !s.needPlexRatingFilter(u) {
		return ctx
	}
	if batch, ok := ctx.Value(plexMetaCtxKey{}).(plexMetaBatch); ok && batch.covers(renderTitleKeys(titles)) {
		return ctx
	}
	return s.withCachedPlexMeta(ctx, titles)
}

// withRatingBatchOf keeps a page-wide rating batch from src (a shared
// admission prepared for several pages) when ctx takes its values
// elsewhere. The batch is per key, not per viewer, so a superset is the
// same data.
func withRatingBatchOf(ctx, src context.Context, titles []frontend.Title) context.Context {
	if batch, ok := src.Value(plexMetaCtxKey{}).(plexMetaBatch); ok && batch.covers(renderTitleKeys(titles)) {
		return context.WithValue(ctx, plexMetaCtxKey{}, batch)
	}
	return ctx
}

func (s *Server) plexMetaRemoteImage(ctx context.Context, key frontend.RatingKey, element string) string {
	switch key.Kind() {
	case frontend.KindMovie, frontend.KindShow, frontend.KindSeason, frontend.KindEpisode:
	default:
		return ""
	}
	o, ok := s.plexMetaCached(ctx, key)
	if !ok {
		return ""
	}
	switch element {
	case "thumb", "poster":
		return o.ThumbURL
	case "art", "background":
		return o.ArtURL
	}
	return ""
}

func plexImageURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() {
		return false
	}
	return frontend.MetadataImageHost(u.Host)
}

func overlayPeople(o frontend.CachedMetadataOverlay, kind string) []frontend.MetadataPerson {
	switch kind {
	case "actor":
		return o.Cast
	case "director":
		return o.Directors
	case "writer":
		return o.Writers
	}
	return nil
}

func applyPlexMetaTitle(t *frontend.Title, o frontend.MetadataOverlay) *frontend.Title {
	cp := *t
	frontend.ApplyMetadataDisplay(&cp, o)
	return &cp
}

func applyPlexMetaDates(t *frontend.Title, m *model.Metadata, o frontend.MetadataOverlay) {
	if o.AvailableAt.IsZero() && o.Year == 0 {
		return
	}
	if t.Type == frontend.TypeSeason {
		return
	}
	if !o.AvailableAt.IsZero() {
		m.OriginallyAvailableAt = o.AvailableAt.Format("2006-01-02")
	}
	if t.Type == frontend.TypeEpisode {
		return
	}
	if o.Year > 0 {
		m.Year = o.Year
	} else if !o.AvailableAt.IsZero() {
		m.Year = o.AvailableAt.Year()
	}
}

// Slugs are Plex catalogue identities, not a formatting of a title. Only use
// the provider's slug when its cached record still matches the verified GUID.
// Non-detail list paths only check the batched plexmeta overlay and never fall
// back to per-item provider-credit lookups.
func (s *Server) verifiedPlexSlug(ctx context.Context, key frontend.RatingKey, allowCredits bool) string {
	if row, ok := s.plexMetaCached(ctx, key); ok && row.Slug != "" {
		return row.Slug
	}
	if allowCredits {
		if credits, ok := s.plexCreditsCached(ctx, key); ok && credits.Slug != "" {
			return credits.Slug
		}
	}
	return ""
}
