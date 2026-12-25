package resolver

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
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
		return true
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
