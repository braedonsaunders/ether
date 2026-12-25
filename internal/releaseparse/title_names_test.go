package releaseparse

import (
	"slices"
	"strings"
	"testing"
)

// What may be of a title is told by whether its words stand in the name. The titles are
// invented; the shapes are those that releases have.
func TestTitleNames(t *testing.T) {
	for _, tc := range []struct {
		title string
		may   []string // by a name with one of the title's names in it
		not   []string
	}{
		{"Glass Harbour", []string{
			"Glass.Harbour.2011.1080p.BluRay.x264-GRP", "Glass.Harbour.1975.DVDRip", "Glass_Harbour", "GLASS HARBOUR (2011) [1080p].mkv", "GlassHarbour.1080p", "The.Glass.Harbour.2011",
			"Glass.Harbour.Two.2011.1080p", "Glass.Harbour.Trilogy.1999-2003.1080p", "Glass.Harbour.1-3.1985-1990.1080p", "Glass.Harbour.S01E02.1080p",
			"Glass Harbour (01-12) [1080p]", "Glass.Harbour.01-24.1080p", "[Group] Glass Harbour - 01~26 [1080p]", "Glass.Harbour.24.Episodes.1080p",
			"Glass.Harbour.Staffel.1-5.German.1080p", "Glass.Harbour.Saisons.1-5.FRENCH.1080p", "Glass.Harbour.Temporadas.1-5.1080p", "Glass.Harbour.Stagioni.1-5.1080p",
			"Glass.Harbour.Integrale.1080p", "Glass.Harbour.Komplett.1080p", "Glass.Harbour.Complete.1080p", "Glass.Harbour.All.Seasons.1080p",
			"Glass Harbour - 1071 - A Day Out [1080p]", "Glass Harbour 01 [1080p]", "GlassHarbour01.mkv", "[Group] Glass Harbour 1071v2 [1080p]", "[Group] Glass Harbour 001-100 [1080p]", "[Group] Glass Harbour - 01-28 (Batch) [1080p]",
			"Tin.Rider.and.Glass.Harbour.Double.Feature.1080p", "La.Bahia.(Glass.Harbour).S01.1080p", "Bahia/Glass Harbour.1979",
		}, []string{"Glass.Tower.2011.1080p", "Harbour.2011.1080p", "Glass.of.Harbour.2011", "Tin.Rider.2014.1080p"}},
		{"Glass Harbour and the Paper Moon", []string{"Glass.Harbour.2001.1080p", "Glass.Harbour.Collection.2001-2011.2160p", "Glass.Harbour.Complete.Collection.2001-2011.2160p", "Glass.Harbour.8.Film.Set.1080p", "Glass.1-4.1080p"}, []string{"Harbour.Lights.1080p", "Paper.Moon.1080p"}},
		{"1957", []string{"1957.1080p.BluRay", "1957.2019.1080p"}, []string{"Tin.Rider.2014.1080p"}},
		{"Tin Rider 2061", []string{"Tin.Rider.2061.2014.2160p", "Tin.Rider.2061.1080p", "Tin.Rider.2014.2160p"}, nil},
		{"Paper Comet 1987", []string{"Paper.Comet.1987.1080p", "Paper.Comet.1987.2014.1080p"}, nil},
		{"Copper & Moss", []string{"Copper.and.Moss.S01", "Copper & Moss Season 1-4", "Copper.S01E01"}, []string{"Moss.S01E01"}},
		{"Copper & Moss: Old Harbour Patrol", []string{"Copper.and.Moss.OHP.S20E01", "Copper.and.Moss.S01E01", "Old.Harbour.Patrol.S01"}, []string{"Harbour.Patrol.S01E01"}},
		{"Copper & Moss: OHP", []string{"Copper & Moss: Old Harbour Patrol S01E01 1080p", "Copper.and.Moss.OHP.S01E01"}, []string{"Copper & Moss: Night Harbour Patrol S01E01 1080p"}},
		{"Мой Дом", []string{"Мой.Дом4.E01.1080p", "Мой.Дом.S04"}, []string{"Мой.Домик.S04"}},
		{"Copper: Part One", []string{"Copper.Part.One.1080p", "Copper.Part.1.1080p", "Copper.Pt.I.1080p"}, []string{"Tin.Rider.Part.One.1080p"}},
		{"Moss-Man", []string{"Mossman.2002.1080p", "Moss.Man.2002", "[Grp] MossMan [1080p]"}, []string{"Man.2002.1080p"}},
		{"M.O.S.S.", []string{"MOSS.2015.1080p", "M.O.S.S.2015.1080p"}, nil},
		{"Fast Kestrel X", []string{"Fast.Kestrel.10.1080p", "Fast.Kestrel.X.1080p"}, nil},
		{"Grüße aus der Straße", []string{"Gruesse.aus.der.Strasse.2004.German", "Grusse.aus.der.Strase.2004", "Grüße.aus.der.Straße.2004"}, nil},
		{"Los Gatos Rojos", []string{"Gatos.Rojos.S01.SPANISH", "Los.Gatos.Rojos.S01"}, nil},
		{"Стеклянная гавань", []string{"Стеклянная.гавань.(1-12.из.12)", "Harbour/Стеклянная гавань.1979", "Steklyannaya.gavan.1979.1080p"}, []string{"Гавань.1979"}},
		{"星の森", []string{"[Grp] 星の森 第1話 [1080p]", "星の森第1話.mkv"}, []string{"[Grp] 森の星 [1080p]"}},
		// A short name has only what has its words.
		{"Up", []string{"Up.2009.1080p"}, []string{"Us.2019.1080p", "It.2017.1080p", "X.2022.1080p", "Upper.Floor.2011"}},
		{"It Follows Rivers", []string{"It.Follows.Rivers.2014"}, []string{"It.2017.1080p"}},
	} {
		var names TitleNames
		names.Add(tc.title)
		for _, name := range tc.may {
			if !names.MayName(name) {
				t.Errorf("%q does not have %q", name, tc.title)
			}
		}
		for _, name := range tc.not {
			if names.MayName(name) {
				t.Errorf("%q has %q", name, tc.title)
			}
		}
	}
	if new(TitleNames).MayName("Glass.Harbour.2011.1080p") {
		t.Error("there is no title")
	}
	for name, want := range map[string]bool{
		"": true, "9f8a7b6c5d4e3f2a1b0c": true, "S01E02.mkv": true, "1080p.x264": true, "0012": true, "Season 01": true, "Season 1": true, "Staffel 2": true,
		"CD1": true, "Disc 2": true, "Episode 01.mkv": true, "Part 2": true, "Vol. 3": true, "Special 01.mkv": true, "OVA": true, "Track 07": true, "Title 01.mkv": true,
		"Video.mkv": true, "file1.mkv": true, "Bonus": true, "Extras": true, "Special Glass": false, "Glass.Harbour.S01.1080p": false, "Up.2009.1080p": false, "downloads": false, "Glass Harbour": false,
	} {
		if got := SaysNoTitle(name); got != want {
			t.Errorf("%q: %t", name, got)
		}
	}
}

