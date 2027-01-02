package releaseparse

import "testing"

func TestMatchTitles(t *testing.T) {
	for _, tc := range []struct {
		a, b             string
		matches, written bool
	}{
		{"The Beast", "The.Beast", true, true},
		{"The Beast", "Beast", true, false},
		{"Beast", "beast", true, true},
		{"The Star", "A Star", true, false},
		{"The Beast II", "Beast 2", true, false},
		{"The Beast II", "The Beast 2", true, true},
		{"Die Hard", "Die.Hard", true, true},
		{"Les Misérables", "Les Miserables", true, true},
		{"The Beast", "The Star", false, false},
		{"", "Beast", false, false},
		// Initials that look like an article.
		{"L.A. Harbour", "LA Harbour", true, true},
		{"L.A. Harbour", "L A Harbour", true, true},
		{"L.A. Harbour", "L.A. Harbour", true, true},
		{"L.A. Harbour", "Harbour", true, false},
		{"K.G.B. Harbour", "KGB Harbour", true, true},
		{"H*A*R*B*O*U*R", "Harbour", true, true},
		{"K.G.B. Harbour", "The KGB Harbour", true, false},
		{"I'm at the Harbour", "Im at the Harbour", true, true},
		{"V/H/S/94", "V H S 94", true, true},
		{"O.M: Harbour Watch", "O M Harbour Watch", true, true},
		{"5 è il Porto", "5 E Il Porto", true, true},
		{"0.0MHz", "0 0 Mhz", true, true},
		// The name that matches counts, not the first one or a maker's.
		{"Jane Miller's The Quiet Harbour", "The Quiet Harbour", true, true},
		{"Jane Miller's The Quiet Harbour", "Quiet Harbour", true, false},
		{"The Harbour or: Night Shift", "The Harbour", true, true},
		{"The Harbour or: Night Shift", "Harbour", true, false},
		{"The Harbour: Night Shift", "The Harbour", false, false},
		{"Le Port AKA The Harbour", "The Harbour", true, true},
		{"Le Port AKA The Harbour", "Le Port", true, true},
		{"Le Port AKA The Harbour", "Port", true, false},
		{"Le Port AKA The Harbour", "Harbour", true, false},
		{"Гавань / The Harbour", "The Harbour", true, true},
		{"Гавань / The Harbour", "Harbour", true, false},
		{"The Harbour US", "The Harbour", true, true},
		{"The Harbour US", "Harbour", true, false},
	} {
		for _, names := range [][2]string{{tc.a, tc.b}, {tc.b, tc.a}} {
			matches, written := MatchTitles(names[0], names[1])
			if matches != tc.matches || written != tc.written {
				t.Errorf("%q and %q: %t, %t", names[0], names[1], matches, written)
			}
			if got := TitlesMatch(names[0], names[1]); got != matches {
				t.Errorf("%q and %q: TitlesMatch says %t", names[0], names[1], got)
			}
		}
	}
	// As releases write them.
	for name, film := range map[string]string{
		"L.A.Harbour.1997.1080p.BluRay.x264-GRP":             "L.A. Harbour",
		"L.A. Harbour (1997) [1080p]":                        "L.A. Harbour",
		"LA.Harbour.1997.1080p.BluRay.x264-GRP":              "L.A. Harbour",
		"The.Quiet.Harbour.1982.1080p.BluRay.x264-GRP":       "Jane Miller's The Quiet Harbour",
		"Le.Port.AKA.The.Harbour.1967.1080p.BluRay.x264-GRP": "The Harbour",
		"Гавань / The Harbour (2006) BDRip 1080p":            "The Harbour",
	} {
		if _, written := MatchTitles(Parse(name).Title, film); !written {
			t.Errorf("%s (%q) is not %q as it is written", name, Parse(name).Title, film)
		}
	}
}
