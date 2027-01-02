package availability

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// film stores a film that was in cinemas from the first day and at home from the second,
// "" if nobody knows when.
func (x *episodeServer) film(id int64, name, cinemas, home string) {
	x.t.Helper()
	if err := x.cat.UpsertTitle(x.t.Context(), core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: name, Year: 2026, Language: "en",
		Released: x.at(cinemas), Popularity: 50}, true); err != nil {
		x.t.Fatal(err)
	}
	var date int64
	if home != "" {
		date = x.at(home).Unix()
	}
	if _, err := x.svc.db.ExecContext(x.t.Context(), `INSERT INTO catalog_home_release(key,checked,earliest_ts) VALUES(?,1,?)`, int64(core.MovieKey(id)), date); err != nil {
		x.t.Fatal(err)
	}
}

func (x *episodeServer) wantFilm(id int64, shown bool, why string) {
	x.t.Helper()
	x.svc.clearVisibility()
	if got := x.svc.FilmShown(x.t.Context(), core.MovieKey(id)); got != shown {
		x.t.Fatalf("%s at %s: shown=%v, want %v", why, x.now.Format("2006-01-02 15:04"), got, shown)
	}
}

func (x *episodeServer) filmSearches() map[string]int {
	out := map[string]int{}
	for _, req := range x.searches {
		if req.Type == core.TypeMovie {
			out[req.Title]++
		}
	}
	return out
}

// The only real copy of a film was posted between two looks at a feed, and more after it
// than the feed shows. It is searched for, and what is found is judged as if the feed
// had told it: a recording from a cinema shows nothing.
func TestAFilmWhoseCopyAFeedHasSkippedIsSearchedFor(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	x.skipping(nil)
	x.film(1, "Harbor Lights", "2026-10-25", "2026-12-08")
	x.film(2, "Paper Boats", "2026-10-25", "2026-12-08")
	x.film(3, "Copper Field", "2026-10-25", "2026-11-20")
	x.film(4, "The Signal", "2026-10-25", "")
	x.film(5, "Late Orchard", "2026-10-25", "2026-12-12")
	x.film(6, "Empty Reef", "2026-10-25", "2026-12-20")
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 10:00")
	if len(x.searches) != 0 {
		t.Fatalf("searched although the feed has told everything: %+v", x.searches)
	}
	x.post("Harbor.Lights.2026.1080p.WEB.H264-QUAY")
	x.post("Paper.Boats.2026.1080p.HDTS.x264-QUAY")
	x.post("Late.Orchard.2026.1080p.WEB.H264-QUAY")
	x.flood()
	x.until("2026-12-11 14:00")
	x.wantFilm(1, true, "the feed has skipped its copy, and a search has found it")
	x.wantFilm(2, false, "only a recording from a cinema was found")
	x.wantFilm(5, false, "its home release day isn't over")
	x.until("2026-12-13 04:00")
	x.wantFilm(5, true, "its home release day is over")
	x.wantFilm(2, false, "only a recording from a cinema was found")
	for name, n := range map[string]int{"Harbor Lights": 1, "Paper Boats": 1, "Late Orchard": 1, "Copper Field": 0, "The Signal": 0, "Empty Reef": 0} {
		if got := x.filmSearches()[name]; got != n {
			t.Errorf("%s: searched for %d times, want %d", name, got, n)
		}
	}
	var kept int
	if err := x.svc.db.QueryRow(`SELECT COUNT(*) FROM availability_releases WHERE rating_key=?`, int64(core.MovieKey(2))).Scan(&kept); err != nil || kept != 1 {
		t.Errorf("%d copies of the recorded film kept (%v), want 1", kept, err)
	}
}

// What isn't there is searched for once more after a further gap, and then not again
// without another one.
func TestAFilmIsSearchedForAgainAfterAnotherGap(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	x.skipping(nil)
	x.film(1, "Harbor Lights", "2026-10-25", "2026-12-08")
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 05:00")
	looks := func(until string, want int, why string) {
		t.Helper()
		x.until(until)
		if got := x.filmSearches()["Harbor Lights"]; got != want {
			t.Fatalf("%s: searched for %d times, want %d", why, got, want)
		}
	}
	x.flood()
	looks("2026-12-12 05:00", 1, "after the first gap")
	x.flood()
	looks("2026-12-13 04:00", 1, "another gap within two days")
	looks("2026-12-14 05:00", 2, "two days later")
	x.post("Harbor.Lights.2026.1080p.WEB.H264-QUAY")
	x.flood()
	looks("2026-12-16 12:00", 3, "after the third gap")
	x.wantFilm(1, true, "its copy was in the third gap")
	x.flood()
	looks("2026-12-19 12:00", 3, "it is shown")
}

