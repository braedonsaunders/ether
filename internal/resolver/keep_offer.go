package resolver

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
)

// OfferedForKeep ranks rel, a torrent or an NZB that an earlier search found, for t by the
// stored profile, as SearchForKeep and a season search rank what they find: with
// the same gates, blocks, pins and limits. The row for t is among those returned
// if Keep would take it, by its torrent: a strict pin of the same one gives the
// pinned row, and the library can give its own, each with what rel says of it. No indexer is asked. rel can come as it was ranked for
// an episode: it is judged as the whole torrent, with the title IDs its source
// reported (its target has them), and gets t's own target.
func (s *Service) OfferedForKeep(ctx context.Context, t *core.Title, profile string, rel core.Release) ([]core.Release, error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return nil, core.ErrNotFound
	}
	pin, pinned := s.PinFor(t.Key)
	if pinned = pinned && !pin.Fallback; pinned && !sameOffer(pin.Release, rel) {
		return nil, nil // the pin chooses another
	}
	ctx, stop := context.WithTimeout(keepLane(ctx), keepSearchTime)
	defer stop()
	ctx, _ = core.WithSearchCoverage(ctx)
	ctx, _, _ = core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	if rel.Target != nil && rel.TitleIDs == (core.IDs{}) {
		rel.TitleIDs = rel.Target.ReportedIDs
	}
	rel.Indexer = cmp.Or(rel.Indexer, s.indexerName(rel.IndexerID))
	rel = askedAsPack(rel)
	core.NotePrivate(ctx, []core.Release{rel})
	said := map[string]core.Release{rel.TorrentInfoHash(): rel}
	rows, err := s.rankForKeep(ctx, t, profile, nil, normalizedRows, said, func(_ context.Context, search core.SearchRequest) ([]core.Release, func() error) {
		return normalizedRows(search, []core.Release{rel}), func() error { return nil }
	})
	if pinned && err == core.ErrKeepUnranked && !core.SearchCoverageFrom(ctx).MissingEvidence() {
		return nil, nil // the pinned one is this release, and does not fit
	}
	return rows, err
}

// indexerName is what the enabled indexer id is called, by which rules know it.
func (s *Service) indexerName(id string) string {
	if dir, ok := s.indexer.(core.IndexerDirectory); ok {
		for _, ix := range dir.EnabledIndexers() {
			if ix.IndexerID == id {
				return ix.Indexer
			}
		}
	}
	return ""
}

// sameOffer reports that two releases are one: the same torrent, or what one indexer
// calls the same.
func sameOffer(a, b core.Release) bool {
	if ha, hb := a.TorrentInfoHash(), b.TorrentInfoHash(); ha != "" || hb != "" {
		return ha == hb
	}
	return a.IndexerID == b.IndexerID && a.GUID != "" && a.GUID == b.GUID
}

// StoredForKeep ranks what the library has for t by the stored profile, as
// SearchForKeep ranks it among what it finds. No indexer is asked.
func (s *Service) StoredForKeep(ctx context.Context, t *core.Title, profile string) ([]core.Release, error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return nil, core.ErrNotFound
	}
	ctx, stop := context.WithTimeout(keepLane(ctx), keepSearchTime)
	defer stop()
	ctx, _ = core.WithSearchCoverage(ctx)
	ctx, _, _ = core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	return s.rankForKeep(ctx, t, profile, nil, s.normalizeSearchResults, nil, func(context.Context, core.SearchRequest) ([]core.Release, func() error) {
		return nil, func() error { return nil }
	})
}

// KeepBars reports whether a rule somebody set for title key keeps rel from it
// now: a block, or a strict pin of another torrent. It reads memory only.
func (s *Service) KeepBars(key core.RatingKey, rel core.Release) bool {
	if pin, ok := s.PinFor(key); ok && !pin.Fallback && pin.Release.TorrentInfoHash() != rel.TorrentInfoHash() {
		return true
	}
	return s.isBadRelease(rel) || s.titleNameBlocked(key, rel.Name) || s.titleReleaseBlocked(key, rel) ||
		rel.Target != nil && rel.Target.PackID != "" && s.titleReleaseBlocked(key, core.Release{ID: rel.Target.PackID})
}

