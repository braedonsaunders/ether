package releasepolicy

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

var filmNow = time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)

func filmDay(n int) time.Time { return filmNow.AddDate(0, 0, n) }

// cinemaFilm came to cinemas so many days ago. home 0 = no home date.
func cinemaFilm(title string, started, home int) *core.Title {
	t := &core.Title{Type: core.TypeMovie, Title: title, Year: 2026, Runtime: 115 * time.Minute, Released: filmDay(-started),
		CinemaReleased: filmDay(-started), HomeReleaseChecked: true, TheatricalReleaseKnown: true}
	t.FirstPublicScreening = t.Released.AddDate(0, 0, -5)
	if home != 0 {
		t.HomeVideoReleased = filmDay(home)
		t.HomeReleased = t.HomeVideoReleased
	}
	return t
}

func filmCopy(name string, posted time.Time) FilmCopy {
	return FilmCopy{Release: core.Release{Name: name, PubDate: posted}, Posted: posted}
}

func TestFilmsAreJudgedByTheirCopies(t *testing.T) {
	at := func(day, hour int) time.Time { return filmDay(day).Add(time.Duration(hour) * time.Hour) }
	harborLights := []FilmCopy{
		filmCopy("Harbor.Lights.2026.HC.1080p.WEB-DL.AAC5.1.H.264-GRPA", at(-8, 0)),
		filmCopy("Harbor.Lights.2026.HC.1080p.WEBRip.EN-GRPB", at(-8, 4)),
		filmCopy("harbor.lights.2026.hc.720p.web.h264-grpc", at(-8, 9)),
		filmCopy("harbor.lights.2026.hc.web.h264-grpd", at(-8, 9)),
		filmCopy("Harbor.Lights.2026.1080p.WEBRip.HEVC.10bit.AAC5.1-GRPE", at(-5, 0)),
		filmCopy("Harbor.Lights.2026.1080p.CAM.x264-GRPK", at(-40, 0)),
		filmCopy("Cold Lantern (2024) 720p WEBRip x264 -GRPG", at(-12, 0)),
		filmCopy("Copper Moon (2026) 720p WEBRip x264 -GRPG", at(-12, 0)),
		filmCopy("Harbor Lights The Voyage-2024-720p-WEBRip-GRPG.MX-", at(-4, 0)),
		filmCopy("Harbor.Lights.1997.DVDRip.x264-GRPH", at(-4, 0)),
	}
	for _, tc := range []struct {
		name   string
		film   *core.Title
		copies []FilmCopy
		show   bool
		uses   []CopyUse
	}{
		{"four groups with a foreign digital copy, home date ahead", cinemaFilm("Harbor Lights", 44, 4), harborLights, true,
			[]CopyUse{CopyPlays, CopyPlays, CopyPlays, CopyPlays, CopyPlays, CopyCinema, CopyRefused, CopyRefused, CopyRefused, CopyRefused}},
		{"one group, burned-in subtitles, a month after the start", cinemaFilm("Paper Boats", 34, 4),
			[]FilmCopy{filmCopy("Paper.Boats.2026.WEB.1080p.HC.KR.EN-GRPB", at(-2, 0))}, true, []CopyUse{CopyPlays}},
		{"filmed screens named web two days after the start", cinemaFilm("Glass River: The Return", 9, 0), []FilmCopy{
			filmCopy("glass.river.the.return.2026.web.h264-grpd", at(-7, 0)),
			filmCopy("glass.river.the.return.2026.720p.web.h264-grpc", at(-7, 1)),
			filmCopy("Glass.River.The.Return.2026.1080p.WEB.h264-GRPI", at(-6, 8)),
			filmCopy("Glass.River.The.Return.A.Special.Look.2026.1080p.DSNP.WEB-DL.DDP5.1.H.264-GRPJ", at(-6, 8)),
			filmCopy("Glass.River.The.Return.2026.1080p.HDTS.HEVC.10bit.AAC-GRPE", at(-6, 0)),
		}, false, []CopyUse{CopyDoubted, CopyDoubted, CopyDoubted, CopyRefused, CopyCinema}},
		{"the same copies when the film has been out for six weeks", cinemaFilm("Glass River: The Return", 45, 20), []FilmCopy{
			filmCopy("glass.river.the.return.2026.web.h264-grpd", at(-43, 0)),
			filmCopy("Glass.River.The.Return.2026.1080p.WEB.h264-GRPI", at(-42, 0)),
		}, false, []CopyUse{CopyDoubted, CopyDoubted}},
		{"only recordings from cinemas", cinemaFilm("Harbor Lights", 20, 0), []FilmCopy{
			filmCopy("Harbor.Lights.2026.1080p.CAM.x264-GRPK", at(-18, 0)), filmCopy("Harbor.Lights.2026.HDTS.x264-AAA", at(-3, 0)),
			filmCopy("Harbor Lights 2026 1080p HC DCPRip AAC5 1", at(-3, 0)),
		}, false, []CopyUse{CopyCinema, CopyCinema, CopyDoubted}},
		{"one early copy names a service", cinemaFilm("Harbor Lights", 6, 0),
			[]FilmCopy{filmCopy("Harbor.Lights.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-FLUX", at(-4, 0))}, false, []CopyUse{CopyDoubted}},
		{"cinema and a service on the same day", cinemaFilm("Harbor Lights", 6, 0), []FilmCopy{
			filmCopy("Harbor.Lights.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-FLUX", at(-5, 0)),
			filmCopy("Harbor.Lights.2026.2160p.AMZN.WEB-DL.DDP5.1.H.265-NTb", at(-5, 0)),
			filmCopy("harbor.lights.2026.web.h264-grpd", at(-5, 0)),
		}, true, []CopyUse{CopyPlays, CopyPlays, CopyDoubted}},
		{"one poster under two names", cinemaFilm("Harbor Lights", 25, 10), []FilmCopy{
			filmCopy("harbor.lights.2026.web.h264-grpd", at(-3, 0)), filmCopy("harbor.lights.2026.720p.web.h264-grpc", at(-3, 2)),
		}, false, []CopyUse{CopyDoubted, CopyDoubted}},
		{"two groups a day apart", cinemaFilm("Harbor Lights", 25, 10), []FilmCopy{
			filmCopy("harbor.lights.2026.web.h264-grpd", at(-3, 0)), filmCopy("Harbor.Lights.2026.1080p.WEBRip.x265-GRPF", at(-2, 0)),
		}, true, []CopyUse{CopyPlays, CopyPlays}},
		{"the same release posted again later", cinemaFilm("Harbor Lights", 25, 10), []FilmCopy{
			filmCopy("harbor.lights.2026.web.h264-grpd", at(-23, 0)), filmCopy("Harbor Lights 2026 WEB H264-grpd", at(-2, 0)),
			filmCopy("Harbor.Lights.2026.1080p.WEBRip.x265-GRPF", at(-2, 0)),
		}, false, []CopyUse{CopyDoubted, CopyDoubted, CopyDoubted}},
		{"no posting time before the home date", cinemaFilm("Harbor Lights", 25, 10), []FilmCopy{
			filmCopy("Harbor.Lights.2026.1080p.WEB-DL.H264-AAA", time.Time{}), filmCopy("Harbor.Lights.2026.1080p.WEB-DL.H264-BBB", time.Time{}),
		}, false, []CopyUse{CopyDoubted, CopyDoubted}},
		{"no posting time after the home date", cinemaFilm("Harbor Lights", 60, -5),
			[]FilmCopy{filmCopy("Harbor.Lights.2026.1080p.WEB-DL.H264-AAA", time.Time{})}, true, []CopyUse{CopyPlays}},
		{"a month after the start, no home date known", cinemaFilm("Harbor Lights", 40, 0),
			[]FilmCopy{filmCopy("Harbor.Lights.2026.1080p.WEB-DL.H264-AAA", at(-5, 0))}, true, []CopyUse{CopyPlays}},
		{"on day 60 an early copy still waits", cinemaFilm("Harbor Lights", 61, 0), []FilmCopy{
			filmCopy("Harbor.Lights.2026.1080p.WEB.H264-AAA", at(-59, 0)), filmCopy("Harbor.Lights.2026.720p.WEB.H264-BBB", at(-41, 0)),
		}, true, []CopyUse{CopyDoubted, CopyBehind}},
		{"on day 60 a copy without a time counts", cinemaFilm("Harbor Lights", 61, 0), []FilmCopy{filmCopy("Harbor Lights (2026)", time.Time{})}, true, []CopyUse{CopyBehind}},
		{"before day 60 it doesn't", cinemaFilm("Harbor Lights", 59, 0), []FilmCopy{filmCopy("Harbor Lights (2026)", time.Time{})}, false, []CopyUse{CopyDoubted}},
		{"a year later it counts, behind better ones", cinemaFilm("Harbor Lights", 366, 0),
			[]FilmCopy{filmCopy("Harbor.Lights.2026.1080p.WEB.H264-AAA", at(-364, 0))}, true, []CopyUse{CopyBehind}},
		{"another film of that name", cinemaFilm("Harbor Lights", 40, 0), []FilmCopy{
			filmCopy("Harbor.Lights.2019.1080p.WEB-DL.H264-AAA", at(-5, 0)), filmCopy("Harbor.Lights.S01E02.1080p.WEB-DL.H264-AAA", at(-5, 0)),
		}, false, []CopyUse{CopyRefused, CopyRefused}},
		{"festival year beside it", cinemaFilm("Harbor Lights", 40, 0),
			[]FilmCopy{filmCopy("Harbor.Lights.2025.1080p.WEB-DL.H264-AAA", at(-5, 0))}, true, []CopyUse{CopyPlays}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := DefaultFilmRule.Judge(tc.film, tc.copies, filmNow)
			if got.Show != tc.show {
				t.Errorf("shown = %v (%s), want %v", got.Show, got.Reason, tc.show)
			}
			for i, use := range tc.uses {
				if got.Copies[i].Use != use {
					t.Errorf("%s: %s (%s), want %s", tc.copies[i].Release.Name, got.Copies[i].Use, got.Copies[i].Reason, use)
				}
			}
		})
	}
}