// Episodes have the first turn, films have an end every day that a restart doesn't move,
// and those nobody has searched for yet go before the others, the newest first.
func TestFilmsAreSearchedForAfterEpisodesAndHaveAnEndEveryDay(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	x.limit = 10000
	x.skipping(nil)
	const films = 100
	for id := int64(1); id <= films; id++ {
		home := "2026-12-08"
		if id > 90 {
			home = "2026-12-09"
		}
		x.film(id, "Film "+seriesName(id), "2026-10-25", home)
	}
	const series = 8 // more than one round searches for
	for id := int64(501); id <= 500+series; id++ {
		x.series(id, "Show "+seriesName(id), "2026-12-10")
	}
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 04:30")
	x.flood()
	x.until("2026-12-11 16:00")
	if len(x.searches) < series+10 {
		t.Fatalf("only %d searches", len(x.searches))
	}
	for i, req := range x.searches[:series] {
		if req.Type == core.TypeMovie {
			t.Errorf("search %d was for a film, before all episodes had theirs", i+1)
		}
	}
	newest := 0
	for _, req := range x.searches[series : series+10] {
		if req.IDs.TMDB > 90 {
			newest++
		}
	}
	if newest != 10 {
		t.Errorf("%d of the first ten films are the newest, want all", newest)
	}
	count := func() (searched, twice int) {
		for _, n := range x.filmSearches() {
			searched++
			if n > 1 {
				twice++
			}
		}
		return searched, twice
	}
	if n, _ := count(); n != missedFilmsPerDay {
		t.Errorf("%d films on the first day, want %d", n, missedFilmsPerDay)
	}
	again, err := New(x.svc.d)
	if err != nil {
		t.Fatal(err)
	}
	x.svc.Close()
	x.svc = again
	t.Cleanup(again.Close)
	x.until("2026-12-12 04:00")
	if n, _ := count(); n != missedFilmsPerDay {
		t.Errorf("%d films on the first day after a restart, want %d", n, missedFilmsPerDay)
	}
	x.until("2026-12-13 23:00")
	if n, twice := count(); n != films || twice != 0 {
		t.Errorf("%d films searched for, %d of them twice, want all %d once", n, twice, films)
	}
}

// A search that nobody answers leaves the film its turn.
func TestAFilmKeepsItsTurnWhenNobodyAnswers(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	var answer error
	x.skipping(func() error { return answer })
	x.film(1, "Harbor Lights", "2026-10-25", "2026-12-08")
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 05:00")
	x.post("Harbor.Lights.2026.1080p.WEB.H264-QUAY")
	x.flood()
	answer = errors.New("no connection")
	x.until("2026-12-11 12:00")
	x.wantFilm(1, false, "nobody has answered")
	answer = core.ErrBudgetExhausted
	x.until("2026-12-11 18:00")
	x.wantFilm(1, false, "no search is left")
	answer = nil
	x.until("2026-12-12 02:00")
	x.wantFilm(1, true, "somebody answers again")
}

// Films are searched for also where episodes show by their date, and not where films do.
func TestFilmsAreSearchedForWhereOnlyTheyNeedACopy(t *testing.T) {
	for _, films := range []string{"playable", "digital", "immediate"} {
		t.Run(films, func(t *testing.T) {
			x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
			x.cfg.Availability.ShowMode, x.cfg.Availability.MovieMode = "digital", films
			x.skipping(nil)
			x.film(1, "Harbor Lights", "2026-10-25", "2026-12-08")
			x.series(1, "Copper Field", "2026-12-10")
			x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
			x.until("2026-12-11 05:00")
			x.post("Harbor.Lights.2026.1080p.WEB.H264-QUAY")
			x.flood()
			said := map[string]bool{}
			for x.now.Before(x.at("2026-12-11 12:00")) {
				x.until(x.now.Add(10 * time.Minute).Format("2006-01-02 15:04"))
				var message string
				if err := x.svc.db.QueryRow(`SELECT message FROM availability_feeds`).Scan(&message); err != nil {
					t.Fatal(err)
				}
				said[message] = true
			}
			if said[feedSearched] != (films == "playable") || said[feedGaveUp] == said[feedSearched] {
				t.Errorf("the feed's state said %v", said)
			}
			want := map[string]int{"playable": 1}[films]
			if len(x.searches) != want {
				t.Errorf("%d searches, want %d", len(x.searches), want)
			}
			if want == 1 {
				x.wantFilm(1, true, "a search has found its copy")
			}
		})
	}
}

