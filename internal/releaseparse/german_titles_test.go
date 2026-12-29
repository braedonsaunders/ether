package releaseparse

import "testing"

func TestGermanTitleSpellings(t *testing.T) {
	for _, tc := range []struct{ title, alias string }{
		{"München", "Muenchen"},
		{"Die Ärzte", "Die Aerzte"},
		{"Über die Brücke", "Ueber die Bruecke"},
		{"Österreich", "Oesterreich"},
		{"Die Straße", "Die Strasse"},
		{"STRAẞE", "STRASSE"},
		{"Bären und Löwen", "Baeren und Loewen"},
	} {
		if got := GermanSpelling(tc.title); got != tc.alias {
			t.Errorf("GermanSpelling(%q) = %q, want %q", tc.title, got, tc.alias)
		}
		if got := TitleAliases(tc.title); len(got) != 0 {
			t.Errorf("TitleAliases(%q) = %v: every server would ask for it", tc.title, got)
		}
		if !TitlesMatch(tc.title, tc.alias) || !TitlesMatch(tc.alias, tc.title) {
			t.Errorf("%q and %q should match in both directions", tc.title, tc.alias)
		}
	}
	if !TitlesMatch("München", "Munchen") {
		t.Error("lost the unaccented spelling")
	}
	if TitlesMatch("München", "Muenchen 2") || TitlesMatch("Munchen", "Muenchen") {
		t.Error("matched a sequel or rewrote a plain vowel")
	}
	if got := GermanSpelling("Muenchen"); got != "" {
		t.Errorf("a title without umlauts is also asked for as %q", got)
	}
}