// Dates that nobody has read, or that name no home release, don't make a film one
// that never was in cinemas.
func TestFilmWithoutReadDatesIsJudgedAsInCinemas(t *testing.T) {
	unread := &core.Title{Type: core.TypeMovie, Title: "Harbor Lights", Year: 2026, Released: filmDay(-3)}
	read := *unread
	read.HomeReleaseChecked = true
	early := []FilmCopy{filmCopy("Harbor.Lights.2026.1080p.WEB.H264-AAA", filmDay(-2))}
	for name, film := range map[string]*core.Title{"never read": unread, "read, nothing known": &read} {
		if got := DefaultFilmRule.Judge(film, early, filmNow); got.Show {
			t.Errorf("%s: shown: %s", name, got.Reason)
		}
	}
	if !MoviePublicationFor(unread, filmNow).DatesUnknown || MoviePublicationFor(&read, filmNow).DatesUnknown {
		t.Error("unread dates aren't told from read ones")
	}
}

// A watch provider says that the film is out, not since when: the first weeks in
// cinemas count only when it was listed in them.
func TestWatchProviderShowsAFilm(t *testing.T) {
	copies := []FilmCopy{filmCopy("Harbor.Lights.2026.1080p.WEB.H264-AAA", filmDay(-28)), filmCopy("Harbor.Lights.2026.720p.WEB.H264-BBB", filmDay(-4))}
	for _, tc := range []struct {
		name         string
		started, saw int
		want         [2]CopyUse
	}{
		{"seen today for the first time", 30, 0, [2]CopyUse{CopyDoubted, CopyPlays}},
		{"seen in the first week", 30, -26, [2]CopyUse{CopyPlays, CopyPlays}},
	} {
		film := cinemaFilm("Harbor Lights", tc.started, 20)
		film.HomeListedAt = filmDay(tc.saw)
		got := DefaultFilmRule.Judge(film, copies, filmNow)
		if got.Copies[0].Use != tc.want[0] || got.Copies[1].Use != tc.want[1] {
			t.Errorf("%s: %+v, want %v", tc.name, got.Copies, tc.want)
		}
	}
}

