package catalog_test

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// A new episode stayed away for good when its copies call the series by a shorter
// name, by another title or with a country behind it, or came before the listed day.
func TestReleaseMatchesFindsAnEpisodeUnderAnotherNameAndBeforeItsDay(t *testing.T) {
	ctx, now := t.Context(), time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cat, err := catalog.New(store.OpenTest(t), nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	day := now.Truncate(24 * time.Hour)
	series := func(id int64, title, country string, released time.Time, alternative ...string) core.RatingKey {
		show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: title, Year: 2010, Countries: []string{country}, AlternativeTitles: alternative,
			IDs: core.IDs{TMDB: id}, Released: now.AddDate(-16, 0, 0)}
		episode := core.Title{Key: core.EpisodeKey(id, 3, 2), Type: core.TypeEpisode, Title: "Episode", ShowKey: show.Key, ShowTitle: title, Season: 3, Episode: 2, Released: released}
		for _, row := range []core.Title{show, episode} {
			if err := cat.UpsertTitle(ctx, row, true); err != nil {
				t.Fatal(err)
			}
		}
		return episode.Key
	}
	daily := series(1, "Late Harbour Live with Sam Pell", "United States of America", day.Add(-24*time.Hour))
	raw := series(2, "Slam", "United States of America", day.Add(-24*time.Hour), "Harbour Monday Night Slam")
	parade := series(3, "Spoon Parade", "Belgium", day)
	early := series(4, "Copper Field", "United States of America", day.AddDate(0, 0, 9))
	series(5, "Quarter Hour News London", "United Kingdom", day)
	series(6, "Quarter Hour News Leeds", "United Kingdom", day)
	names := map[string]core.RatingKey{
		"Sam.Pell.2026.12.14.Some.Guest.1080p.WEB.h264-QUAY":          daily,
		"Late.Harbour.Live.2026.12.14.Some.Guest.1080p.WEB.h264-QUAY": daily,
		"Sam.Pell.2026.11.14.Some.Guest.1080p.WEB.h264-QUAY":          0, // no episode on that day
		"Harbour.Monday.Night.Slam.2026.12.14.1080p.WEB.h264-QUAY":    raw,
		"Harbour.Monday.Night.Slam.S03E02.1080p.WEB.h264-QUAY":        raw,
		"Harbour.Tuesday.Night.Slam.S03E02.1080p.WEB.h264-QUAY":       0,
		"Spoon.Parade.BE.S03E02.1080p.WEB.h264-QUAY":                  parade,
		"Spoon.Parade.NL.S03E02.1080p.WEB.h264-QUAY":                  0,
		"Copper.Field.S03E02.1080p.WEB.h264-QUAY":                     early,
		"Quarter.Hour.News.2026.12.15.720p.WEB.h264-QUAY":             0, // two series fit
	}
	var releases []core.Release
	for name := range names {
		releases = append(releases, core.Release{ID: name, Name: name, Info: releaseparse.Parse(name)})
	}
	matches, err := cat.ReleaseMatches(ctx, releases)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range releases {
		var got core.RatingKey
		if len(matches[i]) == 1 {
			got = matches[i][0].Key
		}
		if want := names[r.Name]; got != want || len(matches[i]) > 1 {
			t.Errorf("%s belongs to %v, want %v", r.Name, got, want)
		}
	}
}

