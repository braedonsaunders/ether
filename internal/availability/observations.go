package availability

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

// RecordSearch retains descriptors for local reuse. An explicit search or a
// cached answer to it can open the gate for a released title if a source
// passes the owner's quality policy. Search evidence does not verify health.
func (s *Service) RecordSearch(ctx context.Context, t *core.Title, rs []core.Release) error {
	purpose := core.IndexerPurpose(ctx)
	interactive := !core.UnattendedIndexerSearch(ctx) && (core.ExplicitPlay(ctx) ||
		purpose == core.IndexerPurposePlayback || purpose == core.IndexerPurposeConsole || purpose == core.IndexerPurposeDetail)
	return s.recordSearch(ctx, t, rs, interactive)
}

func (s *Service) recordSearch(ctx context.Context, t *core.Title, rs []core.Release, interactive bool) error {
	if t == nil || len(rs) == 0 {
		return nil
	}
	input := s.discoverySnapshot()
	if !input.awaitsCopy(*t) || !t.IsReleased(input.now) && t.Type != core.TypeEpisode {
		return nil
	}
	publication := releasepolicy.MoviePublicationFor(t, input.now)
	// This mark stays, so it waits until the film's dates are known.
	if t.Type == core.TypeMovie && t.Key.Kind() == core.KindMovie && !t.Adult && !publication.AskFirst() {
		real := false
		if judge, ok := s.d.Validator.(interface {
			HomeCopyReal(context.Context, *core.Title, []core.Release) bool
		}); ok {
			real = judge.HomeCopyReal(ctx, t, rs)
		} else {
			real = slices.ContainsFunc(rs, func(r core.Release) bool {
				return releasepolicy.NamesHomeSource(r) && releasepolicy.FitsFilm(t, r)
			})
		}
		if real {
			added, err := insertHomeReleaseSources(ctx, s.db, []core.RatingKey{t.Key})
			if err != nil {
				return err
			}
			if added > 0 {
				s.gateChanged()
			}
		}
	}
	kind := hiddenShows
	if t.Type == core.TypeMovie {
		kind = hiddenMovies
	}
	// Keep the premiere window on the same stronger evidence as the show
	// gate. A search listing alone should not launch a brand-new series.
	premiereWaiting := t.Type == core.TypeEpisode && t.Season == 1 && t.Episode == 1 && input.now.Sub(t.Released) < showEvidence
	canOpen := interactive && s.hasGateTable && !t.Adult &&
		(t.Key.Kind() == core.KindMovie || t.Key.Kind() == core.KindEpisode) && (input.needsEvidence(*t) || t.Released.IsZero()) &&
		input.availability.ModeFor(kind) == config.ModePlayable &&
		!s.isGateOpen(ctx, input.gatePolicy, t.Key)
	cacheOnlyDetail := interactive && core.IndexerPurpose(ctx) == core.IndexerPurposeDetail && core.CachedIndexerSearch(ctx)
	if cacheOnlyDetail && !canOpen {
		return nil
	}
	type observation struct {
		release core.Release
		source  core.ReleaseFeed
	}
	var observations []observation
	var candidates []core.Release
	var candidateRows []int
	for _, r := range rs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.ID == "" {
			continue
		}
		f := input.sources.origin(r)
		if f.ID == "" {
			if r.Indexer == "" || !input.sources.canUseProbeOrigin(r) {
				continue
			}
			f = core.ReleaseFeed{ID: "probe", Name: r.Indexer, Generation: "probe", Protocol: r.Protocol, Supported: true}
		}
		observations = append(observations, observation{r, f})
		r.Protocol = cmp.Or(r.Protocol, f.Protocol)
		if canOpen && s.searchReleaseReachable(input, r, premiereWaiting) {
			if r.Info.Title == "" && r.Name != "" {
				r.Info = releaseparse.Parse(r.Name)
			}
			candidates = append(candidates, r)
			candidateRows = append(candidateRows, len(observations)-1)
		}
	}
	recorded := false
	defer func() {
		if recorded {
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
	}()
	if len(candidates) > 0 {
		if i := s.firstSearchEvidence(core.WithLocalResponse(ctx), t, candidates); i >= 0 && s.currentGatePolicy() == input.gatePolicy {
			row := candidateRows[i]
			match := observations[row]
			// Save the winning descriptor first so a timeout retaining
			// alternatives cannot discard the positive evidence.
			if err := s.remember(ctx, match.source, *t, match.release, input.policy); err == nil {
				recorded = true
				observations = slices.Delete(observations, row, row+1)
				if err := s.openUnchecked(ctx, input.gatePolicy, t, input.now); err != nil {
					s.log.Debug("availability search evidence could not be saved", "error", err)
				}
			}
		}
	}
	// Opening a detail page can reuse a positive cache hit without
	// rewriting every candidate or queuing work on a cache miss.
	if !cacheOnlyDetail {
		ids := map[string][]string{}
		for _, o := range observations {
			ids[o.source.ID] = append(ids[o.source.ID], o.release.ID)
		}
		stored := make(map[string]map[string]seenCopyRow, len(ids))
		for source, ids := range ids {
			rows, err := s.seenCopies(ctx, source, ids)
			if err != nil {
				return err
			}
			stored[source] = rows
		}
		for _, o := range observations {
			if !s.sameCopy(stored[o.source.ID], o.source, *t, o.release) {
				if err := s.rememberNew(ctx, o.source, *t, o.release, input.policy); err != nil {
					return err
				}
			}
			recorded = true
		}
	}
	return nil
}

