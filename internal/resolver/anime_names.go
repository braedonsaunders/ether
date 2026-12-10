package resolver

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func episodic(e animemap.Entry) bool { return e.Kind == "TV" || e.Kind == "ONA" }

func sharedID(a, b map[string]int64) bool {
	for db, id := range a {
		if id > 0 && b[db] == id {
			return true
		}
	}
	return false
}

// Select the authoritative season tier before comparing offsets. Equal-offset
// records may describe one entry through a chain of shared provider IDs.
func targetEntries(entries []animemap.Entry, req core.SearchRequest) []animemap.Entry {
	fribb := slices.ContainsFunc(entries, func(e animemap.Entry) bool { return e.Fribb && episodic(e) && e.Season == req.Season })
	tvSeason := slices.ContainsFunc(entries, func(e animemap.Entry) bool {
		return e.Season == req.Season && (!fribb || e.Fribb) && e.Kind == "TV"
	})
	best := -1
	var tied []animemap.Entry
	for _, e := range entries {
		if !episodic(e) || e.Season != req.Season || fribb && !e.Fribb || tvSeason && e.Kind != "TV" || e.Offset < 0 || e.Offset >= req.Episode {
			continue
		}
		if e.Offset > best {
			best = e.Offset
			tied = tied[:0]
		}
		if e.Offset == best {
			tied = append(tied, e)
		}
	}
	if len(tied) == 0 {
		return nil
	}
	for _, e := range entries {
		if (fribb && !e.Fribb) || !episodic(e) || e.Season != req.Season {
			continue
		}
		if e.Offset == best && e.Kind != tied[0].Kind {
			return nil
		}
		if (!tvSeason || e.Kind == "TV") && e.Offset >= 0 && e.Offset < best && e.EpisodeCount >= req.Episode-e.Offset {
			return nil
		}
	}
	ids := entryGroupIDs(tied, req.Episode-best)
	if ids == nil {
		return nil
	}
	if fribb {
		primary := tied
		for _, e := range entries {
			if !e.Fribb && e.Season == req.Season && e.Offset == best && e.Kind == tied[0].Kind && sharedID(ids, e.IDs) {
				tied = append(tied, e)
			}
		}
		// Conflicting secondary records cannot override the authoritative group.
		if len(primary) != len(tied) && entryGroupIDs(tied, req.Episode-best) == nil {
			return primary
		}
	}
	return tied
}

func entryGroupIDs(tied []animemap.Entry, episode int) map[string]int64 {
	ids := map[string]int64{}
	count := 0
	for i := range tied {
		if i > 0 {
			j := slices.IndexFunc(tied[i:], func(e animemap.Entry) bool { return sharedID(ids, e.IDs) })
			if j < 0 {
				return nil
			}
			tied[i], tied[i+j] = tied[i+j], tied[i]
		}
		e := tied[i]
		if e.Kind != tied[0].Kind || e.EpisodeCount > 0 && (episode > e.EpisodeCount || count > 0 && count != e.EpisodeCount) {
			return nil
		}
		count = max(count, e.EpisodeCount)
		for db, id := range e.IDs {
			if id <= 0 {
				continue
			}
			if ids[db] > 0 && ids[db] != id {
				return nil
			}
			ids[db] = id
		}
	}
	return ids
}

func (s *Service) cachedAnimeEntries(req core.SearchRequest) ([]animemap.Entry, uint64) {
	if !req.AnimeEpisode() || s == nil {
		return nil, 0
	}
	mapper, ok := s.animeIDs.(interface {
		EntriesCached(core.SearchRequest) ([]animemap.Entry, uint64)
	})
	if !ok {
		return nil, 0
	}
	return mapper.EntriesCached(req)
}