// The file can prove a single copy, or refuse it. A filmed screen has the film's
// length as well, so it proves nothing in the first two weeks.
func TestLookingAtTheFile(t *testing.T) {
	media := func(length time.Duration, height int) *core.MediaInfo {
		return &core.MediaInfo{Duration: length, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: height * 16 / 9, Height: height}}}
	}
	for _, tc := range []struct {
		name   string
		posted int
		media  *core.MediaInfo
		want   CopyUse
	}{
		{"not looked at", -3, nil, CopyDoubted},
		{"fits", -3, media(113*time.Minute, 1080), CopyPlays},
		{"fits, but posted in the first days", -22, media(113*time.Minute, 1080), CopyDoubted},
		{"smaller than its name says", -3, media(113*time.Minute, 480), CopyDoubted},
		{"a clip", -3, media(4*time.Minute, 1080), CopyRefused},
	} {
		c := filmCopy("Harbor.Lights.2026.1080p.WEB-DL.H264-AAA", filmDay(tc.posted))
		c.Media = tc.media
		if got := DefaultFilmRule.Judge(cinemaFilm("Harbor Lights", 24, 10), []FilmCopy{c}, filmNow).Copies[0]; got.Use != tc.want {
			t.Errorf("%s: %s (%s), want %s", tc.name, got.Use, got.Reason, tc.want)
		}
	}
}

