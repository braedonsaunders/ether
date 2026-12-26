package resolver

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/vault"
)

const movieTitleLookupBudget = 75 * time.Millisecond

// withMovieSourceIdentity refreshes stored title evidence when the raw name
// contains an indexed subject or damaged dash that older parsers did not read.
func withMovieSourceIdentity(rel core.Release) core.Release {
	name := releaseparse.SourceFilename(rel.Name)
	if name == rel.Name {
		return rel
	}
	info := releaseparse.Parse(name)
	if rel.Info.Title == "" {
		rel.Info = info
	} else {
		rel.Info.Title, rel.Info.Year = info.Title, info.Year
	}
	return rel
}

// MovieReleaseTitleConflicts guards playback that can reuse a previously
// chosen release without ranking it again.
func (s *Service) MovieReleaseTitleConflicts(ctx context.Context, t *core.Title, rel core.Release) bool {
	if t == nil || t.Type != core.TypeMovie {
		return false
	}
	req := searchRequestFor(t)
	rel = withMovieSourceIdentity(rel)
	if rel.Info.Title == "" {
		rel.Info = releaseparse.Parse(rel.Name)
	}
	keep := core.KeepWork(ctx)
	rel = s.applyVerifiedTitleIDsFor(keep, rel, t, req)
	if s.checkReleaseIdentity(keep, rel, t, req, false, nil).reason != "" {
		return s.nearlyNamed(ctx, t, req, rel) == releasepolicy.NameOther
	}
	check := s.movieTitleCheck(ctx, t, req)
	return check != nil && check(rel)
}

// movieTitleCheck shares the local lookup budget and verdicts across a ranking
// pass and its retry. Catalogue errors leave the other identity checks in charge.
// Keep has no latency budget: it asks the local catalogue every time, and an
// answer it cannot get withholds the ranking until a later pass.
func (s *Service) movieTitleCheck(ctx context.Context, t *core.Title, req core.SearchRequest) func(core.Release) bool {
	if s.movieTitleConflict == nil || t.Key.Kind() != core.KindMovie || req.Type != core.TypeMovie {
		return nil
	}
	keep := core.KeepWork(ctx)
	type namedYear struct {
		name string
		year int
	}
	var checked map[namedYear]bool
	remaining := movieTitleLookupBudget
	return func(rel core.Release) bool {
		if rel.OwnerMatch && vault.KeyOf(rel) != "" {
			return false
		}
		info := rel.Info
		if info.Title == "" {
			info = releaseparse.Parse(rel.Name)
			rel.Info = info
		}
		if info.Year <= 0 || releaseparse.IsObfuscated(info.Title) || movieNameMatches(info, t, req) || s.metadataTitleMatches(rel, req) {
			return false
		}
		key := namedYear{info.Title, info.Year}
		if conflict, ok := checked[key]; ok {
			return conflict
		}
		if !keep && remaining <= 0 || ctx.Err() != nil {
			core.NoteKeepEvidenceGap(ctx)
			return false
		}
		start := time.Now()
		lookupCtx, cancel := ctx, context.CancelFunc(func() {})
		if !keep {
			lookupCtx, cancel = context.WithTimeout(ctx, remaining)
		}
		conflict, err := s.movieTitleConflict(lookupCtx, t.Key, info.Title, info.Year)
		cancel()
		remaining -= time.Since(start)
		if err != nil {
			core.NoteKeepEvidenceGap(ctx)
		}
		if checked == nil {
			checked = make(map[namedYear]bool)
		}
		checked[key] = err == nil && conflict
		return checked[key]
	}
}

