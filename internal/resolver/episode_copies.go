package resolver

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

const (
	// episodeFactsTTL is how long what a series says about a season answers for the
	// next look.
	episodeFactsTTL = time.Minute
	// episodeDoubtOver is how long after its listed day nobody asks any more in
	// which order an episode's copies came.
	episodeDoubtOver = 60 * 24 * time.Hour
	// episodeEvidenceOver is the same where a copy is asked to show the episode: one of
	// an old series of that name never does.
	episodeEvidenceOver = 366 * 24 * time.Hour
)

type seasonOf struct {
	show   core.RatingKey
	season int
}

type knownEpisodeFacts struct {
	facts releasepolicy.EpisodeFacts
	until time.Time
}

// copyUses says for each release what it is good for as a copy of the title, and nil
// when the question doesn't arise.
func (s *Service) copyUses(ctx context.Context, t *core.Title, namesakes []core.Title, rels []core.Release, fits []bool, evidence []core.Release) []releasepolicy.CopyJudgement {
	if t != nil && t.Type == core.TypeEpisode {
		return s.playedEpisodeUses(ctx, t, rels)
	}
	return s.filmUses(ctx, t, namesakes, rels, fits, evidence)
}

func (s *Service) playedEpisodeUses(ctx context.Context, t *core.Title, rels []core.Release) []releasepolicy.CopyJudgement {
	if t.Released.IsZero() && t.EpisodeAirDate.IsZero() {
		return nil // nobody can say when it was out, and it is shown already
	}
	return s.episodeUses(ctx, t, rels, episodeDoubtOver)
}

func (s *Service) rankedEpisodeUses(ctx context.Context, t *core.Title, rels []core.Release, env rankEnv) []releasepolicy.CopyJudgement {
	if env.episodeUses == nil {
		return s.playedEpisodeUses(ctx, t, rels)
	}
	uses := make([]releasepolicy.CopyJudgement, len(rels))
	for i, r := range rels {
		uses[i] = env.episodeUses[r.ID]
	}
	return uses
}

func (s *Service) episodeUses(ctx context.Context, t *core.Title, rels []core.Release, over time.Duration) []releasepolicy.CopyJudgement {
	if len(rels) == 0 || t.ManualType != "" || t.Key.IsPluginKey() || t.Key.Kind() == core.KindLocal {
		return nil
	}
	if s.episodesByDate != nil && s.episodesByDate() {
		return nil // the owner wants every episode on its date
	}
	now := s.now()
	if day := releasepolicy.EpisodeDayFor(t, releasepolicy.EpisodeFacts{}); !day.End.IsZero() && now.After(day.End.Add(over)) {
		return nil
	}
	facts := s.episodeFactsFor(ctx, t)
	copies := make([]releasepolicy.FilmCopy, 0, len(rels))
	add := func(rs []core.Release) {
		for _, r := range rs {
			copies = append(copies, releasepolicy.FilmCopy{Release: r, Posted: releasepolicy.PostedAt(r)})
		}
	}
	add(rels)
	uses := releasepolicy.DefaultEpisodeRule.Judge(t, facts, copies, now).Copies[:len(rels)]
	for i, use := range uses {
		if use.Use == releasepolicy.CopyDoubted && releasepolicy.ReleaseGroup(rels[i]) != "" {
			// Long before the listed day a second group decides.
			if known := s.knownFilmCopies(ctx, t); len(known) > 0 {
				add(known)
				uses = releasepolicy.DefaultEpisodeRule.Judge(t, facts, copies, now).Copies[:len(rels)]
			}
			break
		}
	}
	return uses
}

// episodeUsesByID judges an episode's copies once, where each is ranked alone. It is
// nil for a film and for an episode whose copies nobody doubts.
func (s *Service) episodeUsesByID(ctx context.Context, t *core.Title, rels []core.Release) map[string]releasepolicy.CopyJudgement {
	if t == nil || t.Type != core.TypeEpisode {
		return nil
	}
	uses := s.episodeUses(ctx, t, rels, episodeEvidenceOver)
	if uses == nil {
		return nil
	}
	out := make(map[string]releasepolicy.CopyJudgement, len(uses))
	for i, use := range uses {
		if _, ok := out[rels[i].ID]; !ok || use.Use.Shows() {
			out[rels[i].ID] = use
		}
	}
	return out
}

func (s *Service) episodeFactsFor(ctx context.Context, t *core.Title) releasepolicy.EpisodeFacts {
	if s.episodeFacts == nil {
		return releasepolicy.EpisodeFacts{}
	}
	now, key := s.now(), seasonOf{t.EpisodeShowKey(), t.Season}
	s.bgMu.Lock()
	known, ok := s.knownEpisodes[key]
	s.bgMu.Unlock()
	if ok && now.Before(known.until) {
		return known.facts
	}
	facts, err := s.episodeFacts(ctx, t)
	if err != nil {
		return facts
	}
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if len(s.knownEpisodes) >= 256 {
		for k, known := range s.knownEpisodes {
			if !now.Before(known.until) {
				delete(s.knownEpisodes, k)
			}
		}
	}
	if s.knownEpisodes == nil {
		s.knownEpisodes = map[seasonOf]knownEpisodeFacts{}
	}
	if len(s.knownEpisodes) < 256 {
		s.knownEpisodes[key] = knownEpisodeFacts{facts, now.Add(episodeFactsTTL)}
	}
	return facts
}

// EpisodeCopyDue is when a doubted copy of an episode can count without anything new
// becoming known.
func (s *Service) EpisodeCopyDue(ctx context.Context, t *core.Title, r core.Release) time.Time {
	return releasepolicy.DefaultEpisodeRule.Recheck(t, s.episodeFactsFor(ctx, t), releasepolicy.PostedAt(r), s.now())
}

// withItsSeriesName lets the files of a copy that names its series with a country's
// mark, or a daily one by a shorter name, carry that name, too.
func withItsSeriesName(rel core.Release, countries []string) core.Release {
	if rel.Target == nil || rel.Info.Title == "" || !slices.ContainsFunc(rel.Target.PackTitles, func(name string) bool {
		return releaseparse.MarkedSeriesMatches(rel.Info.Title, name, countries) || releaseparse.DatedSeriesMatches(rel.Info, name)
	}) {
		return rel
	}
	target := *rel.Target
	target.PackTitles = append(slices.Clone(target.PackTitles), rel.Info.Title)
	rel.Target = &target
	return rel
}