// Copies of films of every age whose copies came before the home date that TMDB
// knows play, and so does the owner's own file at any time.
func TestOldFilmsAndOwnFiles(t *testing.T) {
	for _, year := range []int{1985, 1999, 2010, 2016, 2024} {
		film := &core.Title{Type: core.TypeMovie, Title: "Paper Harbour", Year: year, HomeReleaseChecked: true, TheatricalReleaseKnown: true}
		film.Released = time.Date(year, 3, 1, 0, 0, 0, 0, time.UTC)
		film.FirstPublicScreening, film.CinemaReleased = film.Released, film.Released
		for name, home := range map[string]time.Time{"no home date": {}, "months later": film.Released.AddDate(0, 9, 0), "a new edition": filmDay(90)} {
			film.HomeVideoReleased = home
			for _, posted := range []time.Time{{}, film.Released.AddDate(0, 0, 5), film.Released.AddDate(0, 2, 0), filmDay(-1)} {
				c := filmCopy(fmt.Sprintf("Paper.Harbour.%d.1080p.WEB-DL.H264-GRP", year), posted)
				if got := DefaultFilmRule.Judge(film, []FilmCopy{c}, filmNow); !got.Show {
					t.Errorf("%d, %s, posted %s: hidden: %+v", year, name, posted.Format(time.DateOnly), got.Copies[0])
				}
			}
		}
	}
	// TMDB can list only a new edition or a return to cinemas for an old film.
	again := cinemaFilm("Paper Harbour", 3, 0)
	again.Year = 1985
	if got := DefaultFilmRule.Judge(again, []FilmCopy{filmCopy("Paper.Harbour.1985.1080p.BluRay.x264-GRP", filmDay(-900))}, filmNow); !got.Show {
		t.Errorf("an old film back in cinemas is hidden: %+v", got.Copies[0])
	}
	own := FilmCopy{Release: core.Release{Name: "whatever.mkv", Protocol: "direct", GUID: "local-file:1", Size: 1, PubDate: filmDay(-1)}}
	if got := DefaultFilmRule.Judge(cinemaFilm("Harbor Lights", 2, 0), []FilmCopy{own}, filmNow); !got.Show {
		t.Errorf("the owner's file is judged: %+v", got.Copies[0])
	}
}

