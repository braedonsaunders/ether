package releaseparse

import (
	"slices"
	"testing"
)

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
		if got := TitleAliases(tc.title); !slices.Equal(got, []string{tc.alias}) {
			t.Errorf("TitleAliases(%q) = %v, want [%s]", tc.title, got, tc.alias)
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
	if got := TitleAliases("Muenchen"); len(got) != 0 {
		t.Errorf("unexpected reverse aliases %v", got)
	}
}
