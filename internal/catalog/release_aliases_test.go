package catalog_test

import (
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
