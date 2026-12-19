package catalog

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestReleaseCrosswalkIdenticalCoordinatesWithoutPairedMetadata(t *testing.T) {
	shown := []core.EpisodeDetail{
		{Season: 1, Episode: 1, Title: "Episode 1", AirDate: "2026-07-08"},
		{Season: 1, Episode: 2, Title: "Episode 2", AirDate: "2026-07-08"},
	}
	scene := []core.EpisodeDetail{
		{Season: 1, Episode: 1, Title: "Серия 1", AirDate: "2026-07-07"},
		{Season: 1, Episode: 2, Title: "Серия 2"},
	}
	walk := buildReleaseCrosswalk(shown, scene, true)
	if !walk.Different || len(walk.Episodes) != len(shown) {
		t.Fatalf("expected unpaired numbering, got %+v", walk)
	}
	for _, row := range walk.Episodes {
		if row.Scene != (core.EpisodeNumber{}) {
			t.Errorf("episode %v paired with %v", row.Number, row.Scene)
		}
		assertUnknownCrosswalk(t, walk, row.Number)
	}

	scene[1].Title = shown[0].Title
	walk = buildReleaseCrosswalk(shown, scene, true)
	assertUnknownCrosswalk(t, walk, numberOf(shown[0]))
	shown[0].IDs.TVDB, scene[1].IDs.TVDB = 100, 100
	walk = buildReleaseCrosswalk(shown, scene, true)
	if !walk.Different || walk.Episodes[0].Scene != numberOf(scene[1]) {
		t.Fatalf("shared episode identity should prove the remap, got %+v", walk)
	}
}

func assertUnknownCrosswalk(t *testing.T, walk releaseCrosswalk, number core.EpisodeNumber) {
	t.Helper()
	n := walk.numbering(core.SearchRequest{Season: number.Season, Episode: number.Episode})
	if !n.Explicit || !n.PackTargetsKnown || n.Crosswalk == nil ||
		len(n.Aliases)+len(n.PackTargets)+len(n.Crosswalk.Safe)+len(n.Crosswalk.Possible) != 0 {
		t.Fatalf("numbering for %v is not explicitly unknown: %+v", number, n)
	}
}

func TestReleaseCrosswalkRenumberedEpisode(t *testing.T) {
	scene := []core.EpisodeDetail{
		{Season: 1, Episode: 1, Title: "The Lost Reef", AirDate: "2011-01-01"},
		{Season: 1, Episode: 2, Title: "The Sea Dragons", AirDate: "2011-01-01"},
	}
	shown := []core.EpisodeDetail{
		{Season: 1, Episode: 2, Title: "The Lost Reef", AirDate: "2011-01-01"},
		{Season: 2, Episode: 1, Title: "The Sea Dragons", AirDate: "2011-01-01"},
		{Season: 2, Episode: 2, Title: "The Hidden Lagoon", AirDate: "2011-01-02"},
	}
	walk := buildReleaseCrosswalk(shown, scene, true)
	n := walk.numbering(core.SearchRequest{Season: 2, Episode: 1})
	wantScene := core.EpisodeNumber{Season: 1, Episode: 2}
	wantDisplay := core.EpisodeNumber{Season: 2, Episode: 1}
	if !slices.Equal(n.Aliases, []core.EpisodeNumber{wantScene}) || n.Crosswalk == nil {
		t.Fatalf("numbering = %+v", n)
	}
	if !slices.Equal(n.Crosswalk.Safe, []core.EpisodeNumber{wantDisplay}) {
		t.Fatalf("safe numbers = %v", n.Crosswalk.Safe)
	}
	if !slices.Equal(n.Crosswalk.Possible, []core.EpisodeNumber{wantScene, wantDisplay}) {
		t.Fatalf("possible numbers = %v", n.Crosswalk.Possible)
	}
	if n.Crosswalk.AirDate != "" || n.Crosswalk.Title != "The Sea Dragons" {
		t.Fatalf("episode evidence = %+v", n.Crosswalk)
	}
	if !slices.Equal(n.PackTargets, []core.EpisodeNumber{wantDisplay}) {
		t.Fatalf("safe pack targets = %v", n.PackTargets)
	}
}

