package resolver

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// withOtherNumbers aims copies at the episode that count the seasons in another way
// than Ether, by the same rule that tied them to it when they came from the feed. A
// copy that this rule gives to another episode is no longer this one's.
func (s *Service) withOtherNumbers(ctx context.Context, req core.SearchRequest, rels []core.Release) []core.Release {
	if s.episodeNumbers == nil || req.Type != core.TypeEpisode || req.Season < 1 || req.Episode < 1 || req.DisableSeasonSplits || req.ManualQuery != "" {
		return rels
	}
	show := req.ArrTitleKey
	if show.Kind() != core.KindShow {
		if req.IDs.TMDB <= 0 {
			return rels
		}
		show = core.ShowKey(req.IDs.TMDB)
	}
	var numbers *releasepolicy.EpisodeNumbers
	out := rels
	for i, rel := range rels {
		if rel.Info.Title == "" {
			rel.Info = releaseparse.Parse(rel.Name)
		}
		if _, _, single := releasepolicy.SingleNumber(rel.Info); !single || episodeMatchesRequest(rel.Info, req) {
			continue
		}
		if numbers == nil {
			known, err := s.episodeNumbers(ctx, show)
			if err != nil {
				return rels
			}
			numbers = &known
		}
		ep, ok := numbers.Find(rel)
		switch {
		case !ok:
			continue
		case ep.Season == req.Season && ep.Episode == req.Episode:
			rel = targetSeasonSplit(rel, req)
		case rel.Target != nil && rel.Target.SeasonSplit:
			rel.Target = nil
		default:
			continue
		}
		if &out[0] == &rels[0] {
			out = slices.Clone(rels)
		}
		out[i] = rel
	}
	return out
}
