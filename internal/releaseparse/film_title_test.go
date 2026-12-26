package releaseparse

import "testing"

func TestFilmTitleWithin(t *testing.T) {
	for _, tc := range []struct {
		got, want string
		same      bool
	}{
		{"Anna Peter s Halloween", "Anna & Peter's Halloween", true},
		{"Stormy Hills House of the Lost", "Stormy Hills: The House of the Lost", true},
		{"Hikari The Baker and the Thief", "The Baker and the Thief", true},
		{"Back to the Harbour", "Back to the Harbour: The Last Evening", false},
		{"Le Marin Tempete part 2", "Le Marin: Tempête", true},
		{"Harbor Lights part 2", "Harbor Lights", false},
		{"Making of The Baker and the Thief", "The Baker and the Thief", false},
		{"A Special Look The Baker and the Thief", "The Baker and the Thief", false},
		{"The Baker and the Thief The Voyage", "The Baker and the Thief", false},
		{"Harbor Lights The Voyage", "Harbor Lights", false},
		{"Winter Harbor Lights", "Harbor Lights", false},
		{"The Baker and the Thief 2", "The Baker and the Thief", false},
		{"Le Marin", "Le Marin: Tempête", false},
	} {
		if got := FilmTitleWithin(tc.got, tc.want); got != tc.same {
			t.Errorf("%q for %q: %v, want %v", tc.got, tc.want, got, tc.same)
		}
	}
}
