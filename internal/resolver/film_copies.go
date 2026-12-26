package resolver

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// knownCopiesTTL is how long the saved copies of a film answer for the next look.
const knownCopiesTTL = 15 * time.Second

type knownFilmCopies struct {
	copies []core.Release
	until  time.Time
}

// filmUses says for each release what it is good for as a copy of the film: whether
// it is real, or only a filmed screen under another name. fits marks the releases
// whose name is the film's. The answer rests on all copies Ether knows, also when
// only one of them is asked about. Without fits the names are read here, and a
// release that seems to be another film is left to other checks. nil means that the
// question doesn't arise.
func (s *Service) filmUses(ctx context.Context, t *core.Title, rels []core.Release, fits []bool, evidence []core.Release) []releasepolicy.CopyJudgement {
	if t == nil || t.Type != core.TypeMovie || len(rels) == 0 {
		return nil
	}
	now := s.now()
	p := releasepolicy.MoviePublicationFor(t, now)
	if p.Start.IsZero() && p.HomeCutoff.IsZero() {
		return nil
	}
	copies := make([]releasepolicy.FilmCopy, 0, len(rels)+len(evidence))
	add := func(r core.Release, known bool) {
		copies = append(copies, releasepolicy.FilmCopy{Release: r, Posted: releasepolicy.PostedAt(r), Fits: known})
	}
	for i, r := range rels {
		add(r, fits != nil && fits[i])
	}
	for _, r := range evidence {
		add(r, false)
	}
	judge := func() ([]releasepolicy.CopyJudgement, bool) {
		judged := releasepolicy.DefaultFilmRule.Judge(t, copies, now).Copies[:len(rels)]
		for i, j := range judged {
			if (fits == nil || fits[i]) && j.Use == releasepolicy.CopyDoubted {
				return judged, true
			}
		}
		return judged, false
	}
	judged, doubted := judge()
	if doubted {
		if known := s.knownFilmCopies(ctx, t); len(known) != 0 {
			for _, r := range known {
				add(r, false)
			}
			judged, doubted = judge()
		}
	}
	if doubted {
		// What was read from a file that somebody has opened can settle it.
		looked := false
		for i := range copies {
			c := &copies[i]
			if i < len(rels) && fits != nil && !fits[i] || c.Posted.IsZero() || c.Posted.Before(p.Start.Add(releasepolicy.DefaultFilmRule.Early)) {
				continue
			}
			if media, ok := s.probedMediaIn(ctx, c.Release); ok {
				c.Media, looked = &media, true
			}
		}
		if looked {
			judged, _ = judge()
		}
	}
	uses := make([]releasepolicy.CopyJudgement, len(rels))
	for i, j := range judged {
		if fits != nil && fits[i] || fits == nil && j.Reason != releasepolicy.AnotherFilm {
			uses[i] = j
		}
	}
	return uses
}

// filmCopyUse judges one copy of a film whose name has been checked.
func (s *Service) filmCopyUse(ctx context.Context, t *core.Title, r core.Release, evidence []core.Release) releasepolicy.CopyJudgement {
	if uses := s.filmUses(ctx, t, []core.Release{r}, []bool{true}, evidence); uses != nil {
		return uses[0]
	}
	return releasepolicy.CopyJudgement{Use: releasepolicy.CopyPlays}
}

// doubtedCopy is why a copy isn't taken by itself.
func doubtedCopy(j releasepolicy.CopyJudgement) string {
	switch j.Use {
	case releasepolicy.CopyDoubted:
		return releasepolicy.PostedBeforeHomeRelease
	case releasepolicy.CopyRefused:
		return j.Reason
	}
	return ""
}

func (s *Service) knownFilmCopies(ctx context.Context, t *core.Title) []core.Release {
	if s.filmCopies == nil {
		return nil
	}
	now := s.now()
	s.bgMu.Lock()
	known, ok := s.knownFilms[t.Key]
	s.bgMu.Unlock()
	if ok && now.Before(known.until) {
		return known.copies
	}
	copies := s.filmCopies(ctx, t)
	if ctx.Err() != nil {
		return copies
	}
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	for key, k := range s.knownFilms {
		if !now.Before(k.until) {
			delete(s.knownFilms, key)
		}
	}
	if s.knownFilms == nil {
		s.knownFilms = map[core.RatingKey]knownFilmCopies{}
	}
	if len(s.knownFilms) < 64 {
		s.knownFilms[t.Key] = knownFilmCopies{copies, now.Add(knownCopiesTTL)}
	}
	return copies
}

// keepLateFilmCopiesLast puts copies that are real only by the time that has passed
// behind those with better evidence.
func keepLateFilmCopiesLast(cands []candidate, pinID string) {
	slices.SortStableFunc(cands, func(a, b candidate) int {
		late := func(c candidate) int {
			if c.behind && c.rel.ID != pinID {
				return 1
			}
			return 0
		}
		return late(a) - late(b)
	})
}