// A film that TMDB lists only at home or on TV has no first days in cinemas, and its
// groups all post within the hour. Without any date nobody knows that.
func TestFilmThatNeverWasInCinemas(t *testing.T) {
	copies := []FilmCopy{filmCopy("Harbor.Lights.2026.1080p.WEB.h264-AAA", filmDay(-2)), filmCopy("harbor.lights.2026.720p.web.h264-bbb", filmDay(-2).Add(time.Minute))}
	for name, tc := range map[string]struct {
		home, none, show bool
		rule             FilmRule
	}{
		"a home date, no cinema":           {true, true, true, DefaultFilmRule},
		"nothing listed":                   {false, true, false, DefaultFilmRule},
		"nothing listed, taken for home":   {false, true, true, FilmRule{DefaultFilmRule.Early, DefaultFilmRule.Apart, true}},
		"a home date, cinema never stored": {true, false, false, DefaultFilmRule},
	} {
		film := &core.Title{Type: core.TypeMovie, Title: "Harbor Lights", Year: 2026, Released: filmDay(-3), HomeReleaseChecked: true, NoCinemaRelease: tc.none}
		if tc.home {
			film.HomeVideoReleased = filmDay(20)
		}
		if got := tc.rule.Judge(film, copies, filmNow); got.Show != tc.show {
			t.Errorf("%s: shown=%v: %+v", name, got.Show, got.Copies)
		}
	}
}

// Copies come up to a week before the listed day, and a listing before the cinema
// start counts from its own day. Before that nobody can have the film.
func TestTheWeekBeforeTheHomeDate(t *testing.T) {
	atHome := &core.Title{Type: core.TypeMovie, Title: "Harbor Lights", Year: 2026, Released: filmDay(-1), HomeReleased: filmDay(-1), FirstPublicScreening: filmDay(-1), HomeReleaseChecked: true, NoCinemaRelease: true}
	listed := cinemaFilm("Harbor Lights", 2, 0)
	listed.FirstPublicScreening, listed.HomeListedAt = listed.Released, filmDay(-10)
	for _, tc := range []struct {
		name   string
		film   *core.Title
		posted int
		want   CopyUse
	}{
		{"six days before", cinemaFilm("Harbor Lights", 28, 6), 0, CopyPlays},
		{"eight days before", cinemaFilm("Harbor Lights", 28, 8), 0, CopyDoubted},
		{"days before it is on TV", atHome, -6, CopyPlays},
		{"weeks before it is on TV", atHome, -20, CopyRefused},
		{"with a provider before the cinema start", listed, -9, CopyPlays},
		{"before that provider", listed, -14, CopyRefused},
	} {
		for _, name := range []string{"Harbor.Lights.2026.1080p.BluRay.x264-AAA", "Harbor.Lights.2026.1080p.WEB.h264-AAA"} {
			if got := DefaultFilmRule.Judge(tc.film, []FilmCopy{filmCopy(name, filmDay(tc.posted))}, filmNow).Copies[0]; got.Use != tc.want {
				t.Errorf("%s: %s: %s (%s), want %s", tc.name, name, got.Use, got.Reason, tc.want)
			}
		}
	}
}