func TestReleaseCrosswalkUsesTVDBIdentityAcrossOrders(t *testing.T) {
	shown := []core.EpisodeDetail{{Season: 1, Episode: 42, IDs: core.IDs{TVDB: 100}}}
	scene := []core.EpisodeDetail{{Season: 3, Episode: 8, IDs: core.IDs{TVDB: 100}}}
	numbering := buildReleaseCrosswalk(shown, scene, false).numbering(core.SearchRequest{Season: 1, Episode: 42})
	if !slices.Equal(numbering.Aliases, []core.EpisodeNumber{{Season: 3, Episode: 8}}) {
		t.Fatalf("aliases = %v", numbering.Aliases)
	}
}

// Both providers list one season of twelve episodes. The display titles are
// placeholders, the scene titles are in the original language, and only the
// premiere carries a scene date (a day off the display date).
func TestReleaseCrosswalkSameNumbersWithoutSharedEvidence(t *testing.T) {
	var shown, scene []core.EpisodeDetail
	for ep := 1; ep <= 12; ep++ {
		shown = append(shown, core.EpisodeDetail{Season: 1, Episode: ep, Title: "Episode " + strconv.Itoa(ep), AirDate: "2026-07-08"})
		scene = append(scene, core.EpisodeDetail{Season: 1, Episode: ep, Title: "Серия " + strconv.Itoa(ep)})
	}
	scene[0].AirDate = "2026-07-07"
	walk := buildReleaseCrosswalk(shown, scene, true)
	if !walk.Different {
		t.Fatalf("unpaired numbering reported as equal: %+v", walk.Episodes)
	}
	assertUnknownCrosswalk(t, walk, core.EpisodeNumber{Season: 1, Episode: 11})
	shown[10].IDs.TVDB, scene[10].IDs.TVDB = 111, 111
	walk = buildReleaseCrosswalk(shown, scene, true)
	if n := walk.numbering(core.SearchRequest{Season: 1, Episode: 11}); n.Crosswalk != nil || walk.Episodes[10].Scene != numberOf(scene[10]) {
		t.Fatalf("proven equal numbering = %+v, pair = %+v", n, walk.Episodes[10])
	}
}

func TestReleaseCrosswalkShiftedDatesInSameSeason(t *testing.T) {
	for _, tc := range []struct {
		name       string
		first      int
		movedTitle string
		moved      bool
	}{
		{name: "eleven equal numbers do not prove a date-only move", first: 1},
		{name: "one equal number does not prove a date-only move", first: 14},
		{name: "matching title confirms move", first: 1, movedTitle: "Finale", moved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shownDates := []string{"2024-02-12", "2024-02-16", "2024-02-19"}
			sceneDates := []string{"2024-02-19", "2024-02-23", "2024-02-26"}
			var shown, scene []core.EpisodeDetail
			for ep := tc.first; ep <= 17; ep++ {
				display := core.EpisodeDetail{Season: 1, Episode: ep}
				aired := display
				switch {
				case ep <= 3:
					display.AirDate, aired.AirDate = "2024-01-02", "2024-01-02"
				case ep <= 14:
					date := time.Date(2024, time.January, ep, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
					display.AirDate, aired.AirDate = date, date
				default:
					display.AirDate, aired.AirDate = shownDates[ep-15], sceneDates[ep-15]
				}
				shown, scene = append(shown, display), append(scene, aired)
			}
			shown[17-tc.first].Title, scene[15-tc.first].Title = tc.movedTitle, tc.movedTitle

			walk := buildReleaseCrosswalk(shown, scene, true)
			if !walk.Different {
				t.Fatalf("unpaired numbering reported as equal: %+v", walk.Episodes)
			}
			if tc.moved {
				n := walk.numbering(core.SearchRequest{Season: 1, Episode: 17})
				if !slices.Equal(n.Aliases, []core.EpisodeNumber{{Season: 1, Episode: 15}}) {
					t.Fatalf("aliases = %v, want S01E15", n.Aliases)
				}
				moved := core.EpisodeNumber{Season: 1, Episode: 15}
				if n.Crosswalk == nil || !slices.Contains(n.Crosswalk.Possible, moved) || slices.Contains(n.Crosswalk.Safe, moved) || slices.Contains(n.PackTargets, moved) {
					t.Fatalf("proven alias must require release evidence: %+v", n)
				}
				return
			}
			for _, row := range walk.Episodes {
				if row.Scene != (core.EpisodeNumber{}) {
					t.Errorf("episode %v paired with %v", row.Number, row.Scene)
				}
				assertUnknownCrosswalk(t, walk, row.Number)
			}
		})
	}
}