// The first episode is out before the listed day, so the series and the season are, too.
func TestAFirstEpisodeOutEarlyBringsItsSeries(t *testing.T) {
	ctx, now := t.Context(), time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cat, err := catalog.New(store.OpenTest(t), nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	listed := now.AddDate(0, 0, 3)
	rows := []core.Title{
		{Key: core.ShowKey(1), Type: core.TypeShow, Title: "New Harbour", Year: 2026, IDs: core.IDs{TMDB: 1}, Released: listed},
		{Key: core.SeasonKey(1, 1), Type: core.TypeSeason, ShowKey: core.ShowKey(1), Season: 1, Title: "Season 1", Released: listed},
		{Key: core.EpisodeKey(1, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(1), Season: 1, Episode: 1, Title: "One", Released: listed},
	}
	for range 2 { // the second time as a refresh brings the listed dates again
		for _, row := range rows {
			if err := cat.UpsertTitle(ctx, row, true); err != nil {
				t.Fatal(err)
			}
		}
		if err := cat.RecordPlayableEpisode(ctx, rows[2].Key, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range rows {
		if err := cat.UpsertTitle(ctx, row, true); err != nil {
			t.Fatal(err)
		}
		got, err := cat.CachedTitle(ctx, row.Key)
		if err != nil || !got.IsReleased(now) {
			t.Errorf("%s isn't out: %v, %v", row.Title, got, err)
		}
	}
}

// A show after midnight is listed a day later than its copies say, so the date of one
// copy is that of the episode before. The guest in its name says whose it is.
func TestADailyShowAfterMidnightGoesByItsGuest(t *testing.T) {
	ctx, now := t.Context(), time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cat, err := catalog.New(store.OpenTest(t), nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	show := core.Title{Key: core.ShowKey(1), Type: core.TypeShow, Title: "After Hours with Ann Reed", Year: 2014, IDs: core.IDs{TMDB: 1}, Released: now.AddDate(-12, 0, 0)}
	year := core.Title{Key: core.ShowKey(2), Type: core.TypeShow, Title: "Good Harbour", Year: 2024, IDs: core.IDs{TMDB: 2}, Released: now.AddDate(-2, 0, 0)}
	rows := []core.Title{show, year,
		{Key: core.EpisodeKey(2, 2, 9), Type: core.TypeEpisode, ShowKey: year.Key, Season: 2, Episode: 9, Title: "Nine", Released: now.AddDate(0, 0, -1)},
		{Key: core.EpisodeKey(2, 1, 9), Type: core.TypeEpisode, ShowKey: year.Key, Season: 1, Episode: 9, Title: "Nine", Released: now.AddDate(-2, 0, -1)}}
	for i, title := range []string{"Zoe Quay, Ben Hale", "Tom Orrin, Eva Lind", "Episode 42", "Kim Stone"} {
		rows = append(rows, core.Title{Key: core.EpisodeKey(1, 14, 40+i), Type: core.TypeEpisode, ShowKey: show.Key, Season: 14, Episode: 40 + i, Title: title,
			Released: time.Date(2026, 12, 15+i, 0, 0, 0, 0, time.UTC)})
	}
	for _, row := range rows {
		if err := cat.UpsertTitle(ctx, row, true); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]core.RatingKey{
		"Ann.Reed.2026.12.14.Zoe.Quay.1080p.WEB.h264-QUAY":      core.EpisodeKey(1, 14, 40),
		"Ann.Reed.2026.12.15.Tom.Orrin.1080p.WEB.h264-QUAY":     core.EpisodeKey(1, 14, 41), // the date is that of episode 40
		"Ann.Reed.2026.12.17.Kim.Stone.1080p.WEB.h264-QUAY":     core.EpisodeKey(1, 14, 43), // and here that of 42
		"Ann.Reed.2026.12.17.1080p.WEB.h264-QUAY":               core.EpisodeKey(1, 14, 42),
		"Ann.Reed.2026.12.17.Somebody.Else.1080p.WEB.h264-QUAY": core.EpisodeKey(1, 14, 42),
		"Good.Harbour.2026.S02E09.1080p.WEB.h264-QUAY":          core.EpisodeKey(2, 2, 9),
		"Good.Harbour.2026.S01E09.1080p.WEB.h264-QUAY":          0, // that season was in 2024
	} {
		matches, err := cat.ReleaseMatches(ctx, []core.Release{{ID: name, Name: name, Info: releaseparse.Parse(name)}})
		if err != nil {
			t.Fatal(err)
		}
		var got core.RatingKey
		if len(matches[0]) == 1 {
			got = matches[0][0].Key
		}
		if got != want || len(matches[0]) > 1 {
			t.Errorf("%s belongs to %v, want %v", name, got, want)
		}
	}
	titles := cat.BroadcastTitles(ctx, core.SearchRequest{ArrTitleKey: show.Key, Released: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)})
	for episode, want := range map[int]bool{40: false, 41: true} {
		rel := core.Release{Name: "Ann.Reed.2026.12.15.Tom.Orrin.1080p.WEB.h264-QUAY"}
		req := core.SearchRequest{Type: core.TypeEpisode, Season: 14, Episode: episode, EpisodeTitle: titles[core.EpisodeNumber{Season: 14, Episode: episode}],
			Released: time.Date(2026, 12, 15+episode-40, 0, 0, 0, 0, time.UTC), BroadcastTitles: titles}
		if _, reason := releaseparse.BroadcastMatch(rel, req); (reason == "") != want {
			t.Errorf("episode %d plays the copy of 41: %q", episode, reason)
		}
	}
}

// What the other titles of the library answer for a name is remembered: a feed brings the
// same names with every poll. A new title is an answer at once all the same.
func TestTheOtherTitlesAreAskedOnceForAName(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	put := func(id int64, title string, others ...string) {
		t.Helper()
		show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: title, Year: 2026, IDs: core.IDs{TMDB: id}, Released: now.AddDate(0, 0, -9), AlternativeTitles: others}
		episode := core.Title{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: 1, Title: "One", Released: show.Released}
		for _, row := range []core.Title{show, episode} {
			if err := cat.UpsertTitle(t.Context(), row, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	put(1, "Harbour Lights", "Hafenlichter")
	name := "Kupferfeld.S01E01.1080p.WEB.h264-QUAY"
	ask := func(why string, want core.RatingKey, searched int) {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		stats.TrackAllStatements()
		matches, err := cat.ReleaseMatches(ctx, []core.Release{{ID: name, Name: name, Info: releaseparse.Parse(name)}})
		if err != nil {
			t.Fatal(err)
		}
		var got core.RatingKey
		if len(matches[0]) == 1 {
			got = matches[0][0].Key
		}
		if got != want {
			t.Errorf("%s: it belongs to %v, want %v", why, got, want)
		}
		n := 0
		for _, statement := range stats.Statements() {
			if strings.Contains(statement.SQL, "catalog_alt_titles_fts MATCH") || strings.Contains(statement.SQL, "a.title ILIKE") {
				n += int(statement.Count)
			}
		}
		if store.DialectOf(db) == store.SQLite && n != searched {
			t.Errorf("%s: searched the other titles %d times, want %d", why, n, searched)
		}
	}
	ask("the first time", 0, 1)
	ask("the next poll", 0, 0)
	put(2, "Night Kiln", "Nachtofen")
	ask("after a title that has nothing to do with it", 0, 0)
	put(3, "Copper Field", "Kupferfeld")
	ask("after its own series came", core.EpisodeKey(3, 1, 1), 1)
	ask("the poll after that", core.EpisodeKey(3, 1, 1), 0)
	now = now.Add(2 * time.Hour)
	ask("two hours later", core.EpisodeKey(3, 1, 1), 1)
}
