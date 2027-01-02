package releasepolicy

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func at(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{"2006-01-02 15:04", time.DateOnly} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	panic(s)
}

func TestEpisodeCopies(t *testing.T) {
	const (
		us, jp, kr = "en", "ja", "ko"
		marked     = "Show.S01E05.1080p.WEB.h264-QUAY"
		both       = "Show.S01E05.1080p.AMZN.WEB-DL.DDP5.1.H.264-QUAY"
		service    = "Show S01E05 1080p AMZN WEB DL DDP5 1 H 264"
		unmarked   = "Show S01E05 1080p WEB h264"
		pack       = "Show.S01.1080p.NF.WEB-DL.DDP5.1.H.264-ORRIN"
		barePack   = "Show S01 1080p WEB"
	)
	for _, c := range []struct {
		name, language, listed, shown, seasonEnd, posted, now, copy string
		others                                                      []string
		countries                                                   []string
		want                                                        CopyUse
	}{
		{name: "a US evening show, posted right after it", language: us, listed: "2026-12-10", posted: "2026-12-11 02:10", now: "2026-12-11 02:20", copy: marked, want: CopyPlays},
		{name: "the same hours before, unmarked", language: us, listed: "2026-12-10", posted: "2026-12-10 03:00", now: "2026-12-10 12:00", copy: unmarked, want: CopyDoubted},
		{name: "an unmarked copy waits for the end of the day in New York", language: us, listed: "2026-12-10", posted: "2026-12-11 02:10", now: "2026-12-11 04:50", copy: unmarked, want: CopyDoubted},
		{name: "and then counts", language: us, listed: "2026-12-10", posted: "2026-12-11 02:10", now: "2026-12-11 05:00", copy: unmarked, want: CopyPlays},
		{name: "one posted before the day doesn't", language: us, listed: "2026-12-10", posted: "2026-12-08 02:10", now: "2026-12-12 05:00", copy: unmarked, want: CopyDoubted},
		{name: "until a week after", language: us, listed: "2026-12-10", posted: "2026-12-08 02:10", now: "2026-12-18 05:00", copy: unmarked, want: CopyBehind},
		{name: "two days before the broadcast at a service", language: us, listed: "2026-12-13", posted: "2026-12-11 08:01", now: "2026-12-11 08:05", copy: marked, want: CopyPlays},
		{name: "a copy that names only its service", language: us, listed: "2026-12-13", posted: "2026-12-11 08:01", now: "2026-12-11 08:05", copy: service, want: CopyPlays},
		{name: "a whole season four weeks ahead", language: us, listed: "2026-12-31", posted: "2026-12-04 08:01", now: "2026-12-04 09:00", copy: marked, want: CopyPlays},
		{name: "one group alone long before", language: us, listed: "2026-12-31", posted: "2026-11-04 08:01", now: "2026-11-04 09:00", copy: marked, want: CopyDoubted},
		{name: "and still in the minute before its day", language: us, listed: "2026-12-31", posted: "2026-11-04 08:01", now: "2026-12-31 04:59", copy: marked, want: CopyDoubted},
		{name: "once the day has begun it counts", language: us, listed: "2026-12-31", posted: "2026-11-04 08:01", now: "2026-12-31 05:00", copy: marked, want: CopyPlays},
		{name: "an unmarked one doesn't", language: us, listed: "2026-12-31", posted: "2026-11-04 08:01", now: "2026-12-31 05:00", copy: unmarked, want: CopyDoubted},
		{name: "two groups long before", language: us, listed: "2026-12-31", posted: "2026-11-04 08:01", now: "2026-11-04 09:00", copy: marked, others: []string{"Show.S01E05.720p.WEB.h264-ORRIN"}, want: CopyDoubted},
		{name: "group and service forty days ahead", language: us, listed: "2026-12-31", posted: "2026-11-21 08:01", now: "2026-11-21 09:00", copy: both, want: CopyDoubted},
		{name: "which counts on its day", language: us, listed: "2026-12-31", posted: "2026-11-21 08:01", now: "2026-12-31 05:00", copy: both, want: CopyPlays},
		{name: "nor does the series' year give it longer", language: us, listed: "2026-12-31", posted: "2026-11-21 08:01", now: "2026-11-21 09:00", copy: "Show.2026.S01E05.1080p.AMZN.WEB-DL.H.264-QUAY", want: CopyDoubted},
		{name: "group and service twenty days ahead", language: us, listed: "2026-12-31", posted: "2026-12-11 08:01", now: "2026-12-11 09:00", copy: both, want: CopyPlays},
		{name: "a copy of an old series of that name", language: us, listed: "2027-01-10", posted: "2023-11-04", now: "2026-12-04", copy: "Show.S01E05.1080p.AMZN.WEB-DL.H.264-QUAY", others: []string{"Show.S01E05.720p.WEB.h264-ORRIN"}, want: CopyDoubted},
		{name: "nor when the doubt is over", language: us, listed: "2027-01-10", posted: "2023-11-04", now: "2027-01-20", copy: marked, want: CopyDoubted},
		{name: "an old copy that names this series' year", language: us, listed: "2027-01-10", posted: "2025-11-04", now: "2027-01-20", copy: "Show.2026.S01E05.1080p.WEB.h264-QUAY", want: CopyBehind},
		{name: "an advert is no second group", language: us, listed: "2026-12-31", posted: "2026-11-04 08:01", now: "2026-11-04 09:00", copy: marked, others: []string{"Show.S01E05.720p.WEB.h264-NOGRP"}, want: CopyDoubted},
		{name: "marked without a time, before the day", language: us, listed: "2026-12-10", now: "2026-12-10 04:50", copy: marked, want: CopyDoubted},
		{name: "marked without a time, on the day", language: us, listed: "2026-12-10", now: "2026-12-10 05:00", copy: marked, want: CopyPlays},
		{name: "unmarked without a time, on the day", language: us, listed: "2026-12-10", now: "2026-12-10 23:00", copy: unmarked, want: CopyDoubted},
		{name: "unmarked without a time, after it", language: us, listed: "2026-12-10", now: "2026-12-11 05:00", copy: unmarked, want: CopyPlays},
		{name: "a late-night anime half an hour after airing", language: jp, listed: "2026-12-10", posted: "2026-12-10 16:00", now: "2026-12-10 16:01", copy: "[TideSubs] Show - 05 (1080p) [ABCD1234].mkv", want: CopyPlays},
		{name: "the day begins earlier in Japan", language: jp, listed: "2026-12-10", posted: "2026-12-09 16:00", now: "2026-12-10 15:00", copy: unmarked, want: CopyPlays},
		{name: "a Korean series with an English group", language: kr, listed: "2026-12-10", posted: "2026-12-10 14:00", now: "2026-12-10 14:01", copy: "Show.S01E05.1080p.WEB.h264-RIVET", want: CopyPlays},
		{name: "two countries: the day ends in the last", language: us, countries: []string{"United Kingdom", "United States of America"}, listed: "2026-12-10", posted: "2026-12-10 22:00", now: "2026-12-11 01:00", copy: unmarked, want: CopyDoubted},
		{name: "two countries: and begins in the first", language: us, countries: []string{"United States of America", "United Kingdom"}, listed: "2026-12-10", now: "2026-12-10 00:10", copy: marked, want: CopyPlays},
		{name: "a listed hour", language: us, listed: "2026-12-10 20:00", posted: "2026-12-10 20:40", now: "2026-12-10 20:41", copy: unmarked, want: CopyPlays},
		{name: "a whole season on one day", language: us, listed: "2026-12-10", seasonEnd: "2026-12-10", posted: "2026-12-10 08:05", now: "2026-12-10 08:10", copy: pack, want: CopyPlays},
		{name: "the same without a name", language: us, listed: "2026-12-10", seasonEnd: "2026-12-10", posted: "2026-12-10 08:05", now: "2026-12-10 08:10", copy: barePack, want: CopyDoubted},
		{name: "a pack while the season runs", language: us, listed: "2026-12-10", seasonEnd: "2026-12-24", posted: "2026-12-10 08:05", now: "2026-12-10 09:00", copy: pack, want: CopyDoubted},
		{name: "a pack after its day", language: us, listed: "2026-12-10", seasonEnd: "2026-12-24", posted: "2026-12-11 08:05", now: "2026-12-11 09:00", copy: barePack, want: CopyPlays},
		{name: "a pack from before the episode", language: us, listed: "2026-12-10", seasonEnd: "2026-12-10", posted: "2026-12-08", now: "2026-12-11 09:00", copy: pack, want: CopyDoubted},
		{name: "the doubt ends for packs too", language: us, listed: "2026-06-10", seasonEnd: "2026-06-10", posted: "2026-03-08", now: "2026-06-19", copy: pack, want: CopyBehind},
		{name: "no date, marked", language: us, posted: "2026-12-08", now: "2026-12-08 01:00", copy: marked, want: CopyPlays},
		{name: "no date, unmarked", language: us, posted: "2026-12-08", now: "2026-12-14", copy: unmarked, want: CopyDoubted},
		{name: "no date, unmarked, a week later", language: us, posted: "2026-12-08", now: "2026-12-15", copy: unmarked, want: CopyBehind},
		{name: "an episode already shown keeps its marked copies", language: us, listed: "2026-12-31", shown: "2026-11-04 10:00", posted: "2026-11-01", now: "2026-11-05", copy: marked, want: CopyPlays},
	} {
		t.Run(c.name, func(t *testing.T) {
			ep := &core.Title{Type: core.TypeEpisode, ShowYear: 2026, Season: 1, Episode: 5, Language: c.language, Released: at(c.listed), EpisodeAirDate: at(c.listed)}
			if c.shown != "" {
				ep.Released = at(c.shown)
			}
			copies := []FilmCopy{{Release: core.Release{Name: c.copy, Info: releaseparse.Parse(c.copy), Size: 1}, Posted: at(c.posted)}}
			for i, other := range c.others {
				copies = append(copies, FilmCopy{Release: core.Release{Name: other, Info: releaseparse.Parse(other), Size: int64(i + 2)}, Posted: at(c.posted)})
			}
			got := DefaultEpisodeRule.Judge(ep, EpisodeFacts{Countries: c.countries, SeasonEnd: at(c.seasonEnd)}, copies, at(c.now))
			if got.Copies[0].Use != c.want {
				t.Fatalf("got %+v, want %s", got.Copies[0], c.want)
			}
			if got.Copies[0].Use == CopyDoubted {
				facts := EpisodeFacts{Countries: c.countries, SeasonEnd: at(c.seasonEnd)}
				if next := DefaultEpisodeRule.Recheck(ep, facts, at(c.posted), at(c.now)); !next.After(at(c.now)) || next.Sub(at(c.now)) > 24*time.Hour {
					t.Fatalf("judged again at %s", next)
				}
			}
		})
	}
	known := &core.Title{Type: core.TypeEpisode, Released: at("2026-12-31"), Language: "en", ShowIDs: core.IDs{TVDB: 7}}
	named := core.Release{Name: "Show.S01E05.1080p.AMZN.WEB-DL.H.264-QUAY", Info: releaseparse.Parse("Show.S01E05.1080p.AMZN.WEB-DL.H.264-QUAY"), TitleIDs: core.IDs{TVDB: 7}}
	if got := DefaultEpisodeRule.Judge(known, EpisodeFacts{}, []FilmCopy{{Release: named, Posted: at("2026-11-21")}}, at("2026-11-22")); got.Show {
		t.Fatalf("a copy with the series' ID counts forty days ahead: %+v", got)
	}
	own := core.Release{Protocol: "direct", GUID: "local-file:1", Size: 1, Name: "Show S01E05"}
	ep := &core.Title{Type: core.TypeEpisode, Released: at("2027-02-01")}
	if got := DefaultEpisodeRule.Judge(ep, EpisodeFacts{}, []FilmCopy{{Release: own}}, at("2026-12-01")); !got.Show {
		t.Fatal("the owner's own file doesn't count before the date")
	}
}

