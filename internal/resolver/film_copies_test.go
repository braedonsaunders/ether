package resolver

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

var filmNow = time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)

// recentFilm came to cinemas so many days ago. home 0 = no home date.
func recentFilm(started, home int) *core.Title {
	t := matrixTitle()
	t.Year, t.Released = 2026, filmNow.AddDate(0, 0, -started)
	t.CinemaReleased, t.FirstPublicScreening = t.Released, t.Released
	t.HomeReleaseChecked, t.TheatricalReleaseKnown = true, true
	if home != 0 {
		t.HomeVideoReleased = filmNow.AddDate(0, 0, home)
		t.HomeReleased = t.HomeVideoReleased
	}
	return t
}

// filmRel is a copy posted so many days ago; 0 = nobody knows when.
func filmRel(name string, daysAgo float64) core.Release {
	r := withParsed(rel(name, name, 8000))
	for _, c := range name {
		r.Size += int64(c) << 10 // two posts never have the same size
	}
	r.PubDate = time.Time{}
	if daysAgo != 0 {
		r.PubDate = filmNow.Add(-time.Duration(daysAgo * 24 * float64(time.Hour)))
	}
	return r
}

func filmService(t *testing.T, opts Options, releases ...core.Release) *Service {
	t.Helper()
	opts.Now = func() time.Time { return filmNow }
	s := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, testCfg(), opts)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// The copies that show a film are those that play. What is shown plays when somebody
// just presses Play, and what plays then is one of the copies that show it.
func TestAShownFilmPlaysAndAHiddenOneDoesNot(t *testing.T) {
	for _, tc := range []struct {
		name          string
		started, home int
		copies        []core.Release
		show          bool
	}{
		{"a foreign copy before the home date", 44, 4, []core.Release{filmRel("The.Signal.2026.HC.1080p.WEB-DL.H.264-GRPA", 8)}, true},
		{"two groups", 25, 10, []core.Release{filmRel("The.Signal.2026.1080p.WEB.H264-AAA", 3), filmRel("The.Signal.2026.1080p.WEBRip.H264-BBB", 2)}, true},
		{"one group", 25, 10, []core.Release{filmRel("The.Signal.2026.1080p.WEB.H264-AAA", 3)}, false},
		{"a filmed screen named web", 9, 0, []core.Release{filmRel("The.Signal.2026.1080p.WEB.H264-AAA", 7), filmRel("The.Signal.2026.720p.WEB.H264-BBB", 6)}, false},
		{"recorded in a cinema", 9, 0, []core.Release{filmRel("The.Signal.2026.1080p.CAM.H264-AAA", 7)}, false},
		{"another film", 44, 4, []core.Release{filmRel("Cold.Lantern.2024.1080p.WEB-DL.H.264-AAA", 8), filmRel("The.Signal.1999.1080p.BluRay.H264-BBB", 8)}, false},
		{"out at home, no posting time", 60, -5, []core.Release{filmRel("The.Signal.2026.1080p.WEB.H264-AAA", 0)}, true},
		{"on day 59, nothing but a name", 59, 0, []core.Release{filmRel("The Signal (2026) 1080p", 0)}, false},
		{"on day 61, nothing but a name", 61, 0, []core.Release{filmRel("The Signal (2026) 1080p", 0)}, true},
		{"a year later", 366, 0, []core.Release{filmRel("The.Signal.2026.1080p.WEB.H264-AAA", 364)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, film := filmService(t, Options{}, tc.copies...), recentFilm(tc.started, tc.home)
			ev, err := s.FeedEvaluation(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer ev.Close()
			verdicts, err := ev.Evaluate(t.Context(), film, tc.copies)
			if err != nil {
				t.Fatal(err)
			}
			shows := map[string]bool{}
			for i, v := range verdicts {
				if v.Reason == "" {
					shows[tc.copies[i].ID] = true
				}
				if _, reason, _ := s.FeedCandidate(t.Context(), film, tc.copies[i]); len(tc.copies) == 1 && (reason == "") != (v.Reason == "") {
					t.Errorf("%s: %q alone, %q with the others", tc.copies[i].Name, reason, v.Reason)
				}
			}
			if (len(shows) != 0) != tc.show {
				t.Fatalf("shown=%v, want %v: %+v", len(shows) != 0, tc.show, verdicts)
			}
			if i := s.SearchEvidenceCandidate(t.Context(), film, tc.copies); (i >= 0) != tc.show {
				t.Errorf("a search finds copy %d, want one=%v", i, tc.show)
			}
			res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()})
			if (err == nil) != tc.show || err == nil && !shows[res.Release.ID] {
				t.Errorf("Play: %+v, %v, want one of %v", res, err, shows)
			}
		})
	}
}