// What the same copies have shown once they show on every later day, also when a home
// date becomes known on the way.
func TestAFilmDoesNotVanishAgain(t *testing.T) {
	start := filmDay(-400)
	at := func(day int) time.Time { return start.AddDate(0, 0, day) }
	names := []string{"Harbor.Lights.2026.1080p.WEB.H264-AAA", "Harbor.Lights.2026.720p.HC.WEBRip-BBB", "Harbor.Lights.2026.1080p.AMZN.WEB-DL-CCC", "Harbor.Lights.2026.1080p.BluRay-DDD", "Harbor Lights (2026)", "Harbor.Lights.2026.1080p.DCPRip-EEE"}
	for _, home := range []int{0, 20, 45, 70, 130} {
		for _, known := range []int{0, 25, 61, 100} { // the day on which the home date is listed
			for _, posted := range []int{-1000, 2, 13, 14, 20, 29, 30, 65} {
				for i, name := range names {
					var copies []FilmCopy
					shown := -1
					for day := posted; day <= 400; day++ {
						if day < 1 {
							continue
						}
						if copies == nil {
							when := at(posted)
							if posted == -1000 {
								when = time.Time{}
							}
							copies = []FilmCopy{filmCopy(name, when)}
							if i == 0 && posted >= 0 {
								copies = append(copies, filmCopy("Harbor.Lights.2026.1080p.WEB.H264-ZZZ", when.AddDate(0, 0, 1)))
							}
						}
						film := &core.Title{Type: core.TypeMovie, Title: "Harbor Lights", Year: start.Year(), Released: start, CinemaReleased: start, FirstPublicScreening: start, HomeReleaseChecked: true, TheatricalReleaseKnown: true}
						film.Year = 2026
						if home != 0 && day >= known {
							film.HomeVideoReleased = at(home)
						}
						show := DefaultFilmRule.Judge(film, copies, at(day)).Show
						if show && shown < 0 {
							shown = day
						}
						if !show && shown >= 0 {
							t.Fatalf("%s posted on day %d, home on day %d and known on day %d: shown on day %d, hidden on day %d", name, posted, home, known, shown, day)
						}
					}
				}
			}
		}
	}
}

// A DCPRip is made from the file that cinemas get. It shows a film at no time and
// plays when the film is out.
func TestCinemaFileShowsNothing(t *testing.T) {
	for _, tc := range []struct {
		started, home int
		want          CopyUse
	}{{20, 10, CopyDoubted}, {60, -5, CopyCinema}, {40, 0, CopyDoubted}, {400, 0, CopyCinema}} {
		got := DefaultFilmRule.Judge(cinemaFilm("Harbor Lights", tc.started, tc.home), []FilmCopy{filmCopy("Harbor Lights 2026 1080p HC DCPRip AAC5 1 [Dub]", filmDay(-2))}, filmNow)
		if got.Show || got.Copies[0].Use != tc.want {
			t.Errorf("day %d, home %d: shown=%v, %s, want %s", tc.started, tc.home, got.Show, got.Copies[0].Use, tc.want)
		}
	}
}

// Names and years that release groups write in their own way are still a new film,
// when no other film is known by them.
func TestNamesOfOneFilm(t *testing.T) {
	film := cinemaFilm("The Baker and the Thief", 100, -40)
	for name, fits := range map[string]bool{
		"The.Baker.and.the.Thief.2024.1080p.WEB-DL.H264-AAA":        true,
		"Hikari.The.Baker.and.the.Thief.2026.1080p.WEB-DL.H264-AAA": true,
		"The.Baker.and.the.Thief.2021.1080p.WEB-DL.H264-AAA":        false,
		"Hikari.The.Baker.and.the.Thief.2023.1080p.WEB-DL.H264-AAA": false,
		"Making.of.The.Baker.and.the.Thief.2026.1080p.WEB-DL-AAA":   false,
	} {
		for _, asked := range []bool{true, false} {
			c := filmCopy(name, filmDay(-3))
			c.NoOtherFilm = asked
			if got := DefaultFilmRule.Judge(film, []FilmCopy{c}, filmNow); got.Show != (fits && asked) {
				t.Errorf("%s, catalogue asked=%v: shown=%v, want %v", name, asked, got.Show, fits && asked)
			}
			old := *cinemaFilm("The Baker and the Thief", 800, -700)
			old.Year = 2026
			if got := DefaultFilmRule.Judge(&old, []FilmCopy{c}, filmNow); got.Show {
				t.Errorf("%s shows an old film", name)
			}
		}
	}
	short := cinemaFilm("Harbor Lights", 100, -40)
	short.Year = 2023
	for year, first := range map[int]time.Time{2026: short.Released, 2025: {}} {
		short.CinemaReleased, short.FirstPublicScreening, short.Released = first, first, first
		short.HomeVideoReleased, short.HomeReleased = first, first
		if got := NearlyFits(short, core.Release{Name: fmt.Sprintf("Harbor.Lights.%d.1080p.WEB-DL-AAA", year)}) == NameLoose; got != (year == 2026) {
			t.Errorf("a film of 2023 named %d: %v", year, got)
		}
	}
}