// RankFedForKeep ranks rows, all that feeds brought and that can be of these
// titles, for each of them: for an episode as ReviewSeasonForKeep ranks what a
// search for its season found, for a film as ReviewForKeep does, but without the
// library's. It causes no request at all. Where the ranking would need one the
// title's Err says so, which is not the same as nothing: core.ErrSourceUnavailable
// if numbers or names of an anime are not loaded yet, another for good if a rule of
// a plugin counts. Only a row
// whose year or ID is not the title's, and would have to be asked about, is left
// out alone, unless a search asked before. Between two titles it asks giveWay
// whether somebody waits, and returns what it has.
func (s *Service) RankFedForKeep(ctx context.Context, titles []core.KeepSeasonEpisode, rows []core.Release, giveWay func() bool) []core.KeepSeasonReview {
	if core.ExplicitPlay(ctx) {
		return nil
	}
	ctx = keepLane(core.WithLocalResponse(ctx))
	ctx, _, _ = core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	core.NotePrivate(ctx, rows)
	rows = slices.DeleteFunc(seasonRows(rows), func(r core.Release) bool { return r.Protocol != core.ProtocolTorrent }) // an NZB is found by a search
	var out []core.KeepSeasonReview
	for i, t := range titles {
		if ctx.Err() != nil || i > 0 && giveWay() {
			break
		}
		var review core.KeepSeasonReview
		review.Eligible, review.Err = s.rankFed(ctx, t, rows, &review.KeepReview)
		out = append(out, review)
	}
	return out
}

// errPluginRanking says that the feeds have no answer, now or later.
var errPluginRanking = errors.New("a plugin has a say in the ranking, and is not asked")

func (s *Service) rankFed(ctx context.Context, e core.KeepSeasonEpisode, rows []core.Release, review *core.KeepReview) ([]core.Release, error) {
	t := e.Title
	if t == nil {
		return nil, core.ErrNotFound
	}
	if _, ok := s.KeepSeason(t); !ok && t.Type != core.TypeMovie {
		return nil, core.ErrNotFound
	}
	p, ok := core.FindProfile(s.qualityCfg().Profiles, e.Profile)
	if ok && usesPluginRanking(p) {
		return nil, errPluginRanking
	}
	pin, pinned := s.PinFor(t.Key)
	pinned = pinned && !pin.Fallback
	// Two feeds can list one torrent, and one of them may be left out. The pinned
	// release may come from any.
	rule := s.sourceRule(p, true)
	rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool {
		return !rule.takes(r) && !(pinned && r.TorrentInfoHash() != "" && r.TorrentInfoHash() == pin.Release.TorrentInfoHash())
	})
	brought := map[string]core.Release{}
	for _, r := range rows {
		hash := r.TorrentInfoHash()
		if had, twice := brought[hash]; hash != "" && (!twice || r.Private && !had.Private) {
			brought[hash] = r
		}
	}
	if pinned {
		if _, ok := brought[pin.Release.TorrentInfoHash()]; !ok {
			review.Strict = true
			return nil, nil // it chooses another
		}
	}
	ctx, stop := context.WithTimeout(ctx, keepSearchTime)
	defer stop()
	ctx, coverage := core.WithSearchCoverage(core.WithHomeSince(ctx, e.HomeSince))
	ranked, err := s.rankSeasonRows(ctx, t, e.Profile, review, nil, brought, func() ([]core.Release, error) { return rows, nil })
	if review.Strict && err == core.ErrKeepUnranked && !coverage.MissingEvidence() {
		return nil, nil // the pinned one is among them, and does not fit
	}
	// The pin can be another by now.
	ranked = slices.DeleteFunc(ranked, func(r core.Release) bool {
		_, ok := brought[r.TorrentInfoHash()]
		return !ok && r.Protocol == core.ProtocolTorrent
	})
	for i := range ranked {
		ranked[i].Private = ranked[i].Private || brought[ranked[i].TorrentInfoHash()].Private
	}
	return ranked, err
}