// A film that two groups have shown keeps playing when one of them is forgotten. A
// copy from its first days still doesn't.
func TestAShownFilmPlaysWithItsLastCopy(t *testing.T) {
	last := filmRel("The.Signal.2026.1080p.WEB.H264-AAA", 3)
	early := filmRel("The.Signal.2026.1080p.WEB.H264-CCC", 23)
	for _, tc := range []struct {
		name        string
		copy        core.Release
		shown, play bool
	}{{"shown", last, true, true}, {"hidden", last, false, false}, {"shown, a filmed screen left", early, true, false}, {"shown, one that names no source", filmRel("The.Signal.2026.1080p.H264-CCC", 23), true, false}} {
		s := filmService(t, Options{FilmShown: func(context.Context, core.RatingKey) bool { return tc.shown }}, tc.copy)
		if res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: recentFilm(25, 10), Client: webCaps()}); (err == nil) != tc.play {
			t.Errorf("%s: %+v, %v, want it to play=%v", tc.name, res, err, tc.play)
		}
	}
}

// The other copies of a film come from what is saved when only one is asked about.
func TestSavedCopiesProveASingleOne(t *testing.T) {
	one, other := filmRel("The.Signal.2026.1080p.WEB.H264-AAA", 3), filmRel("The.Signal.2026.1080p.WEBRip.H264-BBB", 2)
	reads := 0
	s := filmService(t, Options{FilmCopies: func(context.Context, *core.Title) []core.Release {
		reads++
		return []core.Release{one, other}
	}}, one)
	film := recentFilm(25, 10)
	for range 3 {
		if _, reason, err := s.FeedCandidate(t.Context(), film, one); err != nil || reason != "" {
			t.Fatalf("refused: %q, %v", reason, err)
		}
	}
	if reads != 1 {
		t.Errorf("the saved copies were read %d times in a row, want once", reads)
	}
}

// All copies of a film are judged together once, however many there are.
func TestManyCopiesAreJudgedOnce(t *testing.T) {
	asked := 0
	s := filmService(t, Options{FilmNamesakes: func(context.Context, *core.Title) ([]core.Title, error) { asked++; return nil, nil }})
	var copies []core.Release
	for i := range 60 {
		copies = append(copies, filmRel(fmt.Sprintf("The.Signal.2026.1080p.WEB.H264-G%02d", i), 23))
	}
	ev, err := s.FeedEvaluation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	verdicts, err := ev.Evaluate(t.Context(), recentFilm(25, 10), copies)
	if err != nil || asked != 1 {
		t.Fatalf("the films of the same name were read %d times, want once: %v", asked, err)
	}
	for i, v := range verdicts {
		if v.Reason != releasepolicy.PostedBeforeHomeRelease || !v.Volatile {
			t.Fatalf("%s: %+v", copies[i].Name, v)
		}
	}
}

// A copy that is real only by the time that has passed comes after a better one, and
// before any in a language nobody asked for.
func TestLateCopiesStayBeforeOtherLanguages(t *testing.T) {
	c := func(id string, behind, langOK bool) candidate {
		return candidate{rel: core.Release{ID: id}, behind: behind, langOK: langOK}
	}
	cands := []candidate{c("late", true, true), c("good", false, true), c("foreign", false, false), c("pinned", true, false)}
	keepLateFilmCopiesLast(cands, "pinned")
	got := ""
	for _, c := range cands {
		got += c.rel.ID + " "
	}
	if want := "good late foreign pinned "; got != want {
		t.Errorf("order %q, want %q", got, want)
	}
}

// A channel is nobody who picks by hand: it airs no doubted copy, also not one it
// asks for by its ID, and none that was recorded in a cinema.
func TestChannelsAirOnlyRealCopies(t *testing.T) {
	caps := webCaps()
	caps.BroadcastBitrateKbps = 40000
	doubted, cam := filmRel("The.Signal.2026.1080p.WEB.H264-AAA", 3), filmRel("The.Signal.2026.1080p.CAM.H264-BBB", 3)
	cfg := testCfg()
	for i := range cfg.Quality.Profiles {
		cfg.Quality.Profiles[i].AllowCam = true
	}
	s := New(&fakeIndexer{releases: []core.Release{doubted, cam}}, fakeHealth{}, nil, cfg, Options{Now: func() time.Time { return filmNow }})
	defer s.Close()
	film := recentFilm(25, 10)
	for _, copyOf := range []core.Release{doubted, cam} {
		req := core.ResolveRequest{Title: film, Client: webCaps(), Prefer: copyOf.ID, PreferredOnly: true}
		if res, err := s.Resolve(t.Context(), req); err != nil || res.Release.ID != copyOf.ID {
			t.Errorf("%s picked by hand: %v", copyOf.Name, err)
		}
		req.Client = caps
		undated := *film
		undated.Released, undated.CinemaReleased, undated.FirstPublicScreening = time.Time{}, time.Time{}, time.Time{}
		undated.HomeVideoReleased, undated.HomeReleased = time.Time{}, time.Time{}
		if copyOf.ID == cam.ID {
			dateless := req
			dateless.Title = &undated
			if res, err := s.Resolve(t.Context(), dateless); err == nil {
				t.Errorf("a channel airs %s of a film without dates", res.Release.Name)
			}
		}
		if res, err := s.Resolve(t.Context(), req); err == nil {
			t.Errorf("a channel airs %s", res.Release.Name)
		}
	}
}

