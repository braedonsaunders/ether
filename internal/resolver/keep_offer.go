package resolver

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// OfferedForKeep ranks rel, a torrent that an earlier search found, for t by the
// stored profile, as SearchForKeep and a season search rank what they find: with
// the same gates, blocks, pins and limits. The row for t is among those returned
// if Keep would take it, by its torrent: a strict pin of the same one gives the
// pinned row. No indexer is asked. rel can come as it was ranked for
// an episode: it is judged as the whole torrent, with the title IDs its source
// reported (its target has them), and gets t's own target.
func (s *Service) OfferedForKeep(ctx context.Context, t *core.Title, profile string, rel core.Release) ([]core.Release, error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return nil, core.ErrNotFound
	}
	pin, pinned := s.PinFor(t.Key)
	if pinned = pinned && !pin.Fallback; pinned && pin.Release.TorrentInfoHash() != rel.TorrentInfoHash() {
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
	rel = askedAsPack(rel)
	core.NotePrivate(ctx, []core.Release{rel})
	rows, err := s.rankForKeep(ctx, t, profile, nil, normalizedRows, func(_ context.Context, search core.SearchRequest) ([]core.Release, func() error) {
		return normalizedRows(search, []core.Release{rel}), func() error { return nil }
	})
	if pinned && err == core.ErrSourceUnavailable && !core.SearchCoverageFrom(ctx).MissingEvidence() {
		return nil, nil // the pinned one is this torrent, and does not fit
	}
	return rows, err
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
	return s.rankForKeep(ctx, t, profile, nil, s.normalizeSearchResults, func(context.Context, core.SearchRequest) ([]core.Release, func() error) {
		return nil, func() error { return nil }
	})
}

// KeepBars reports whether a rule somebody set for title key keeps rel from it
// now: a block, or a strict pin of another torrent. It reads memory only.
func (s *Service) KeepBars(key core.RatingKey, rel core.Release) bool {
	if pin, ok := s.PinFor(key); ok && !pin.Fallback && pin.Release.TorrentInfoHash() != rel.TorrentInfoHash() {
		return true
	}
	return s.isBadRelease(rel) || s.titleNameBlocked(key, rel.Name) || s.titleReleaseBlocked(key, rel.ID) ||
		rel.Target != nil && rel.Target.PackID != "" && s.titleReleaseBlocked(key, rel.Target.PackID)
}
