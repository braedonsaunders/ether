package resolver

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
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