// What shows a film is never that it is shown already. Otherwise the check after an
// update would confirm what it has to judge again.
func TestAShownFilmIsNoEvidenceForItself(t *testing.T) {
	one := filmRel("The.Signal.2026.1080p.WEB.H264-AAA", 3)
	s := filmService(t, Options{FilmShown: func(context.Context, core.RatingKey) bool { return true }}, one)
	film := recentFilm(25, 10)
	if _, reason, err := s.FeedCandidate(t.Context(), film, one); err != nil || reason != releasepolicy.PostedBeforeHomeRelease {
		t.Errorf("accepted as evidence: %q, %v", reason, err)
	}
	if err := s.VerifyFeedCandidate(t.Context(), film, one); err == nil {
		t.Error("a check accepts it")
	}
}

// A copy whose name was looked up as the film's is judged like any other.
func TestSearchJudgesACopyKnownByItsID(t *testing.T) {
	film := recentFilm(25, 10)
	for name, other := range map[string]core.Release{
		"early": filmRel("La.Senal.2026.1080p.WEB.H264-AAA", 23),
		"late":  filmRel("La.Senal.2026.1080p.AMZN.WEB-DL.H264-AAA", 3),
	} {
		s := filmService(t, Options{}, other)
		s.storeReleaseTitleMem(s.releaseTitleKey(other, searchRequestFor(film)), film.IDs, filmNow.Add(time.Hour), true, filmNow)
		if i := s.SearchEvidenceCandidate(t.Context(), film, []core.Release{other}); (i == 0) != (name == "late") {
			t.Errorf("%s: a search shows the film with copy %d", name, i)
		}
	}
}

// Without knowing the other films of a name nothing is said about a copy.
func TestUnreadNamesakesGiveNoVerdict(t *testing.T) {
	one := filmRel("The.Signal.2026.HC.1080p.WEB-DL.H.264-GRPA", 3)
	s := filmService(t, Options{FilmNamesakes: func(context.Context, *core.Title) ([]core.Title, error) { return nil, context.DeadlineExceeded }}, one)
	film := recentFilm(25, 10)
	ev, err := s.FeedEvaluation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	if verdicts, err := ev.Evaluate(t.Context(), film, []core.Release{one}); err == nil {
		t.Errorf("a verdict: %+v", verdicts)
	}
	if _, _, err := s.FeedCandidate(t.Context(), film, one); err == nil {
		t.Error("a single copy gets a verdict")
	}
	if s.SearchEvidenceCandidate(t.Context(), film, []core.Release{one}) >= 0 || s.HomeCopyReal(t.Context(), film, []core.Release{one}) {
		t.Error("a search shows the film")
	}
}