func (s *Service) searchReleaseReachable(input discoverySnapshot, r core.Release, premiereWaiting bool) bool {
	if !input.usable(r.Protocol) {
		return false
	}
	switch r.Protocol {
	case core.ProtocolTorrent:
		return s.d.CachedRelease != nil && s.d.CachedRelease(r)
	case "", "usenet":
		return !premiereWaiting && (r.NZBURL != "" || r.NZBRef != "")
	default:
		return !premiereWaiting && r.StreamURL != "" && !r.StreamOnDemand && len(r.DebridUncached) == 0
	}
}

func (s *Service) firstSearchEvidence(ctx context.Context, t *core.Title, releases []core.Release) int {
	if v, ok := s.d.Validator.(interface {
		SearchEvidenceCandidate(context.Context, *core.Title, []core.Release) int
	}); ok {
		return v.SearchEvidenceCandidate(ctx, t, releases)
	}
	for i, r := range releases {
		if ctx.Err() != nil {
			break
		}
		if _, reason, err := s.d.Validator.FeedCandidate(ctx, t, r); err == nil && reason == "" {
			return i
		}
	}
	return -1
}

func (s *Service) seedCached(ctx context.Context) error {
	source, ok := s.d.Feeds.(interface {
		CachedReleases(context.Context) ([]core.Release, error)
	})
	if !ok {
		return nil
	}
	ctx, private := core.WithPrivateHashes(ctx)
	rs, err := source.CachedReleases(ctx)
	if err != nil {
		return err
	}
	if err := s.notePrivate(ctx, append(private.Hashes(), privateOf(rs)...)); err != nil {
		return err
	}
	if len(rs) == 0 {
		return nil
	}
	for i := range rs {
		readName(&rs[i])
	}
	feeds := snapshotSources(s.feedSources())
	bySource := map[string][]core.Release{}
	for _, r := range rs {
		if f := feeds.origin(r); f.ID != "" {
			bySource[f.ID] = append(bySource[f.ID], r)
		}
	}
	for id, batch := range bySource {
		if err := s.retainFeed(ctx, feeds.byID[id], batch); err != nil {
			return err
		}
	}
	matches, err := s.d.Catalog.ReleaseMatches(ctx, rs)
	if err != nil {
		return err
	}
	// One local catalogue match pass, no search for the old library or missing items.
	for i, r := range rs {
		for _, t := range matches[i] {
			if err := s.recordSearch(ctx, &t, []core.Release{r}, false); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// readName reads the name of r with the rules of now. What its source said of the
// audio beside the name stays.
func readName(r *core.Release) {
	stated := r.Info.Languages
	r.Info = releaseparse.Parse(r.Name)
	r.Info.Languages = releaseparse.MergeStatedAudio(r.Info, stated)
}

// Preserve unmatched names as well: an episode may enter the local catalogue
// after its upload leaves the feed's first page. Matching later is indexed and
// local; it never fetches every episode of a show.
func (s *Service) retainFeed(ctx context.Context, f core.ReleaseFeed, rs []core.Release) error {
	return s.retain(ctx, f, rs, false)
}

// retainPage is retainFeed for a page that the feed itself brought (fed_rows.go).
// One with nothing but the title's IDs is kept too.
func (s *Service) retainPage(ctx context.Context, f core.ReleaseFeed, rs []core.Release) error {
	return s.retain(ctx, f, rs, true)
}

func (s *Service) retain(ctx context.Context, f core.ReleaseFeed, rs []core.Release, fed bool) error {
	written := false
	defer func() {
		if written {
			s.clearVisibility()
		}
	}()
	kinds, err := store.Applied(ctx, s.db, FedRows, FedRowsStep)
	if err != nil {
		return err
	}
	for batch := range slices.Chunk(rs, 100) { // a feed's page
		if err := ctx.Err(); err != nil {
			return err
		}
		// A cached search can be of the source as it was: what it brought is no
		// use, and must not take the place of what the feed brought since.
		if !fed && !slices.ContainsFunc(s.feedSources(), func(now core.ReleaseFeed) bool { return now.ID == f.ID && now.Generation == f.Generation }) {
			return nil
		}
		ids := make([]string, len(batch))
		for i, r := range batch {
			ids[i] = r.ID
		}
		stored, err := s.seenItems(ctx, f.ID, ids, kinds)
		if err != nil {
			return err
		}
		rows := make([]feedRow, 0, len(batch))
		for _, r := range batch {
			if r.ID == "" {
				continue
			}
			if r.Info.Title == "" && r.Name != "" {
				readName(&r)
			}
			row := feedRow{id: r.ID, name: releaseparse.NormalizeTitle(r.Info.Title), digest: observationDigest(r), seen: s.now().Unix()}
			if fed {
				row.first = row.seen
				if row.keys = releaseparse.FeedKeys(r); row.name == "" && len(row.keys) > 0 {
					row.name = row.keys[0] // of an ID, which no name can be
				}
			}
			if row.name == "" {
				continue
			}
			// One that only a search brought, or that has no keys yet, is not yet stored
			// as a feed's.
			if had, ok := stored[r.ID]; ok && s.seenLately(had.seen) && had.generation == f.Generation && had.title == row.name && materialDigest(had.digest) == materialDigest(row.digest) &&
				(!fed || !kinds || !had.searched && had.keys == releaseparse.FeedKeyRules) {
				continue
			}
			if row.raw, err = s.encode(r); err != nil {
				return err
			}
			rows = append(rows, row)
		}
		if len(rows) == 0 {
			continue
		}
		// One statement cannot write a row twice, and all take them in one order.
		// Of an ID that is there twice the last counts.
		slices.Reverse(rows)
		slices.SortStableFunc(rows, func(a, b feedRow) int { return strings.Compare(a.id, b.id) })
		rows = slices.CompactFunc(rows, func(a, b feedRow) bool { return a.id == b.id })
		written = true
		err = store.RunBackgroundTx(ctx, s.db, func(tx *sql.Tx) error {
			// A generation migration can run between batches.
			if err := s.guardLegacyFeedWrite(ctx, tx, f); err != nil {
				return err
			}
			if kinds {
				return writeFeedRows(ctx, tx, f, rows, fed)
			}
			for _, row := range rows {
				if _, err := tx.ExecContext(ctx, feedItemPlain, row.id, f.ID, f.Generation, row.name, row.raw, row.seen, row.digest); err != nil {
					return err
				}
			}
			return nil
		})
		if errors.Is(err, errFeedGenerationMigrated) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}