func (s *Service) withAnimeNames(req core.SearchRequest, t *core.Title) core.SearchRequest {
	if !req.AnimeEpisode() || req.AnimeNames() != nil {
		return req
	}
	entries, generation := s.cachedAnimeEntries(req)
	targets := targetEntries(entries, req)
	if len(targets) == 0 {
		return req
	}
	var target, sibling, otherCour []string
	for _, e := range targets {
		target = append(target, e.Names...)
	}
	base := baseSeriesTitles(t, req)
	for _, e := range entries {
		if episodic(e) && (e.Season == req.Season || e.Season < 0 || e.Season == 1 && e.Offset == 0) {
			// Opening entries and other cours can carry series-wide translations.
			// Their names alone cannot admit a release or establish a contradiction.
			otherCour = append(otherCour, e.Names...)
		} else {
			sibling = append(sibling, e.Names...)
		}
	}
	if len(target)+len(sibling) == 0 {
		return req
	}
	// Deduplicate in ownership order. Other cours protect shared names
	// from vetoes without adding them to the target's accepted titles.
	tested := map[string]bool{"": true}
	distinct := func(seen map[string]bool, names []string) []string {
		var out []string
		for _, n := range names {
			if !seen[n] {
				out = append(out, n)
				seen[n] = true
			}
		}
		return out
	}
	protected := distinct(tested, append(base, target...))
	// A flat catalogue alias can name a sequel or film. Keep its presence
	// independent of the mapping's evidence about which entry owns it.
	aliasSeen := maps.Clone(tested)
	var aliases []string
	if t != nil {
		aliases = distinct(aliasSeen, t.ShowAlternativeTitles)
	}
	aliases = append(aliases, distinct(aliasSeen, req.AlternativeTitles)...)
	shared := slices.Concat(protected, distinct(tested, otherCour))
	sibling = distinct(tested, sibling)
	sibling = slices.DeleteFunc(sibling, func(name string) bool {
		label := identityWords(name)
		// A standalone modifier such as OVA is also generic as an entry name.
		return releaseparse.TitleTooGeneric(name) || isGenericSeasonLabel("season "+label)
	})

	classify := func(info core.ReleaseInfo, extraAliases []string, seasonSuffix bool) (bool, string) {
		season := 0
		if seasonSuffix {
			season = req.Season
		}
		stems := animeNameForms(info.Title, season)
		for _, stem := range stems {
			if matchedAnimeName(stem, protected) != "" {
				return true, ""
			}
		}
		sharedName := func(form string) bool {
			return matchedAnimeName(form, shared) != ""
		}
		for _, stem := range stems {
			for _, name := range sibling {
				if releaseparse.EpisodeSeriesMatches(stem, name) && !slices.ContainsFunc(animeNameForms(name, season), sharedName) {
					return false, name
				}
			}
		}
		for _, stem := range stems {
			info.Title = stem
			if matchesAlternativeTitle(info, aliases) || matchesAlternativeTitle(info, extraAliases) {
				return true, ""
			}
		}
		return false, ""
	}
	// A batch repeatedly sees the same series stems across release groups.
	// Bound the per-request cache; full or long keys simply use the matcher.
	type key struct {
		stem         string
		seasonSuffix bool
	}
	type evidence struct {
		target  bool
		sibling string
	}
	var mu sync.Mutex
	seen := map[key]evidence{}
	match := func(info core.ReleaseInfo, candidate core.SearchRequest) (bool, string) {
		k := key{info.Title, req.Season >= 2 && len(info.Seasons) == 0 && (len(info.Episodes) > 0 || info.AirDate != "")}
		if !slices.Equal(candidate.AlternativeTitles, req.AlternativeTitles) {
			return classify(info, candidate.AlternativeTitles, k.seasonSuffix)
		}
		mu.Lock()
		hit, ok := seen[k]
		mu.Unlock()
		if ok {
			return hit.target, hit.sibling
		}
		allowed, foreign := classify(info, nil, k.seasonSuffix)
		if len(k.stem) <= 512 {
			mu.Lock()
			if len(seen) < 256 {
				seen[k] = evidence{allowed, foreign}
			}
			mu.Unlock()
		}
		return allowed, foreign
	}
	return req.WithAnimeNames(&core.AnimeEntryNames{Generation: generation, Match: match})
}

func animeNameForms(name string, season int) []string {
	forms := []string{name}
	if stripped, ok := releaseparse.StripTrailingLanguage(name); ok {
		forms = append(forms, stripped)
	}
	if stripped, ok := stripTrailingSeasonNumber(name, season); ok {
		forms = append(forms, stripped)
	}
	return forms
}