// A new film's copy can carry a name or a year that fits only loosely. It counts for
// everything alike, and only when the catalogue answers that no other film has them.
// For an older film names and years are compared exactly, whatever the answer.
func TestLooseNamesNeedAnAnswerAndANewFilm(t *testing.T) {
	answers := map[string]func(context.Context, core.RatingKey, string, int, int) (bool, error){
		"no other film": func(context.Context, core.RatingKey, string, int, int) (bool, error) { return false, nil },
		"another film":  func(context.Context, core.RatingKey, string, int, int) (bool, error) { return true, nil },
		"no answer": func(context.Context, core.RatingKey, string, int, int) (bool, error) {
			return false, context.DeadlineExceeded
		},
		"out of time": func(ctx context.Context, _ core.RatingKey, _ string, _, _ int) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		},
		"nobody to ask": nil,
	}
	film := func(title string, year int, first time.Time) *core.Title {
		f := matrixTitle()
		f.Title, f.OriginalTitle, f.Year, f.Released = title, "", year, first
		f.CinemaReleased, f.FirstPublicScreening, f.HomeVideoReleased, f.HomeReleased = first, first, first.AddDate(0, 1, 0), first.AddDate(0, 1, 0)
		f.HomeReleaseChecked, f.TheatricalReleaseKnown = true, true
		return f
	}
	recent := filmNow.AddDate(0, 0, -60)
	for _, tc := range []struct {
		title string
		copy  string
	}{
		{"The Baker and the Thief", "The.Baker.and.the.Thief.2023.1080p.WEB-DL.H264-AAA"},
		{"The Baker and the Thief", "Hikari.The.Baker.and.the.Thief.2026.1080p.WEB-DL.H264-AAA"},
		{"Harbour of the Quiet Men", "Beneath.the.Harbour.of.the.Quiet.Men.2026.1080p.WEB-DL.H264-AAA"},
		{"Le Marin: Tempete", "Le.Marin.Tempete.part.2.2026.1080p.WEB-DL.H264-AAA"},
	} {
		copyOf := filmRel(tc.copy, 3)
		for answer, ask := range answers {
			for _, age := range []string{"new", "old"} {
				if answer == "out of time" && age == "old" {
					continue
				}
				subject := film(tc.title, 2026, recent)
				if age == "old" {
					subject = film(tc.title, 2026, filmNow.AddDate(-3, 0, 0))
				}
				want := answer == "no other film" && age == "new"
				where := fmt.Sprintf("%s for %q (%s), %s", tc.copy, tc.title, age, answer)
				s := filmService(t, Options{OtherFilmNamed: ask}, copyOf)
				res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: subject, Client: webCaps()})
				if (err == nil) != want {
					t.Errorf("%s: Play: %+v, %v, want %v", where, res != nil, err, want)
				}
				if s.MovieReleaseTitleConflicts(t.Context(), subject, copyOf) == want {
					t.Errorf("%s: a remembered copy is taken=%v", where, !want)
				}
				ctx := t.Context()
				if answer == "out of time" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				}
				if ev, err := s.FeedEvaluation(ctx); err == nil {
					if verdicts, err := ev.Evaluate(ctx, subject, []core.Release{copyOf}); (err == nil && verdicts[0].Reason == "") != want {
						t.Errorf("%s: shown by a feed: %+v, %v", where, verdicts, err)
					}
					ev.Close()
				}
				if got := s.SearchEvidenceCandidate(ctx, subject, []core.Release{copyOf}) == 0; got != want {
					t.Errorf("%s: shown by a search=%v", where, got)
				}
				if got := s.HomeCopyReal(ctx, subject, []core.Release{copyOf}); got != want {
					t.Errorf("%s: out at home=%v", where, got)
				}
			}
		}
	}
}

// A loosely named copy comes after any that fits exactly, whatever its size, and isn't
// kept. On a channel it doesn't run, and neither does a DCPRip, which plays by itself
// when the film is out.
func TestLooselyNamedCopiesComeLast(t *testing.T) {
	ask := Options{OtherFilmNamed: func(context.Context, core.RatingKey, string, int, int) (bool, error) { return false, nil }}
	film := recentFilm(60, -20)
	film.Title, film.OriginalTitle = "The Baker and the Thief", ""
	loose, exact := filmRel("Hikari.The.Baker.and.the.Thief.2026.1080p.WEB-DL.H264-AAA", 3), filmRel("The.Baker.and.the.Thief.2026.720p.WEB-DL.H264-BBB", 3)
	s := filmService(t, ask, loose, exact)
	if res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()}); err != nil || res.Release.ID != exact.ID {
		t.Errorf("Play takes %+v, %v, want %s", res, err, exact.Name)
	}
	caps := webCaps()
	caps.BroadcastBitrateKbps = 40000
	file := filmRel("The.Baker.and.the.Thief.2026.1080p.DCPRip.H264-CCC", 3)
	for _, only := range []core.Release{loose, file} {
		s := filmService(t, ask, only)
		if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()}); err != nil {
			t.Errorf("%s doesn't play: %v", only.Name, err)
		}
		if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: caps}); err == nil {
			t.Errorf("a channel airs %s", only.Name)
		}
		if _, ok := s.readyChannelFrom(t.Context(), core.ResolveRequest{Title: film, Client: caps}, []core.Release{only}); ok {
			t.Errorf("%s is ready for a channel", only.Name)
		}
	}
}

// It still plays, too: which film a shared name means is asked only for showing.
func TestShownFilmPlaysBesideANamesake(t *testing.T) {
	twin := *recentFilm(90, -30)
	twin.Key, twin.IDs, twin.Popularity = core.MovieKey(604), core.IDs{TMDB: 604}, 500
	one := filmRel("The.Signal.2026.HC.1080p.WEB-DL.H.264-AAA", 3)
	s := filmService(t, Options{FilmNamesakes: func(context.Context, *core.Title) ([]core.Title, error) { return []core.Title{twin}, nil }}, one)
	film := recentFilm(25, 14)
	if _, reason, _ := s.FeedCandidate(t.Context(), film, one); reason != releasepolicy.SharedFilmName {
		t.Errorf("shows it for a copy that is more likely the other's: %q", reason)
	}
	if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()}); err != nil {
		t.Errorf("doesn't play: %v", err)
	}
}

