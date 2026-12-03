package resolver

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// Some series are one season on TMDB while releases number a later part as a
// season of its own, in one of two ways: counting again from E01, or keeping
// the episode count running (S02E13 for the thirteenth episode). The same name
// can then mean two episodes, so a release is only accepted for an episode when
// its number has a single reading, its episode title says so, or other episodes
// published the same way show which count it uses.

type seasonSplitKey struct{}

// withSeasonSplit lets a search for one title widen to later-season numbers: it
// is for Play and the owner's release search, which can afford the queries. It
// notes the viewer's first audio language when that is not the title's original
// one, so results lacking it are widened too.
func withSeasonSplit(ctx context.Context, wanted []string, t *core.Title) context.Context {
	language := ""
	if orig := titleOriginalLanguage(t); len(wanted) > 0 && orig != "" && releaseparse.LanguageMatch(orig, wanted[0]) == releaseparse.LanguageNoMatch {
		language = wanted[0]
	}
	return context.WithValue(ctx, seasonSplitKey{}, language)
}

// splitStyle is how releases published alike count the later season.
type splitStyle int

const (
	styleUnknown splitStyle = iota
	styleRestarts
	styleContinues
	styleMixed
)

// splitNumber is the episode number of a single-episode release of this series
// in the later season.
func splitNumber(rel core.Release, req core.SearchRequest, split core.SeasonSplit) (int, bool) {
	info := rel.Info
	if info.FullSeason || info.Cour > 0 || len(info.AbsoluteEpisodes) > 0 ||
		len(info.Seasons) != 1 || info.Seasons[0] != split.Season || len(info.Episodes) != 1 ||
		!numberingTitleMatches(rel, req) {
		return 0, false
	}
	return info.Episodes[0], true
}

// splitReadings are the catalogue episodes number n can mean: counting again
// from the part's first episode, and counting on. Zero means not possible.
func splitReadings(n int, split core.SeasonSplit) (restarts, continues int) {
	if n >= 1 && n <= split.Length {
		restarts = split.Offset + n
	}
	if n > split.Offset && n <= split.Offset+split.Length {
		continues = n
	}
	return restarts, continues
}

// splitStyles learns each naming style's count from the numbers that have only
// one reading.
func splitStyles(req core.SearchRequest, split core.SeasonSplit, evidence []core.Release) map[string]splitStyle {
	styles := map[string]splitStyle{}
	for _, rel := range evidence {
		n, ok := splitNumber(rel, req, split)
		if !ok || rel.Info.Group == "" {
			continue
		}
		restarts, continues := splitReadings(n, split)
		if (restarts == 0) == (continues == 0) {
			continue
		}
		style, _, ok := releaseparse.EpisodeNameParts(rel.Name)
		if !ok {
			continue
		}
		seen := styleRestarts
		if continues != 0 {
			seen = styleContinues
		}
		if prev := styles[style]; prev != styleUnknown && prev != seen {
			seen = styleMixed
		}
		styles[style] = seen
	}
	return styles
}

// titledEpisode is the episode whose title the release name carries, 0 when it
// names none that is known.
func titledEpisode(name string, req core.SearchRequest, split core.SeasonSplit) int {
	if releaseparse.EpisodeTitleEvidence(name, req.EpisodeTitle) || releaseparse.EpisodeTitleEvidence(name, split.Titles[req.Episode]) {
		return req.Episode
	}
	for episode, title := range split.Titles {
		if episode != req.Episode && releaseparse.EpisodeTitleEvidence(name, title) {
			return episode
		}
	}
	return 0
}

// provesSplitEpisode reports that a later-season release is the requested
// episode and cannot reasonably be another one.
func provesSplitEpisode(rel core.Release, req core.SearchRequest, split core.SeasonSplit, styles map[string]splitStyle) bool {
	n, ok := splitNumber(rel, req, split)
	if !ok {
		return false
	}
	restarts, continues := splitReadings(n, split)
	if restarts != req.Episode && continues != req.Episode {
		return false
	}
	switch titledEpisode(rel.Name, req, split) {
	case req.Episode:
		return true
	case 0:
	default:
		return false
	}
	if restarts == 0 || continues == 0 {
		return true
	}
	// Both counts are possible. A title that is not recognised may well name
	// the other episode, so only an untitled name follows its style.
	style, subtitle, ok := releaseparse.EpisodeNameParts(rel.Name)
	if !ok || subtitle != "" || rel.Info.Group == "" {
		return false
	}
	switch styles[style] {
	case styleRestarts:
		return restarts == req.Episode
	case styleContinues:
		return continues == req.Episode
	}
	return false
}

// seasonSplitTarget reports a release already proven to be the requested
// episode under a later season's number.
func seasonSplitTarget(rel core.Release, req core.SearchRequest) bool {
	t := rel.Target
	if t == nil || !t.SeasonSplit || req.Type != core.TypeEpisode || t.CanonicalSeason != req.Season || t.CanonicalEpisode != req.Episode {
		return false
	}
	info := rel.Info
	if info.Title == "" {
		info = releaseparse.Parse(rel.Name)
	}
	return releaseparse.EpisodeMatches(info, t.Season, t.Episode)
}