// A season with the same numbers on both sides is not the same layout once a
// title match shows an episode at another coordinate.
func TestReleaseCrosswalkSameNumbersKeepsMovedSeasonUnmatched(t *testing.T) {
	shown := []core.EpisodeDetail{
		{Season: 1, Episode: 1, Title: "The Lost Reef", IDs: core.IDs{TVDB: 101}},
		{Season: 1, Episode: 2, Title: "Episode 2"},
		{Season: 1, Episode: 3, Title: "The Sea Dragons", IDs: core.IDs{TVDB: 103}},
	}
	scene := []core.EpisodeDetail{
		{Season: 1, Episode: 1, Title: "The Sea Dragons", IDs: core.IDs{TVDB: 103}},
		{Season: 1, Episode: 2, Title: "Серия 2"},
		{Season: 1, Episode: 3, Title: "The Lost Reef", IDs: core.IDs{TVDB: 101}},
	}
	walk := buildReleaseCrosswalk(shown, scene, false)
	if !walk.Different || walk.Episodes[0].Scene != numberOf(scene[2]) || walk.Episodes[2].Scene != numberOf(scene[0]) {
		t.Fatalf("fixture did not establish the swap: %+v", walk.Episodes)
	}
	req := core.SearchRequest{Type: core.TypeEpisode, Season: 1, Episode: 2}
	n := walk.numbering(req)
	if n.Crosswalk == nil || len(n.Crosswalk.Safe) != 0 {
		t.Fatalf("numbering = %+v, crosswalk = %+v", n, n.Crosswalk)
	}
	req.EpisodeCrosswalk = n.Crosswalk
	if releaseparse.EpisodeMatchesRequest(releaseparse.Parse("Octonauts.S01E02.1080p.WEB-DL"), req) {
		t.Fatal("bare S01E02 admitted in a proven moved layout")
	}
}

// Neither a missing season nor identical coordinates without evidence
// establish an identity.
func TestReleaseCrosswalkSameNumbersPerSeason(t *testing.T) {
	shown := []core.EpisodeDetail{
		{Season: 1, Episode: 1, Title: "Episode 1"},
		{Season: 1, Episode: 2, Title: "Episode 2"},
		{Season: 2, Episode: 1, Title: "Episode 1"},
	}
	scene := []core.EpisodeDetail{
		{Season: 1, Episode: 1, Title: "Серия 1"},
		{Season: 1, Episode: 2, Title: "Серия 2"},
	}
	walk := buildReleaseCrosswalk(shown, scene, false)
	assertUnknownCrosswalk(t, walk, core.EpisodeNumber{Season: 1, Episode: 2})
	if n := walk.numbering(core.SearchRequest{Season: 2, Episode: 1}); n.Crosswalk == nil {
		t.Fatalf("season two numbering = %+v", n)
	}
	assertUnknownCrosswalk(t, walk, core.EpisodeNumber{Season: 2, Episode: 1})
	shown[1].IDs.TVDB, scene[1].IDs.TVDB = 202, 202
	walk = buildReleaseCrosswalk(shown, scene, false)
	if n := walk.numbering(core.SearchRequest{Season: 1, Episode: 2}); n.Crosswalk != nil || walk.Episodes[1].Scene != numberOf(scene[1]) {
		t.Fatalf("proven equal numbering = %+v, pair = %+v", n, walk.Episodes[1])
	}
}