// A name and a year that both fit only loosely are another film, whatever the catalogue
// says. An edition in the name is the film's, old or new, unless another one is called
// so.
func TestNamesThatCouldBeAnotherFilm(t *testing.T) {
	known := map[string]bool{}
	ask := Options{OtherFilmNamed: func(_ context.Context, _ core.RatingKey, name string, _, _ int) (bool, error) {
		return known[name], nil
	}}
	film := recentFilm(60, -20)
	film.Title, film.OriginalTitle = "The Baker and the Thief", ""
	old := *film
	old.Year = 2016
	old.Released, old.CinemaReleased, old.FirstPublicScreening = film.Released.AddDate(-10, 0, 0), film.Released.AddDate(-10, 0, 0), film.Released.AddDate(-10, 0, 0)
	old.HomeVideoReleased, old.HomeReleased = old.Released.AddDate(0, 3, 0), old.Released.AddDate(0, 3, 0)
	anna, oldAnna := *film, old
	anna.Title, oldAnna.Title = "Anna & Peter's Winter", "Anna & Peter's Winter"
	winter, oldWinter := &anna, oldAnna
	for _, tc := range []struct {
		name  string
		film  *core.Title
		copy  string
		other string
		plays bool
	}{
		{"both loose", film, "Hikari.The.Baker.and.the.Thief.2023.1080p.WEB-DL.H264-AAA", "", false},
		{"an edition", film, "The.Baker.and.the.Thief.Restored.2026.1080p.WEB-DL.H264-AAA", "", true},
		{"an edition of an old film", &old, "The.Baker.and.the.Thief.German.REMASTERED.2016.1080p.BluRay.H264-AAA", "", true},
		{"a film that is called so", &old, "The.Baker.and.the.Thief.Restored.2016.1080p.BluRay.H264-AAA", "The Baker and the Thief Restored", false},
		{"no & and no apostrophe", winter, "Anna.Peter.s.Winter.2026.1080p.WEB-DL.H264-AAA", "", true},
		{"the same, an old film", &oldWinter, "Anna.Peter.s.Winter.2016.1080p.BluRay.H264-AAA", "", true},
		{"the same, another film", &oldWinter, "Anna.Peter.s.Winter.2016.1080p.BluRay.H264-AAA", "Anna Peter s Winter", false},
		{"a language", &old, "The.Baker.and.the.Thief.German.2016.1080p.BluRay.H264-AAA", "", true},
	} {
		clear(known)
		known[tc.other] = tc.other != ""
		copyOf := filmRel(tc.copy, 3)
		s := filmService(t, ask, copyOf)
		if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: tc.film, Client: webCaps()}); (err == nil) != tc.plays {
			t.Errorf("%s (%s): Play: %v, want it to play=%v", tc.name, copyOf.Info.Title, err, tc.plays)
		}
		if got := s.HomeCopyReal(t.Context(), tc.film, []core.Release{copyOf}); got != tc.plays {
			t.Errorf("%s: out at home=%v, want %v", tc.name, got, tc.plays)
		}
	}
}

// Somebody at a screen waits once for a catalogue that doesn't answer.
func TestSilentCatalogueIsAskedOnceInAPlay(t *testing.T) {
	asked := 0
	s := filmService(t, Options{OtherFilmNamed: func(ctx context.Context, _ core.RatingKey, _ string, _, _ int) (bool, error) {
		asked++
		<-ctx.Done()
		return false, ctx.Err()
	}}, filmRel("Hikari.The.Baker.and.the.Thief.2026.1080p.WEB-DL.H264-AAA", 3), filmRel("Umi.The.Baker.and.the.Thief.2026.1080p.WEB-DL.H264-BBB", 3))
	film := recentFilm(60, -20)
	film.Title, film.OriginalTitle = "The Baker and the Thief", ""
	if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()}); err == nil {
		t.Error("plays a copy nobody could place")
	}
	if asked != 1 {
		t.Errorf("asked %d times, want once", asked)
	}
}

// A film that viewers see through a loosely named copy plays it on the day after its
// doubt has ended as well, also from where somebody stopped. After its first year only
// exact names count.
func TestLooselyNamedCopyPlaysOnTheNextDay(t *testing.T) {
	now := filmNow
	copyOf := filmRel("Hikari.The.Baker.and.the.Thief.2026.1080p.WEB-DL.H264-AAA", 3)
	s := New(&fakeIndexer{releases: []core.Release{copyOf}}, fakeHealth{}, nil, testCfg(), Options{Now: func() time.Time { return now },
		OtherFilmNamed: func(context.Context, core.RatingKey, string, int, int) (bool, error) { return false, nil }})
	defer s.Close()
	film := recentFilm(60, -20)
	film.Title, film.OriginalTitle = "The Baker and the Thief", ""
	ends := releasepolicy.MoviePublicationFor(film, now).DoubtEnds
	for _, tc := range []struct {
		name  string
		at    time.Time
		plays bool
	}{{"new", now, true}, {"the day before", ends.AddDate(0, 0, -1), true}, {"the day after", ends.AddDate(0, 0, 1), true}, {"a year after it came home", film.HomeVideoReleased.AddDate(1, 0, 1), false}} {
		now = tc.at
		if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()}); (err == nil) != tc.plays {
			t.Errorf("%s: Play: %v, want %v", tc.name, err, tc.plays)
		}
		if s.MovieReleaseTitleConflicts(t.Context(), film, copyOf) == tc.plays {
			t.Errorf("%s: a remembered copy goes on=%v, want %v", tc.name, !tc.plays, tc.plays)
		}
		if _, reason, err := s.FeedCandidate(t.Context(), film, copyOf); (err == nil && reason == "") != tc.plays {
			t.Errorf("%s: shows the film: %q, %v, want %v", tc.name, reason, err, tc.plays)
		}
	}
}

