package releaseparse

import "testing"

// Each way in which a name says its title, by itself and among all of them.
func TestSaid(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		season      int
		by          SaidBy // the one that takes it; 0: none does
	}{
		{"Glass.Harbour.2011.1080p", "The Glass Harbour", 0, SaidTitle},
		{"Glass.Harbour.2011.1080p", "Glass Tower", 0, 0},
		{"Glass.Harbour.S01E02.1080p", "Glass Harbour Two", 0, 0},
		{"Copper.and.Moss.OHP.S01E02.1080p", "Copper & Moss: Old Harbour Patrol", 0, SaidTitle | SaidWithInitials},
		{"Copper & Moss: Old Harbour Patrol S01E02 1080p", "Copper & Moss: OHP", 0, SaidTitle | SaidWithInitials},
		{"World.Tin.Tour.4.E01.261017", "World Tin Tour", 0, SaidSeason}, {"World.Tin.Tour.4.E01.261017", "World Tin Tour", 4, SaidSeason}, {"World.Tin.Tour.4.E01.261017", "World Tin Tour", 3, 0},
		{"Мой.Дом4.E01.1080p", "Мой Дом", 0, SaidSeason}, {"Mon.Été4.E01.1080p", "Mon Été", 4, SaidSeason}, {"Harbour4.E01.1080p", "Harbour", 0, 0},
		{"Band.of.Tin.Part.3.Night.1080p", "Band of Tin", 0, SaidPart},
		{"[Grp] Hoshi no Mori: Part ２ - ０３ [1080p].mkv", "Hoshi no Mori: Part 2", 0, SaidAnime},
		{"Glass.Harbour.Special.Night.Out.1080p", "Glass Harbour", 0, SaidSpecial},
		{"", "Glass Harbour", 0, 0}, {"Glass.Harbour.2011.1080p", "", 0, 0},
	} {
		read := func(name string) *Said {
			said := &Said{Season: tc.season}
			said.Add(name, Parse(name).Title)
			return said
		}
		titles := ReadTitles("Another Thing", tc.title)
		if tc.by != 0 && !read(tc.name).Of(titles, tc.by) {
			t.Errorf("%q, season %d, does not say %q in the way %b", tc.name, tc.season, tc.title, tc.by)
		}
		if got := read(tc.name).Of(titles, SaidAnyway); got != (tc.by != 0) {
			t.Errorf("%q, season %d, says %q: %t", tc.name, tc.season, tc.title, got)
		}
		// Beside other names, and asked in one way after another.
		said := read("Tin.Rider.S01E01.1080p")
		said.Of(titles, SaidAnyway)
		said.Add(tc.name, Parse(tc.name).Title)
		said.Of(titles, SaidTitle)
		if got := said.Of(titles, SaidAnyway); got != (tc.by != 0) {
			t.Errorf("%q beside another, season %d, says %q: %t", tc.name, tc.season, tc.title, got)
		}
	}
	for _, by := range []SaidBy{SaidTitle, SaidLanguage, SaidSeason, SaidSpecial, SaidPart, SaidAnime} {
		said := &Said{}
		said.Add("Glass.Harbour.2011.1080p", "Glass Harbour")
		if got := said.Of(ReadTitles("Glass Harbour"), by); got != (by == SaidTitle || by == SaidAnime) {
			t.Errorf("a plain name in the way %b: %t", by, got)
		}
	}
	said := &Said{}
	said.Add("", "Glass Harbour GERMAN")
	if !said.Of(ReadTitles("Glass Harbour"), SaidLanguage) || said.Of(ReadTitles("Glass Harbour"), SaidTitle) {
		t.Error("a language behind the title")
	}
}
