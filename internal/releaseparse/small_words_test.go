package releaseparse

import "testing"

func TestANameMayOnlyMissSmallWords(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		conflict    bool
	}{
		{"casa flores", "La casa de las flores", false},
		{"Casa de Flores", "La casa de las flores", false},
		{"Last Us", "The Last of Us", false},
		{"casa", "La casa de las flores", true},
		{"casa sombras", "La casa de las flores", true},
		{"flores casa", "La casa de las flores", true},
		{"casa de las flores negras", "La casa de las flores", true},
		{"secreto ojos", "El secreto de sus ojos", true},
		{"Law and Order Criminal Intent", "Law & Order: Special Victims Unit", true},
	} {
		if got := SeriesTitleConflicts(tc.name, tc.title, nil, nil); got != tc.conflict {
			t.Errorf("%q for %q: conflict %v, want %v", tc.name, tc.title, got, tc.conflict)
		}
	}
}