// A question of the background that failed, or of somebody who left, takes nothing from
// the next Play.
func TestFailedQuestionsOfOthersDoNotSilenceAPlay(t *testing.T) {
	copyOf := filmRel("Hikari.The.Baker.and.the.Thief.2026.1080p.WEB-DL.H264-AAA", 3)
	film := recentFilm(60, -20)
	film.Title, film.OriginalTitle = "The Baker and the Thief", ""
	for name, before := range map[string]func(*Service){
		"background": func(s *Service) { s.noOtherFilm(core.WithPatientAnswers(context.Background()), film, copyOf) },
		"left": func(s *Service) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			s.noOtherFilm(ctx, film, copyOf)
		},
	} {
		fail := true
		s := filmService(t, Options{OtherFilmNamed: func(context.Context, core.RatingKey, string, int, int) (bool, error) {
			if fail {
				return false, context.DeadlineExceeded
			}
			return false, nil
		}}, copyOf)
		before(s)
		fail = false
		if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()}); err != nil {
			t.Errorf("after a failed question (%s) a Play isn't asked for: %v", name, err)
		}
	}
}

// Another film of the same name is found behind a language, an edition or another
// spelling, too. Its copy is refused for everything, and the film's own beside it plays.
func TestAnotherYearNeedsTheExactName(t *testing.T) {
	baker, anna := "The Baker and the Thief", "Anna & Peter's Winter"
	for _, tc := range []struct{ title, wrong, right string }{
		{baker, "The.Baker.and.the.Thief.German.2023.1080p.BluRay.H264-AAA", "The.Baker.and.the.Thief.German.2026.720p.WEB-DL.H264-BBB"},
		{baker, "The.Baker.and.the.Thief.FRENCH.2023.1080p.BluRay.H264-AAA", "The.Baker.and.the.Thief.FRENCH.2026.720p.WEB-DL.H264-BBB"},
		{baker, "The.Baker.and.the.Thief.REMASTERED.2023.1080p.BluRay.H264-AAA", "The.Baker.and.the.Thief.REMASTERED.2026.720p.WEB-DL.H264-BBB"},
		{baker, "The.Baker.and.the.Thief.Restored.2023.1080p.BluRay.H264-AAA", "The.Baker.and.the.Thief.2026.720p.WEB-DL.H264-BBB"},
		{anna, "Anna.Peter.s.Winter.2023.1080p.BluRay.H264-AAA", "Anna.Peter.s.Winter.2026.720p.WEB-DL.H264-BBB"},
	} {
		for _, known := range []bool{true, false} {
			ask := Options{OtherFilmNamed: func(_ context.Context, _ core.RatingKey, name string, year, beside int) (bool, error) {
				return known && releaseparse.TitlesMatch(name, tc.title) && year-beside <= 2023 && year+beside >= 2023, nil
			}}
			film := recentFilm(60, -20)
			film.Title, film.OriginalTitle, film.Language = tc.title, "", ""
			wrong, right := filmRel(tc.wrong, 3), filmRel(tc.right, 3)
			s := filmService(t, ask, wrong)
			if res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()}); err == nil {
				t.Errorf("other film known=%v: Play takes %s", known, res.Release.Name)
			}
			ev, err := s.FeedEvaluation(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if verdicts, err := ev.Evaluate(t.Context(), film, []core.Release{wrong}); err != nil || verdicts[0].Reason == "" {
				t.Errorf("other film known=%v: %s shows the film: %v", known, wrong.Name, err)
			}
			ev.Close()
			if s.HomeCopyReal(t.Context(), film, []core.Release{wrong}) {
				t.Errorf("other film known=%v: %s says that it is out", known, wrong.Name)
			}
			single := filmRel("X.2026.1080p.WEB.H264-CCC", 3)
			if uses := s.filmUses(t.Context(), recentFilm(25, 14), nil, []core.Release{single}, []bool{true}, []core.Release{wrong}); uses[0].Use.Shows() {
				t.Errorf("other film known=%v: %s is evidence for another copy", known, wrong.Name)
			}
			s = filmService(t, ask, wrong, right)
			if res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()}); err != nil || res.Release.ID != right.ID {
				t.Errorf("other film known=%v: beside its own copy Play takes %+v, %v, want %s", known, res != nil, err, right.Name)
			}
		}
	}
}