// Films' searches are kept beside the seasons'. Following up seasons does nothing with them.
func TestAFilmsSearchIsNoFollowedSeason(t *testing.T) {
	x := newEpisodeServer(t, time.Now().UTC().Truncate(time.Second))
	x.searchOnly(nil)
	x.unfed = false
	x.film(1, "Harbor Lights", x.now.AddDate(0, 0, -40).Format(time.DateOnly), x.now.AddDate(0, 0, -3).Format(time.DateOnly))
	if err := x.svc.noteDueSearch(t.Context(), core.MovieKey(1), x.now.Add(-7*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for cursor, done := "", false; !done; {
		tx, err := x.svc.db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if cursor, done, err = followSearchedSeasons(t.Context(), tx, cursor); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	x.svc.seasonRevisitPass(t.Context())
	if len(x.searches) != 0 {
		t.Errorf("searched for %+v", x.searches)
	}
}

// An episode that is due after the films have begun doesn't wait for the next hour.
func TestFilmsLeaveSearchesOfTheHourForEpisodes(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 23, 0, 0, 0, time.UTC))
	x.limit = 10000
	x.skipping(nil)
	for id := int64(1); id <= 60; id++ {
		x.film(id, "Film "+seriesName(id), "2026-10-25", "2026-12-08")
	}
	x.series(500, "Copper Field", "2026-12-11")
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-12 00:00")
	x.flood()
	due := time.Time{}
	for x.now.Before(x.at("2026-12-12 09:00")) && due.IsZero() {
		x.until(x.now.Add(10 * time.Minute).Format("2006-01-02 15:04"))
		made, err := x.svc.dueSearchesMade(t.Context(), x.now)
		if err != nil {
			t.Fatal(err)
		}
		hour := 0
		for key, at := range made {
			if at.After(x.now.Add(-time.Hour)) {
				hour++
			}
			if key.Kind() == core.KindSeason {
				due = at
			}
		}
		if hour > 15 && due.IsZero() {
			t.Fatalf("at %s films have used %d searches of the hour, want at most 15", x.now.Format("15:04"), hour)
		}
	}
	if day := x.at("2026-12-12 05:00"); due.Before(day) || due.After(day.Add(10*time.Minute)) {
		t.Errorf("the episode was searched for at %s, want as soon as its day was over at 05:00", due.UTC().Format("15:04"))
	}
	if n := len(x.filmSearches()); n < 30 {
		t.Errorf("only %d films were searched for", n)
	}
}

// Nobody's log names an indexer: not when a feed's gap ends, and not when a feed or a
// search fails with an error that names it.
func TestTheLogDoesntNameAnIndexer(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	var out strings.Builder
	x.svc.log = slog.New(slog.NewTextHandler(&out, nil))
	// An error can name the indexer, its address and its key.
	named := fmt.Errorf(`indexer "Feed": no such user: %w`, &url.Error{Op: "Get", URL: "https://releases.example/api?apikey=K3Y", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}})
	var answer error
	searched := 0
	x.skipping(func() error { searched++; return answer })
	x.film(1, "Harbor Lights", "2026-10-25", "2026-12-08")
	x.series(1, "Copper Field", "2026-12-10")
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 05:00")
	x.flood()
	answer = named
	x.until("2026-12-11 10:00")
	x.down = named
	x.until("2026-12-11 12:00")
	log := out.String()
	for _, line := range []string{"gap in a release feed given up", "release feed sync failed", `kind="connection failed"`} {
		if !strings.Contains(log, line) {
			t.Errorf("the log lacks %q", line)
		}
	}
	if searched == 0 || strings.Contains(log, "Feed") || strings.Contains(log, "no such user") || strings.Contains(log, "releases.example") || strings.Contains(log, "K3Y") {
		t.Errorf("%d searches, log: %s", searched, log)
	}
}