// LoadAnimeNames has what the ranking of t, an anime show or an episode of one,
// needs of the anime databases loaded in the background, as a search of Keep does
// that misses it. It asks no indexer.
func (s *Service) LoadAnimeNames(t *core.Title) {
	if s.animeIDs == nil || s.bgCtx == nil || t == nil {
		return
	}
	req := searchRequestFor(t)
	if t.Type == core.TypeShow {
		order := t.EpisodeOrder.Normalized()
		req = core.SearchRequest{Type: core.TypeEpisode, IDs: t.IDs, Anime: true, Season: 1, Episode: 1, EpisodeSource: order.Source, EpisodeOrder: order}
	}
	if req.AnimeEpisode() {
		s.enqueueSeaDexMapping(true, seaDexLookupKey(req), req)
	}
}

// KeepAnimeNames are the names an anime database has for show t and its parts, in
// the order by air date, from memory. known is false while they are not loaded.
func (s *Service) KeepAnimeNames(t *core.Title) (names []string, known bool) {
	memory, ok := s.animeIDs.(interface {
		EntriesMemory(core.SearchRequest) ([]animemap.Entry, uint64)
	})
	if !ok || t == nil {
		return nil, s.animeIDs == nil
	}
	order := t.EpisodeOrder.Normalized()
	if order.Kind != core.OrderAired {
		return nil, true // its parts are those of the order by air date
	}
	entries, loaded := memory.EntriesMemory(core.SearchRequest{Type: core.TypeEpisode, IDs: t.IDs, Anime: true, Season: 1, Episode: 1, EpisodeSource: order.Source, EpisodeOrder: order})
	for _, e := range entries {
		if episodic(e) {
			names = append(names, e.Names...)
		}
	}
	return names, loaded != 0
}

// AnimeNamesHeld is KeepAnimeNames for a question that must miss no name: in every order of
// the episodes, since the names do not depend on it, with those of its films and specials, and from a map that is out of date or
// was only read from the disk. known is false when there is no map at all.
func (s *Service) AnimeNamesHeld(t *core.Title) (names []string, known bool) {
	cached, ok := s.animeIDs.(interface {
		EntriesCached(core.SearchRequest) ([]animemap.Entry, uint64)
	})
	if !ok || t == nil {
		return nil, s.animeIDs == nil
	}
	entries, loaded := cached.EntriesCached(core.SearchRequest{Type: core.TypeEpisode, IDs: t.IDs, Anime: true, Season: 1, Episode: 1})
	for _, e := range entries {
		names = append(names, e.Names...)
	}
	return names, loaded != 0
}

// KnownForKeep is rel, a torrent that somebody else says is t's, as a row for t: with
// t's own target, by which its file is chosen, unless its name is another season's. The profile has no say in it: nobody
// chooses it, it is there. ok is false if a block or a strict pin keeps it from the
// title now (KeepBars). An error says that it cannot tell the title's numbers yet; what
// of an anime is not loaded is loaded in the background then. It asks nobody.
func (s *Service) KnownForKeep(ctx context.Context, t *core.Title, rel core.Release) (_ core.Release, ok bool, _ error) {
	if t == nil || core.ExplicitPlay(ctx) || rel.TorrentInfoHash() == "" {
		return core.Release{}, false, nil
	}
	ctx, coverage := core.WithSearchCoverage(keepLane(ctx))
	rel = askedAsPack(rel)
	rows := normalizedRows(s.numberedRequest(ctx, s.searchRequest(ctx, t), true), []core.Release{rel})
	if coverage.MissingEvidence() {
		s.LoadAnimeNames(t)
		return core.Release{}, false, core.ErrSourceUnavailable
	}
	if len(rows) != 1 || s.KeepBars(t.Key, rows[0]) {
		return core.Release{}, false, nil
	}
	rows[0].InfoHash = rel.TorrentInfoHash()
	return rows[0], true, nil
}