// Two films of one name a year apart. A copy with the other one's year gives way to one
// that is certainly this film's, by its year or an identifier. A film that has only
// copies with the year beside its own plays them as before, also when another film is
// known in that year. Under a name written in another way they are the other one's.
func TestFilmsOfOneNameAYearApart(t *testing.T) {
	own := filmRel("The.Quiet.Harbour.2017.720p.BluRay.H264-BBB", 900)
	plain, german := filmRel("The.Quiet.Harbour.2016.1080p.BluRay.H264-AAA", 900), filmRel("The.Quiet.Harbour.German.2016.1080p.BluRay.H264-AAA", 900)
	short, restored := filmRel("Quiet.Harbour.2016.1080p.BluRay.H264-AAA", 900), filmRel("The.Quiet.Harbour.Restored.2016.1080p.BluRay.H264-AAA", 900)
	byID := filmRel("The.Quiet.Harbour.2016.720p.BluRay.H264-DDD", 900)
	byID.TitleIDs = core.IDs{TMDB: 603}
	for _, tc := range []struct {
		name    string
		copies  []core.Release
		known   bool
		answers bool
		want    string // "" = nothing plays
	}{
		{"alone", []core.Release{plain}, true, true, plain.ID},
		{"alone, German", []core.Release{german}, true, true, german.ID},
		{"beside its own", []core.Release{plain, own}, true, true, own.ID},
		{"German beside its own", []core.Release{german, own}, true, true, own.ID},
		{"without the article beside its own", []core.Release{short, own}, true, true, own.ID},
		{"beside one with an identifier", []core.Release{plain, byID}, true, true, byID.ID},
		{"no other film known", []core.Release{plain, own}, false, true, plain.ID},
		{"no answer", []core.Release{plain, own}, true, false, plain.ID},
		{"an edition alone", []core.Release{restored}, true, true, ""},
	} {
		s := filmService(t, Options{OtherFilmNamed: func(_ context.Context, _ core.RatingKey, name string, year, beside int) (bool, error) {
			if !tc.answers {
				return false, context.DeadlineExceeded
			}
			return tc.known && releaseparse.TitlesMatch(name, "The Quiet Harbour") && year-beside <= 2016 && year+beside >= 2016, nil
		}}, tc.copies...)
		film := recentFilm(3400, -3300)
		film.Title, film.OriginalTitle, film.Language, film.Year = "The Quiet Harbour", "", "", 2017
		res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()})
		if got := ""; err == nil {
			if got = res.Release.ID; got != tc.want {
				t.Errorf("%s: Play takes %s, want %q", tc.name, got, tc.want)
			}
		} else if tc.want != "" {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.want)
		}
	}
}

// Showing a new film stays strict: a copy with a known namesake's year shows it not.
func TestNamesakesYearShowsNothing(t *testing.T) {
	film := recentFilm(60, -20)
	twin := *film
	twin.Key, twin.IDs, twin.Year = core.MovieKey(604), core.IDs{TMDB: 604}, 2025
	twin.Released, twin.CinemaReleased, twin.FirstPublicScreening = filmNow.AddDate(-1, 0, 0), filmNow.AddDate(-1, 0, 0), filmNow.AddDate(-1, 0, 0)
	twin.HomeVideoReleased, twin.HomeReleased = filmNow.AddDate(0, -8, 0), filmNow.AddDate(0, -8, 0)
	for _, known := range []bool{true, false} {
		s := filmService(t, Options{FilmNamesakes: func(context.Context, *core.Title) ([]core.Title, error) {
			if known {
				return []core.Title{twin}, nil
			}
			return nil, nil
		}})
		if _, reason, err := s.FeedCandidate(t.Context(), film, filmRel("The.Signal.2025.1080p.WEB-DL.H264-AAA", 3)); err != nil || (reason == "") == known {
			t.Errorf("namesake known=%v: %q, %v", known, reason, err)
		}
	}
}

