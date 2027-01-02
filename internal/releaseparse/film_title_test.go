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

func TestFilmTitlesBeforeTheYear(t *testing.T) {
	for name, want := range map[string]string{
		"Harbor.Lights.German.2014.1080p.BluRay.x264-AAA":               "Harbor Lights",
		"Le.Marin.FRENCH.1960.1080p.BluRay.x264-AAA":                    "Le Marin",
		"Harbor.Lights.REMASTERED.1960.1080p.BluRay.x264-AAA":           "Harbor Lights",
		"Harbor.Lights.German.Directors.Cut.1994.1080p.BluRay.x264-AAA": "Harbor Lights",
		"The.Quiet.German.2006.1080p.BluRay.x264-AAA":                   "The Quiet German",
		"The.French.2019.1080p.WEB-DL.x264-AAA":                         "The French",
	} {
		found := false
		for _, title := range FilmTitles(Parse(name).Title) {
			found = found || TitlesMatch(title, want)
		}
		if !found {
			t.Errorf("%s: %q, want %q among them", name, FilmTitles(Parse(name).Title), want)
		}
	}
	if got := FilmTitles("Uncut"); len(got) != 1 {
		t.Errorf("a film called Uncut is read as %q", got)
	}
}

func TestSameFilmWords(t *testing.T) {
	for _, tc := range []struct {
		got, want string
		same      bool
	}{
		{"Anna Peter s Winter", "Anna & Peter's Winter", true},
		{"Anna and Peters Winter", "Anna & Peter's Winter", true},
		{"Harbor Lights", "Harbor & Lights", true},
		{"The House of the Lost", "House of Lost", false},
		{"Anna Peter s Winter 2", "Anna & Peter's Winter", false},
		{"Winter Anna Peter s Winter", "Anna & Peter's Winter", false},
	} {
		if got := SameFilmWords(tc.got, tc.want); got != tc.same {
			t.Errorf("%q for %q: %v, want %v", tc.got, tc.want, got, tc.same)
		}
	}
}