// targetSeasonSplit aims a proven release at its own number, keeping the
// catalogue identity for playback's file checks.
func targetSeasonSplit(rel core.Release, req core.SearchRequest) core.Release {
	aliased := req
	aliased.AltSeason, aliased.AltEpisode = 0, 0
	aliased.ReleaseAliases = []core.EpisodeNumber{{Season: rel.Info.Seasons[0], Episode: rel.Info.Episodes[0]}}
	aliased.ReleasePackTargets, aliased.ReleaseNumberingKnown = nil, false
	aliased.Cour, aliased.CourEpisode, aliased.CourTVDBSeason, aliased.CourTVDBEpisode = 0, 0, 0, 0
	rel.Target = nil
	rel = withTarget(rel, aliased)
	rel.Target.SeasonSplit = true
	return rel
}

// addProvenSplit returns results with the releases in evidence that are proven
// to be the requested episode, only those in language when one is given. It
// never removes or re-judges anything else.
func addProvenSplit(req core.SearchRequest, split core.SeasonSplit, results, evidence []core.Release, language string) []core.Release {
	styles := splitStyles(req, split, evidence)
	out := slices.Clone(results)
	for _, rel := range evidence {
		if !inLanguage(rel, language) || !provesSplitEpisode(rel, req, split, styles) {
			continue
		}
		i := slices.IndexFunc(out, func(r core.Release) bool { return r.ID == rel.ID })
		switch {
		case i < 0:
			out = append(out, targetSeasonSplit(rel, req))
		case !seasonSplitTarget(out[i], req):
			out[i] = targetSeasonSplit(rel, req)
		}
	}
	return out
}

// servesViewer reports that results already hold this episode, in language
// when one is given.
func servesViewer(results []core.Release, req core.SearchRequest, language string) bool {
	for _, rel := range results {
		if !seasonSplitTarget(rel, req) && !(numberingTitleMatches(rel, req) && episodeMatchesRequest(rel.Info, req)) {
			continue
		}
		if inLanguage(rel, language) {
			return true
		}
	}
	return false
}

// inLanguage reports that a release declares language, or that none is asked.
func inLanguage(rel core.Release, language string) bool {
	return language == "" || slices.ContainsFunc(rel.Info.Languages, func(l string) bool {
		return releaseparse.LanguageMatch(l, language) != releaseparse.LanguageNoMatch
	})
}

// addSeasonSplit widens an episode search to the later-season numbers releases
// may use for it, when the results lack the episode or the viewer's audio
// language. When only the language is missing, it adds only releases in that
// language: the others would change which release in another language plays
// (a higher resolution can outrank the one the search already found) without
// giving the viewer theirs.
func (s *Service) addSeasonSplit(ctx context.Context, req core.SearchRequest, results []core.Release, fresh bool) []core.Release {
	language, wanted := ctx.Value(seasonSplitKey{}).(string)
	if !wanted || s.seasonSplit == nil || req.Type != core.TypeEpisode || req.Season != 1 || req.Episode <= 1 ||
		req.EpisodeSource == core.MetadataTVDB || req.IDs.TMDB <= 0 ||
		core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx) {
		return results
	}
	if servesViewer(results, req, language) {
		return results
	}
	split, ok, err := s.seasonSplit(ctx, req)
	if err != nil {
		s.log.Debug("season split unavailable", "show", req.IDs.TMDB, "err", err)
	}
	if err != nil || !ok {
		return results
	}
	only := ""
	if servesViewer(results, req, "") {
		only = language
	}
	evidence := slices.Clone(results)
	out := addProvenSplit(req, split, results, evidence, only)
	// These queries are extra: neither progressive preparation, which judges
	// by the catalogue numbers, nor the title's availability depends on them.
	extra := context.WithValue(ctx, searchPreparationKey{}, (*searchPreparation)(nil))
	season := core.AliasSearchRequest(req, core.EpisodeNumber{Season: split.Season})
	season.EpisodeTitle = ""
	searches := []func(context.Context) []core.Release{
		func(ctx context.Context) []core.Release {
			found, _, err := s.searchCached(ctx, season, fresh)
			if err != nil {
				return nil
			}
			return found
		},
		func(ctx context.Context) []core.Release { return s.searchSeasonPacks(ctx, season, fresh) },
		func(ctx context.Context) []core.Release {
			found, _ := s.searchRescue(ctx, req)
			return found
		},
	}
	for _, search := range searches {
		if ctx.Err() != nil || servesViewer(out, req, language) {
			break
		}
		searchCtx, _ := core.WithSearchCoverage(extra)
		evidence = append(evidence, novelReleases(evidence, search(searchCtx))...)
		out = addProvenSplit(req, split, results, evidence, only)
	}
	s.keepSeasonSplit(req, out)
	return out
}

// keepSeasonSplit stores proven releases with the episode's cached search, so
// the version picker and later plays see them without asking again.
func (s *Service) keepSeasonSplit(req core.SearchRequest, results []core.Release) {
	key := searchCacheKey(req)
	changed := false
	s.mu.Lock()
	if e, ok := s.searchCache[key]; ok {
		merged := slices.Clone(e.results)
		for _, rel := range results {
			if !seasonSplitTarget(rel, req) {
				continue
			}
			i := slices.IndexFunc(merged, func(r core.Release) bool { return r.ID == rel.ID })
			switch {
			case i < 0:
				merged = append(merged, rel)
			case !seasonSplitTarget(merged[i], req):
				merged[i] = rel
			default:
				continue
			}
			changed = true
		}
		if changed {
			e.results = merged
			s.searchCache[key] = e
		}
	}
	s.mu.Unlock()
	if changed {
		s.InvalidateDetailVariants()
	}
}
