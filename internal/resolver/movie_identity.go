package resolver

import (
	"context"
	"slices"
	"sync"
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
	if s.checkReleaseIdentity(keep, false, rel, t, req, false, nil).reason != "" {
		return s.nearlyNamed(ctx, t, req, rel) == releasepolicy.NameOther
	}
	check := s.movieTitleCheck(ctx, t, req, true)
	return check != nil && check(rel)
}

// movieTitleCheck shares the local lookup budget and verdicts across a ranking
// pass and its retry. Catalogue errors leave the other identity checks in charge.
// Keep has no latency budget: it asks the local catalogue every time, and an
// answer it cannot get withholds the ranking until a later pass.
//
// A name that is the film's but for its article is another film's if that one is
// called exactly so in the release's year, unless the source names the film by ID or,
// where the title's own copies count (rankEnv.ownCopies), it is pinned to the release or
// kept with it. Play asks the local catalogue alone; Keep then asks movieNamesake too.
func (s *Service) movieTitleCheck(ctx context.Context, t *core.Title, req core.SearchRequest, own bool) func(core.Release) bool {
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
	questions := maxMovieNamesakeQuestions // that may still go out in this pass
	return func(rel core.Release) bool {
		if rel.OwnerMatch && vault.KeyOf(rel) != "" {
			return false
		}
		info := rel.Info
		if info.Title == "" {
			info = releaseparse.Parse(rel.Name)
			rel.Info = info
		}
		alike, written := movieNameMatches(info, t, req)
		if info.Year <= 0 || releaseparse.IsObfuscated(info.Title) || written || s.metadataTitleMatches(rel, req) {
			return false
		}
		name := info.Title
		if alike != "" {
			name = alike
			if same, _ := releaseparse.CompareTitleIDs(rel.ReportedTitleIDs(), req.IDs); same || own && (s.pinnedTo(t, rel) || s.KeptWith(t, rel)) {
				return false
			}
		}
		key := namedYear{releaseparse.WrittenTitle(name), info.Year}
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
		conflict, err := s.movieTitleConflict(lookupCtx, t.Key, name, info.Year)
		cancel()
		remaining -= time.Since(start)
		if err == nil && !conflict && alike != "" && keep {
			conflict = s.askMovieNamesake(ctx, t.Key, name, info.Year, &questions)
		}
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

// movieNameMatches returns the release's name, without a language behind it, if it is
// one of the film's, and whether it is with the article as it is written.
func movieNameMatches(info core.ReleaseInfo, t *core.Title, req core.SearchRequest) (alike string, written bool) {
	got := []string{info.Title}
	if stripped, ok := releaseparse.StripTrailingLanguage(info.Title); ok {
		got = append(got, stripped)
	}
	for _, want := range append(expectedTitlesFor(t, req), t.Title) {
		for _, name := range got {
			matches, written := releaseparse.MatchTitles(name, want)
			if written {
				return name, true
			}
			if matches {
				alike = name
			}
		}
	}
	return alike, false
}

// movieNamesakes are movieNamesake's answers, each for a day.
type movieNamesakes struct {
	mu   sync.Mutex
	seen map[movieNamesakeKey]movieNamesakeAnswer
}

type movieNamesakeKey struct {
	wanted core.RatingKey
	name   string
	year   int
}

type movieNamesakeAnswer struct {
	another bool
	at      time.Time
}

const (
	movieNamesakeTTL  = 24 * time.Hour
	movieNamesakeWait = 3 * time.Second // for one question
	maxMovieNamesakes = 4096

	maxMovieNamesakeQuestions = 4 // of one pass
)

// askMovieNamesake reports whether another film is called exactly name in year, by a
// question that goes out once a day. Where nobody may be asked now, an answer that is
// there counts, else the catalogue's word. Without an answer to a question that did go
// out, or with none left, the release is left out of this pass (NoteKeepUnjudged).
func (s *Service) askMovieNamesake(ctx context.Context, wanted core.RatingKey, name string, year int, questions *int) bool {
	if s.movieNamesake == nil {
		return false
	}
	key, now, memo := movieNamesakeKey{wanted, releaseparse.WrittenTitle(name), year}, s.now(), &s.movieNamesakes
	memo.mu.Lock()
	had, ok := memo.seen[key]
	memo.mu.Unlock()
	if ok && now.Sub(had.at) < movieNamesakeTTL {
		return had.another
	}
	if core.LocalResponse(ctx) {
		return false
	}
	if *questions <= 0 {
		core.NoteKeepUnjudged(ctx)
		return true
	}
	*questions--
	lctx, cancel := context.WithTimeout(ctx, s.movieNamesakeWait)
	another, err := s.movieNamesake(lctx, wanted, name, year)
	cancel()
	if err != nil {
		*questions = 0 // who does not answer now is not asked again in this pass
		core.NoteKeepUnjudged(ctx)
		return true
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if memo.seen == nil {
		memo.seen = map[movieNamesakeKey]movieNamesakeAnswer{}
	}
	boundMap(memo.seen, maxMovieNamesakes, func(a movieNamesakeAnswer) bool { return now.Sub(a.at) >= movieNamesakeTTL })
	memo.seen[key] = movieNamesakeAnswer{another, now}
	return another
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
	beside int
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
	names := releasepolicy.NamesToAsk(t, rel)
	ask, cancel := s.otherFilmBudget(ctx)
	defer cancel()
	for _, name := range names {
		if other, answered := s.askOtherFilm(ctx, ask, otherFilmQuestion{t.Key, name, info.Year, 1}); other || !answered {
			return false
		}
	}
	return len(names) > 0
}

func patientQuestion(ctx context.Context) bool { return core.KeepWork(ctx) || core.PatientAnswers(ctx) }

func (s *Service) otherFilmBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	if patientQuestion(ctx) {
		return context.WithTimeout(ctx, patientLookupBudget)
	}
	return context.WithTimeout(ctx, movieTitleLookupBudget)
}

// askOtherFilm asks the catalogue within ask, a part of ctx, or answers from a question
// of the last minutes.
func (s *Service) askOtherFilm(ctx, ask context.Context, q otherFilmQuestion) (other, answered bool) {
	now, patient := s.now(), patientQuestion(ctx)
	s.bgMu.Lock()
	a, ok := s.otherFilms[q]
	silent := now.Before(s.otherFilmsSilent)
	s.bgMu.Unlock()
	if ok && now.Before(a.until) {
		return a.known, true
	}
	if silent && !patient {
		return false, false // the same Play has waited for an answer already
	}
	other, err := s.otherFilmNamed(ask, q.wanted, q.name, q.year, q.beside)
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if err != nil || ask.Err() != nil {
		if !patient && ctx.Err() == nil {
			// The catalogue was slow for somebody who is still there. Background work
			// that waited, or somebody who left, says nothing about the next Play.
			s.otherFilmsSilent = now.Add(otherFilmsPause)
		}
		return false, false
	}
	for old, a := range s.otherFilms {
		if !now.Before(a.until) {
			delete(s.otherFilms, old)
		}
	}
	if s.otherFilms == nil {
		s.otherFilms = map[otherFilmQuestion]otherFilmAnswer{}
	}
	if len(s.otherFilms) < 1024 {
		s.otherFilms[q] = otherFilmAnswer{other, now.Add(otherFilmsTTL)}
	}
	return other, true
}

// leaveToTheOtherFilm drops copies that carry the film's name and the year beside its
// own when another film is known by that name in exactly that year. It does so only
// beside a copy that is certainly the film's, by its year or an identifier: festivals
// and other countries put a year beside the film's own on many real copies, and a film
// that has no others keeps them.
func (s *Service) leaveToTheOtherFilm(ctx context.Context, t *core.Title, req core.ResolveRequest, pinID string, cands []candidate, trace *Trace) []candidate {
	if s.otherFilmNamed == nil || t.Year == 0 || t.Key.Kind() != core.KindMovie {
		return cands
	}
	certain, beside := false, false
	apart := func(c candidate) bool {
		matched, _ := releaseparse.CompareTitleIDs(c.rel.ReportedTitleIDs(), t.IDs)
		return !matched && !c.rel.OwnerMatch && !c.rel.GrantedLocalFile() && c.rel.Info.Year != 0 && c.rel.Info.Year != t.Year
	}
	// A channel ranks only what is ready now. A copy of this film that is known and not
	// ready counts there as well: the channel then opens the film in the ordinary way.
	known, _ := ctx.Value(filmEvidenceKey{}).([]core.Release)
	for _, r := range known {
		matched, _ := releaseparse.CompareTitleIDs(r.ReportedTitleIDs(), t.IDs)
		certain = certain || matched || r.Info.Year == t.Year && releasepolicy.FitsFilm(t, r)
	}
	for _, c := range cands {
		matched, _ := releaseparse.CompareTitleIDs(c.rel.ReportedTitleIDs(), t.IDs)
		beside = beside || apart(c)
		certain = certain || matched || c.rel.Info.Year == t.Year && !c.loose
	}
	if !certain || !beside {
		return cands
	}
	ask, cancel := s.otherFilmBudget(ctx)
	defer cancel()
	return slices.DeleteFunc(cands, func(c candidate) bool {
		if !apart(c) || c.rel.ID == pinID || pickedByHand(ctx, req, c.rel.ID) {
			return false
		}
		for _, name := range releasepolicy.NamesToAsk(t, c.rel) {
			other, answered := s.askOtherFilm(ctx, ask, otherFilmQuestion{t.Key, name, c.rel.Info.Year, 0})
			if !answered {
				return false
			}
			if other {
				if trace != nil && c.trace >= 0 {
					ct := &trace.Candidates[c.trace]
					ct.Rejected, ct.Reason, ct.Score, ct.CustomFormats = true, "year mismatch", 0, nil
				}
				return true
			}
		}
		return false
	})
}