func matchedAnimeName(stem string, names []string) string {
	for _, name := range names {
		if name != "" && releaseparse.EpisodeSeriesMatches(stem, name) {
			return name
		}
	}
	return ""
}

func animeReleaseNames(rel core.Release, req core.SearchRequest) (bool, string) {
	match := req.AnimeNames().Match
	allowed, sibling := match(rel.Info, req)
	if sibling == "" && (rel.FileName != "" || rel.TorrentName != "") {
		for _, raw := range []string{rel.Name, rel.TorrentName, rel.FileName} {
			if raw != "" {
				if _, name := match(releaseparse.Parse(raw), req); name != "" {
					return false, name
				}
			}
		}
	}
	return allowed, sibling
}

// Exact single-episode coordinates can come from the indexer for an obfuscated NZB.
func animeNamelessEpisode(rel core.Release, req core.SearchRequest) bool {
	i := rel.Info
	return !i.FullSeason && slices.Equal(i.Seasons, []int{req.Season}) && slices.Equal(i.Episodes, []int{req.Episode}) &&
		releaseparse.SeriesTitleUnknown(i.Title) && !slices.ContainsFunc([]string{rel.Name, rel.TorrentName, rel.FileName}, func(raw string) bool {
		return raw != "" && !releaseparse.SeriesTitleUnknown(releaseparse.Parse(raw).Title)
	})
}

func animeStemlessMatch(rel core.Release, req core.SearchRequest) bool {
	parts := stemlessEpisode().FindStringSubmatch(rel.Name)
	if len(parts) == 0 || !releaseparse.ExactNumberedEpisode(rel.Name, releaseparse.Parse(rel.Name), req.Season, req.Episode) {
		return false
	}
	want := releaseparse.NormalizeTitle(req.EpisodeTitle)
	return want != "" && releaseparse.NormalizeTitle(strings.TrimSpace(parts[1])) == want
}

var stemlessEpisode = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)^s[0-9]+e[0-9]+[ ._-]+(.+?)(?: +\[(?:[0-9a-f]{8}|[0-9]{3,4}p)\])*(?:\.(?:mkv|mp4|avi|webm|m4v))?$`)
})

const deferredAnimeEpisode = "episode identified only by ID; awaiting completed search"

// finalAnimeEpisode runs after the named slate and rescue have been exhausted.
// Recheck the full pool because health limits can leave named candidates untried.
func (s *Service) finalAnimeEpisode(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, results []core.Release, route *usenetRouting, trace *Trace, searchedFeed bool) (*core.Resolution, error) {
	traces := trace.Candidates
	if route != nil && !route.only {
		if !route.fallback {
			route.completedAnimePool = &results
			return nil, nil
		}
		if route.completedAnimePool == nil {
			return nil, nil
		}
		results = append(slices.Clone(results), novelReleases(results, *route.completedAnimePool)...)
		traces = slices.Concat(route.first.Candidates, traces)
		ctx = context.WithValue(ctx, usenetRoutingKey{}, (*usenetRouting)(nil))
	}
	if !slices.ContainsFunc(traces, func(c CandidateTrace) bool { return c.Reason == deferredAnimeEpisode }) {
		return nil, nil
	}
	if !searchedFeed && s.discovered != nil {
		feed := filterOutPlaceholders(s.discovered(ctx, req.Title))
		core.NotePrivate(ctx, feed)
		results = append(slices.Clone(results), novelReleases(results, feed)...)
	}
	req.Prefer = ""
	req.Exclude = slices.Clone(req.Exclude)
	for _, c := range traces {
		if c.Attempted && c.Rejected && (c.err == nil || permanentGrabFailure(c.err) || errors.Is(c.err, core.ErrNotCached)) {
			req.Exclude = append(req.Exclude, c.ReleaseID)
		}
	}
	cands, _, err := s.rankCandidatesWith(ctx, req, search, profile, expandReleaseFallbacks(results), trace, "", rankEnv{animeIDOnly: new(bool)})
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	idx, payload, err := s.validateCandidates(ctx, cands, trace, s.resolverCfg().HealthRace)
	if err != nil || idx < 0 {
		return nil, err
	}
	return s.acceptResolution(ctx, req.Title.Key, cands, idx, payload, trace), nil
}