// Two films can share a name and a year. The first thing that tells them apart says
// whose copy it is; when nothing does, it shows neither.
func TestFilmsOfTheSameName(t *testing.T) {
	film := func(key int64, title string, year int, length time.Duration, popularity float64, home int) core.Title {
		f := *cinemaFilm(title, 60, home)
		f.Key, f.Year, f.Runtime, f.Popularity = core.MovieKey(key), year, length, popularity
		f.IDs = core.IDs{TMDB: key}
		return f
	}
	feature := film(1, "Lighthouse", 2026, 98*time.Minute, 32, -20)
	short := film(2, "LIGHTHOUSE", 2026, 9*time.Minute, 1, 0)
	twin := film(3, "Lighthouse", 2026, 98*time.Minute, 30, -20)
	in := film(4, "Lighthouse", 2026, 90*time.Minute, 30, 0)
	older := film(5, "Lighthouse", 2025, 98*time.Minute, 30, -20)
	older.Released, older.CinemaReleased, older.FirstPublicScreening = filmDay(-400), filmDay(-400), filmDay(-400)
	article := film(6, "The Lighthouse", 2026, 98*time.Minute, 30, -20)
	small := film(7, "Lighthouse", 2026, 98*time.Minute, 7, -20)
	unknownLength := film(12, "Lighthouse", 2026, 0, 7, -20)
	longOutFilm := film(13, "Lighthouse", 2026, 98*time.Minute, 30, -300)
	longOutFilm.Released, longOutFilm.CinemaReleased, longOutFilm.FirstPublicScreening = filmDay(-340), filmDay(-340), filmDay(-340)
	longOutFilm.Year = 2026
	festival := film(14, "Lighthouse", 2026, 98*time.Minute, 30, -20)
	festival.FirstPublicScreening = time.Date(2025, 9, 1, 0, 0, 0, 0, time.UTC)
	other := film(15, "Lighthouse", 2027, 98*time.Minute, 30, -20)
	plain := filmCopy("Lighthouse.2026.1080p.WEB-DL.H.264-AAA", filmDay(-3))
	named := filmCopy("The.Lighthouse.2026.1080p.WEB-DL.H.264-AAA", filmDay(-3))
	german := film(8, "Das Haus", 2026, 98*time.Minute, 30, -20)
	german.EnglishTitle = "The House"
	unknown := film(9, "The House", 2026, 98*time.Minute, 1, -20)
	house := filmCopy("The.House.2026.1080p.WEB-DL.H.264-AAA", filmDay(-3))
	quiet, coming := film(10, "Lighthouse", 2026, 98*time.Minute, 2, 0), film(11, "Lighthouse", 2026, 98*time.Minute, 60, 0)
	coming.Released, coming.CinemaReleased, coming.FirstPublicScreening = filmDay(5), filmDay(5), filmDay(5)
	soon, coming2 := article, feature
	for _, f := range []*core.Title{&soon, &coming2} {
		f.Released, f.CinemaReleased, f.FirstPublicScreening = filmDay(-2), filmDay(-2), filmDay(-2)
		f.HomeVideoReleased, f.HomeReleased = filmDay(-2), filmDay(-2)
	}
	early := film(16, "Lighthouse", 2026, 98*time.Minute, 100, 10)
	old := filmCopy("Lighthouse.2026.1080p.AMZN.WEB-DL.H.264-AAA", filmDay(-10))
	withID := plain
	withID.Release.TitleIDs = core.IDs{TMDB: 3}
	echoed := withID
	echoed.Release.TitleIDsEchoed = true
	for _, tc := range []struct {
		name  string
		a, b  core.Title
		copy  FilmCopy
		first bool // shown by the copy
		other bool
	}{
		{"a short film", feature, short, plain, true, false},
		{"nothing tells them apart", feature, twin, plain, false, false},
		{"only one is out at home", feature, in, plain, true, false},
		{"the year", feature, older, plain, true, false},
		{"an article", feature, article, named, false, true},
		{"without the article", feature, article, plain, true, false},
		{"far better known", feature, small, plain, true, false},
		{"a length nobody knows, better known", feature, unknownLength, plain, true, false},
		{"one is just out, the other for long", twin, longOutFilm, plain, true, false},
		{"the year of the first showing", festival, other, filmCopy("Lighthouse.2025.1080p.WEB-DL.H.264-AAA", filmDay(-3)), true, false},
		{"only in cinemas beside one out for long", quiet, longOutFilm, plain, false, true},
		{"an article beside one that is out", quiet, article, plain, false, false},
		{"a disc two weeks early beside one that is out", early, small, filmCopy("Lighthouse.2026.1080p.BluRay.x264-AAA", filmDay(-3)), true, false},
		{"a language before the year", feature, small, filmCopy("Lighthouse.German.2026.1080p.WEB-DL.H.264-AAA", filmDay(-3)), true, false},
		{"a translated title", german, unknown, house, true, false},
		{"an article, posted before the day of that film", feature, soon, filmCopy("The.Lighthouse.2026.1080p.WEB-DL.H.264-AAA", filmDay(-5)), false, true},
		{"the year, posted before the day of that film", older, coming2, filmCopy("Lighthouse.2026.1080p.WEB-DL.H.264-AAA", filmDay(-5)), false, true},
		{"the other one isn't out yet", quiet, coming, old, true, false},
		{"an ID", feature, twin, withID, false, true},
		{"the ID of the question", feature, twin, echoed, false, false},
	} {
		for _, side := range []struct {
			film, namesake core.Title
			want           bool
		}{{tc.a, tc.b, tc.first}, {tc.b, tc.a, tc.other}} {
			got := DefaultFilmRule.JudgeAmong(&side.film, []core.Title{side.namesake}, []FilmCopy{tc.copy}, filmNow)
			if got.Show != side.want {
				t.Errorf("%s: %q (%d) shown=%v (%s), want %v", tc.name, side.film.Title, side.film.Key, got.Show, got.Copies[0].Reason, side.want)
			}
		}
	}
}