func movieNameMatches(info core.ReleaseInfo, t *core.Title, req core.SearchRequest) bool {
	if releaseparse.TitleMatches(info, req.Title) || releaseparse.TitleMatches(info, t.Title) {
		return true
	}
	names := expectedTitlesFor(t, req)
	stripped, hasLanguage := releaseparse.StripTrailingLanguage(info.Title)
	return slices.ContainsFunc(names, func(want string) bool {
		return releaseparse.TitleMatches(info, want) || (hasLanguage && releaseparse.TitlesMatch(stripped, want))
	}) || (hasLanguage && releaseparse.TitlesMatch(stripped, t.Title))
}

// otherFilmsTTL is how long an answer about other films of a name is kept.
const otherFilmsTTL = 10 * time.Minute

// otherFilmsPause is how long nobody at a screen waits for such an answer again after
// one didn't come in time.
const otherFilmsPause = 5 * time.Second

type otherFilmQuestion struct {
	wanted core.RatingKey
	name   string
	year   int
}

type otherFilmAnswer struct {
	known bool
	until time.Time
}

// patientLookupBudget is how long background work waits for the same answer.
const patientLookupBudget = 10 * time.Second

// nearlyNamed says how a copy that isn't exactly the film's by its name is still its:
// by the same words written in another way, or, in the film's first year, with a name
// or a year that fits only loosely. The catalogue must answer that no other film has the copy's name and year.
// Without an answer it isn't this film: playing another one is worse than not finding
// this one.
func (s *Service) nearlyNamed(ctx context.Context, t *core.Title, req core.SearchRequest, rel core.Release) releasepolicy.NameFit {
	if s.otherFilmNamed == nil || t == nil || t.Type != core.TypeMovie || req.ManualQuery != "" || t.Key.Kind() != core.KindMovie {
		return releasepolicy.NameOther
	}
	fit := releasepolicy.NearlyFits(t, rel)
	if fit == releasepolicy.NameOther || fit == releasepolicy.NameLoose && !releasepolicy.MoviePublicationFor(t, s.now()).FirstYear ||
		!s.noOtherFilm(ctx, t, rel) {
		return releasepolicy.NameOther
	}
	return fit
}

func (s *Service) noOtherFilm(ctx context.Context, t *core.Title, rel core.Release) bool {
	info := rel.Info
	if info.Title == "" {
		info = releaseparse.Parse(rel.Name)
	}
	names, now := releasepolicy.NamesToAsk(t, rel), s.now()
	patient := core.KeepWork(ctx) || core.PatientAnswers(ctx)
	budget := patientLookupBudget
	if !patient {
		budget = movieTitleLookupBudget
	}
	ask, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for _, name := range names {
		q := otherFilmQuestion{t.Key, name, info.Year}
		s.bgMu.Lock()
		a, ok := s.otherFilms[q]
		silent := now.Before(s.otherFilmsSilent)
		s.bgMu.Unlock()
		if ok && now.Before(a.until) {
			if a.known {
				return false
			}
			continue
		}
		if silent && !patient {
			return false // the same Play has waited for an answer already
		}
		other, err := s.otherFilmNamed(ask, q.wanted, q.name, q.year)
		if err != nil || ask.Err() != nil {
			if !patient && ctx.Err() == nil {
				// The catalogue was slow for somebody who is still there. Background work
				// that waited, or somebody who left, says nothing about the next Play.
				s.bgMu.Lock()
				s.otherFilmsSilent = now.Add(otherFilmsPause)
				s.bgMu.Unlock()
			}
			return false
		}
		s.rememberOtherFilm(q, other, now)
		if other {
			return false
		}
	}
	return len(names) > 0
}

func (s *Service) rememberOtherFilm(q otherFilmQuestion, known bool, now time.Time) {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	for old, a := range s.otherFilms {
		if !now.Before(a.until) {
			delete(s.otherFilms, old)
		}
	}
	if s.otherFilms == nil {
		s.otherFilms = map[otherFilmQuestion]otherFilmAnswer{}
	}
	if len(s.otherFilms) < 1024 {
		s.otherFilms[q] = otherFilmAnswer{known, now.Add(otherFilmsTTL)}
	}
}