// Beside twenty titles ordinary items are still told apart.
func TestTitleNamesLeaveOthers(t *testing.T) {
	var names TitleNames
	names.Add("Glass Harbour", "Tin Rider 2061", "Copper & Moss: Old Harbour Patrol", "The Undated Kestrel", "Forest of Stars", "Lowland Signal", "A Quiet Orchard", "Nine Lanterns", "Paper Comet 1987", "The Long Ferry",
		"Winter at Kellan", "Marrow Lane", "Salt and Ember", "Two Rooms North", "The Clockmaker's Son", "Velvet Quarry", "Broken Antlers", "Harbour Lights: The Return", "Sister Falcon", "Orbit of Dust")
	for _, name := range []string{"Another.Thing.2011.1080p.WEB.h264-GRP", "Ferry.Tales.S01E01.1080p", "The.Quiet.Neighbour.2018.2160p", "Star.Orchard.S02.COMPLETE", "Copperfield.1999.DVDRip", "North.Room.2020.1080p",
		"[Grp] Kestrel Academy - 07 [1080p].mkv", "Falcon.Ridge.S03E04.HDTV", "Dust.2001.1080p.BluRay", "Lanterns.Season.1-3.1080p"} {
		if names.MayName(name) {
			t.Errorf("%q is held", name)
		}
	}
}