// TMDB's lists name a country by its code, and only the details of a series by its name.
func TestACountrysCodeHasTheClockOfItsName(t *testing.T) {
	for name := range countryClocks {
		if name == "United States" { // an old name of the same
			continue
		}
		found := 0
		for _, known := range countryCodes {
			if known == name {
				found++
			}
		}
		if found != 1 {
			t.Errorf("%s has %d codes", name, found)
		}
	}
	ep := &core.Title{Type: core.TypeEpisode, Released: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), Language: "fr"}
	for code, name := range countryCodes {
		if _, ok := countryClocks[name]; !ok {
			t.Errorf("%s has no clock", name)
		}
		if a, b := EpisodeDayFor(ep, EpisodeFacts{Countries: []string{code}}), EpisodeDayFor(ep, EpisodeFacts{Countries: []string{name}}); a != b {
			t.Errorf("%s: the day is %v by its code and %v by its name", name, a, b)
		}
	}
	day := EpisodeDayFor(ep, EpisodeFacts{Countries: []string{"US", "JP"}})
	if want := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC); !day.Start.Equal(want) {
		t.Errorf("made in Japan and the US, the day begins %s, want %s", day.Start, want)
	}
	if want := time.Date(2026, 12, 12, 5, 0, 0, 0, time.UTC); !day.End.Equal(want) {
		t.Errorf("made in Japan and the US, the day ends %s, want %s", day.End, want)
	}
}

