package resolver

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// knownCopiesTTL is how long the saved copies of a film answer for the next look.
const knownCopiesTTL = 15 * time.Second

// filmEvidenceKey carries all copies a search found where only some of them are
// ranked.
type filmEvidenceKey struct{}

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
func (s *Service) filmUses(ctx context.Context, t *core.Title, namesakes []core.Title, rels []core.Release, fits []bool, evidence []core.Release) []releasepolicy.CopyJudgement {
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
		copies = append(copies, releasepolicy.FilmCopy{Release: r, Posted: releasepolicy.PostedAt(r), Fits: known,
			NoOtherFilm: !known && s.nearlyNamed(ctx, t, core.SearchRequest{}, r) != releasepolicy.NameOther})
	}
	for i, r := range rels {
		add(r, fits != nil && fits[i])
	}
	for _, r := range evidence {
		add(r, false)
	}
	judge := func() ([]releasepolicy.CopyJudgement, bool) {
		judged := releasepolicy.DefaultFilmRule.JudgeAmong(t, namesakes, copies, now).Copies[:len(rels)]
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
	if uses := s.filmUses(ctx, t, nil, []core.Release{r}, []bool{true}, evidence); uses != nil {
		return uses[0]
	}
	return releasepolicy.CopyJudgement{Use: releasepolicy.CopyPlays}
}

// openFilmUses keeps a film playable that is shown. The copy that made it real can be
// forgotten since, and then nothing known shows it any more. Copies from the first
// days in cinemas stay out: they never made it real. So do an episode's copies from
// before its day that name nobody, unless what tells the day was never stored.
func (s *Service) openFilmUses(ctx context.Context, t *core.Title, rels []core.Release, uses []releasepolicy.CopyJudgement) {
	doubted := false
	for _, use := range uses {
		if use.Use.Shows() {
			return
		}
		doubted = doubted || use.Use == releasepolicy.CopyDoubted
	}
	if !doubted || s.filmShown == nil || !s.filmShown(ctx, t.Key) {
		return
	}
	for i := range uses {
		if uses[i].Use != releasepolicy.CopyDoubted || uses[i].Reason == releasepolicy.TooSoon ||
			uses[i].Reason == releasepolicy.UnnamedTooSoon && releasepolicy.SurelyBeforeItsDay(t, rels[i]) {
			continue
		}
		uses[i].Use = releasepolicy.CopyBehind
	}
}

// namesakesOf reads the other films of this name while copies decide whether the
// film is shown.
func (s *Service) namesakesOf(ctx context.Context, t *core.Title) ([]core.Title, error) {
	if s.filmNamesakes == nil || t == nil || t.Type != core.TypeMovie || releasepolicy.MoviePublicationFor(t, s.now()).DoubtOver {
		return nil, nil
	}
	others, err := s.filmNamesakes(ctx, t)
	if err != nil {
		return nil, fmt.Errorf("films of the same name: %w", err)
	}
	return others, nil
}

// doubtedCopy is why a copy isn't taken by itself.
func doubtedCopy(j releasepolicy.CopyJudgement) string {
	switch j.Use {
	case releasepolicy.CopyDoubted:
		switch j.Reason {
		case releasepolicy.SharedName:
			return releasepolicy.SharedFilmName
		case releasepolicy.PostedBeforeBroadcast, releasepolicy.UnnamedTooSoon:
			return releasepolicy.PostedBeforeBroadcast
		}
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
// behind those with better evidence, among copies with the same sound that play the
// same way. They never give way to one in another language.
func keepLateFilmCopiesLast(cands []candidate, pinID string) {
	late := func(c candidate) bool { return c.behind && c.rel.ID != pinID }
	if !slices.ContainsFunc(cands, late) {
		return
	}
	type alike struct {
		langOK, wrong, unverified, encode bool
		lang                              int
	}
	places := map[alike][]int{}
	for i, c := range cands {
		k := alike{c.langOK, c.audioKnownWrong, c.audioUnverified, c.videoPenalty > 0, c.langRank}
		places[k] = append(places[k], i)
	}
	for _, at := range places {
		group := make([]candidate, 0, len(at))
		for _, last := range []bool{false, true} {
			for _, i := range at {
				if late(cands[i]) == last {
					group = append(group, cands[i])
				}
			}
		}
		for n, i := range at {
			cands[i] = group[n]
		}
	}
}