// A channel leaves a copy to the other film as Play does, also when this film's own is
// known but not ready. A film that has no copy with its own year airs as before.
func TestChannelLeavesACopyToTheOtherFilm(t *testing.T) {
	own := filmRel("The.Quiet.Harbour.2017.720p.BluRay.H264-BBB", 900)
	other := filmRel("The.Quiet.Harbour.2016.1080p.BluRay.H264-AAA", 900)
	film := recentFilm(3400, -3300)
	film.Title, film.OriginalTitle, film.Language, film.Year = "The Quiet Harbour", "", "", 2017
	caps := webCaps()
	caps.BroadcastBitrateKbps = 40000
	for _, tc := range []struct {
		name   string
		copies []core.Release
		ready  []core.Release
		want   string
	}{
		{"its own isn't ready", []core.Release{other, own}, []core.Release{other}, ""},
		{"its own is ready", []core.Release{other, own}, []core.Release{other, own}, own.ID},
		{"it has no own copy", []core.Release{other}, []core.Release{other}, other.ID},
	} {
		s := filmService(t, Options{OtherFilmNamed: func(_ context.Context, _ core.RatingKey, name string, year, beside int) (bool, error) {
			return releaseparse.TitlesMatch(name, film.Title) && year-beside <= 2016 && year+beside >= 2016, nil
		}}, tc.copies...)
		for _, r := range tc.ready {
			s.markVerifiedKeys(t.Context(), s.allVerificationKeys(r))
		}
		for _, prefer := range []string{"", other.ID} {
			want := tc.want
			if prefer != "" && want == own.ID {
				want = "" // asked for by its ID the other film's copy isn't this film's either
			}
			got, _ := s.readyChannelFrom(t.Context(), core.ResolveRequest{Title: film, Client: caps, Prefer: prefer}, tc.copies)
			if got.ID != want {
				t.Errorf("%s, asked for %q: the channel takes %q, want %q", tc.name, prefer, got.ID, want)
			}
		}
	}
}

// A film whose title ends in "Tab" was shown and didn't play: the word was taken for the
// 3D tag of the same name, and 3D doesn't play by itself.
func TestTitleThatEndsInATagPlays(t *testing.T) {
	film := recentFilm(40, -15)
	film.Title, film.OriginalTitle, film.AlternativeTitles = "Harbor Lights 2 - Part 1: On Tab", "", []string{"Harbor Lights 2"}
	flat := filmRel("Harbor.Lights.2.2026.Part.1.On.Tab.1080p.WEB-DL.H.264-AAA", 12)
	for _, tc := range []struct {
		release core.Release
		plays   bool
	}{{flat, true}, {filmRel("Harbor.Lights.2.2026.Part.1.On.Tab.1080p.3D.TAB.BluRay.H264-AAA", 12), false}} {
		s := filmService(t, Options{}, tc.release)
		_, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()})
		if reason := s.DiscoveryCandidate(t.Context(), film, tc.release); (err == nil) != tc.plays || (reason == "") != tc.plays {
			t.Errorf("%s: plays %v, refused for %q", tc.release.Name, err, reason)
		}
	}
}

// A film whose stored dates are 0.4.1's, a home date ahead and nothing about the cinemas,
// plays and lists its copies: none was posted "before the film was shown anywhere".
func TestFilmWithOnlyAHomeDatePlays(t *testing.T) {
	for _, home := range []int{3, 30} {
		film := recentFilm(40, home)
		film.CinemaReleased, film.FirstPublicScreening = time.Time{}, time.Time{}
		copyOf := filmRel("The.Signal.2026.HC.1080p.WEB-DL.H.264-AAA", 8)
		s := filmService(t, Options{}, copyOf)
		if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()}); err != nil {
			t.Errorf("home in %d days: doesn't play: %v", home, err)
		}
		versions, err := s.Variants(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()}, 20)
		if err != nil || !slices.ContainsFunc(versions, func(v core.ReleaseVariant) bool { return v.Release.ID == copyOf.ID }) {
			t.Errorf("home in %d days: not among the versions: %d, %v", home, len(versions), err)
		}
	}
}

// A shown film whose only copy names its streaming service plays, although the copy came
// in the film's first weeks in cinemas. It shows no film that is hidden, unless the film
// is out for long by now. A copy that is only called WEB does neither, nor does one that
// was posted before the film was shown anywhere.
func TestShownFilmPlaysItsCopyFromAService(t *testing.T) {
	const service, web = "The.Signal.2026.1080p.AMZN.WEBRip.HEVC.10bit.AAC-AAA", "The.Signal.2026.1080p.WEB.H264-AAA"
	for _, tc := range []struct {
		name                      string
		started, posted           int // days ago
		shown, plays, real, holds bool
	}{
		{service, 20, 15, true, true, false, true},
		{service, 20, 15, false, false, false, true},
		{service, 20, 30, true, false, false, false},
		{service, 61, 56, false, true, true, true},
		{web, 20, 15, true, false, false, false},
	} {
		film, r := recentFilm(tc.started, 0), filmRel(tc.name, float64(tc.posted))
		s := filmService(t, Options{FilmShown: func(context.Context, core.RatingKey) bool { return tc.shown }}, r)
		_, err := s.Resolve(t.Context(), core.ResolveRequest{Title: film, Client: webCaps()})
		if (err == nil) != tc.plays {
			t.Errorf("%+v: plays %v", tc, err)
		}
		if got := s.HomeCopyReal(t.Context(), film, []core.Release{r}); got != tc.real {
			t.Errorf("%+v: says that the film is out at home=%v", tc, got)
		}
		if got := !releasepolicy.DefaultFilmRule.SpeaksAgainstShown(film, r, filmNow); got != tc.holds {
			t.Errorf("%+v: holds a shown film=%v", tc, got)
		}
	}
}