// With no lead at all nothing shows an episode before its day, whoever made it and
// however many say so. From its day on everything is as with one.
func TestWithoutALeadNothingCountsBeforeTheDay(t *testing.T) {
	rule := DefaultEpisodeRule
	rule.Lead = 0
	ep := &core.Title{Type: core.TypeEpisode, ShowYear: 2026, Season: 1, Episode: 5, Language: "en", Released: at("2026-12-31"), EpisodeAirDate: at("2026-12-31")}
	var copies []FilmCopy
	for i, name := range []string{"Show.S01E05.1080p.WEB.h264-QUAY", "Show.S01E05.1080p.AMZN.WEB-DL.DDP5.1.H.264-ORRIN", "Show S01E05 1080p WEB h264", "Show.S01.1080p.NF.WEB-DL.DDP5.1.H.264-ORRIN"} {
		copies = append(copies, FilmCopy{Release: core.Release{Name: name, Info: releaseparse.Parse(name), Size: int64(i + 1)}, Posted: at("2026-12-30 08:00")})
	}
	facts := EpisodeFacts{SeasonEnd: at("2026-12-31")}
	if got := rule.Judge(ep, facts, copies, at("2026-12-31 04:59")); got.Show {
		t.Errorf("shown before its day: %+v", got)
	}
	if got := rule.Judge(ep, facts, copies, at("2026-12-31 05:00")); !got.Show || !got.Copies[0].Use.Shows() || !got.Copies[1].Use.Shows() || got.Copies[2].Use.Shows() || got.Copies[3].Use.Shows() {
		t.Errorf("on its day: %+v", got)
	}
	if got := DefaultEpisodeRule.Judge(ep, facts, copies, at("2026-12-31 04:59")); !got.Show {
		t.Error("with a lead it isn't shown the day before")
	}
}