// An add-on's copy carries the identifiers of the question. They don't make another
// film's copy this film's.
func TestAnotherFilmProvesNothing(t *testing.T) {
	film := cinemaFilm("Harbor Lights", 25, 14)
	film.IDs = core.IDs{TMDB: 1567605}
	other := filmCopy("Cold.Lantern.2024.1080p.WEB-DL.H.264-AAA", filmDay(-3))
	other.Release.TitleIDs, other.Release.TitleIDsEchoed = film.IDs, true
	single := filmCopy("Harbor.Lights.2026.1080p.WEB.h264-BBB", filmDay(-5))
	if got := DefaultFilmRule.Judge(film, []FilmCopy{other, single}, filmNow); got.Show || got.Copies[0].Use != CopyRefused {
		t.Errorf("shown=%v: %+v", got.Show, got.Copies)
	}
}

// Released can be a cinema release elsewhere, months after the first.
func TestFirstCinemaReleaseCounts(t *testing.T) {
	film := cinemaFilm("Harbor Lights", 150, 0)
	film.Released = filmDay(-5)
	if got := DefaultFilmRule.Judge(film, []FilmCopy{filmCopy("Harbor.Lights.2026.1080p.WEB-DL.H.264-AAA", filmDay(-90))}, filmNow); !got.Show {
		t.Errorf("hidden: %+v", got.Copies)
	}
}

// A copy from the first two weeks is known as such whatever its name leaves out.
func TestEarlyCopyWithoutASource(t *testing.T) {
	got := DefaultFilmRule.Judge(cinemaFilm("Harbor Lights", 25, 10), []FilmCopy{filmCopy("Harbor.Lights.2026.1080p.x264-AAA", filmDay(-23)), filmCopy("Harbor.Lights.2026.1080p.x264-BBB", filmDay(-3))}, filmNow).Copies
	if got[0].Reason != TooSoon || got[1].Reason == TooSoon {
		t.Errorf("reasons %q and %q", got[0].Reason, got[1].Reason)
	}
}