type titlesMatchCase struct {
	a, b string
	want bool
}

// What the matcher takes for a title, whatever its tests give it, alone and in the name of
// a release, is taken before an item goes (Said). The list goes by words and can miss a few,
// which it then shows as free and which stay.
func TestTitleNamesHaveWhatMatches(t *testing.T) {
	pairs := slices.Clone(equalTitles)
	for _, tc := range slices.Concat(joinedTitles, creditedTitles, cyrillicTitles) {
		if tc.want {
			pairs = append(pairs, [2]string{tc.a, tc.b})
		}
	}
	pairs = append(pairs, [][2]string{ // of names the matcher's other tests parse
		{"Amélie", "Amelie"}, {"Law & Order", "Law and Order"}, {"The Signal", "Signal"},
		{"Blade.Runner.2099.S01E01.Hades.1080p.WEBRip.10Bit.DDP5.1.H265-d3g", "Blade Runner 2099"}, {"Blade.Runner.2049.2017.1080p.BluRay.x264-SPARKS", "Blade Runner 2049"},
		{"나 혼자 산다 / I Live Alone E674 241115 1080p", "I Live Alone"}, {"I.Live.Alone.E674.2024-11-15.1080p.WEB-DL-NEXT", "I Live Alone"},
		{"The Cap S02E05 APTV+ WEB-DL 1080p", "The Cap"}, {"Captain 205 S02E05 APTV+ WEB-DL 1080p", "Captain 205"},
		{"Le Spectacle \U0001f342 S02 \U0001f39e\ufe0f E05 APTV+ WEB-DL 1080p", "Le Spectacle"}, {"物語 S02 E05 APTV+ WEB-DL 1080p", "物語"},
		{"86.S01E01.1080p.WEB-DL", "Eighty-Six"}, {"Law.and.Order.SVU.S01E01.1080p", "Law & Order: Special Victims Unit"},
		{"[SubsPlease] Spy x Family S01 Part 2 - 03 (1080p) [Dubbed]", "Spy x Family"}, {"K-Pop.Demon.Hunters.2025.1080p.WEB-DL.x264-GRP", "KPop Demon Hunters"},
		{"Seven", "7"}, {"Seven", "7 US"}, {"Copper & Moss: OHP", "Copper & Moss: Old Harbour Patrol"}, {"Мой Дом", "Мой Дом4"}, {"Mon Été", "Mon Été4"},
	}...)
	tried, missed := 0, 0
	for _, pair := range pairs {
		for _, way := range [][2]string{pair, {pair[1], pair[0]}} {
			name, title := way[0], way[1]
			var names TitleNames
			names.Add(title)
			dots := strings.Join(strings.Fields(name), ".")
			for _, called := range []string{name, name + " (2011) [1080p]", dots + ".2011.1080p.BluRay.x264-GRP", dots + ".S02E05.1080p.WEB.h264-GRP", dots + ".S01-S03.COMPLETE.1080p", "[Grp] " + name + " - 07 [1080p].mkv"} {
				parsed := Parse(called).Title
				_, season := StripTrailingSeason(parsed, 0)
				var said Said
				said.Add(called, parsed)
				is := said.Of(ReadTitles(title), SaidAnyway)
				if EpisodeSeriesMatches(parsed, title) && !is {
					t.Errorf("%q matches %q and would go", called, title)
				}
				if !is && !TitlesMatch(called, title) && !season {
					continue
				}
				if tried++; is && !names.MayName(called) {
					missed++
					t.Logf("the list has %q as free of %q", called, title)
				}
			}
		}
	}
	if tried < 200 {
		t.Errorf("only %d names were tried", tried)
	}
	if t.Logf("%d of %d missed by the list", missed, tried); missed*20 > tried {
		t.Error("those are many")
	}
}
