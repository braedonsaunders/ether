package releaseparse

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Every edition that is known has its place here, so that a new one is decided.
func TestEditionIsACutOrNot(t *testing.T) {
	want := map[string]bool{
		"Director's Cut": true, "Final Cut": true, "Ultimate Edition": true, "Extended": true, "Special Edition": true,
		"Unrated": true, "Uncut": true, "International Cut": true, "European Cut": true, "American Cut": true,
		"Assembly Cut":        true,
		"Anniversary Edition": false, "Open Matte": false, "IMAX": false, "Remastered": false, "Restored": false,
		"Theatrical": false, "Criterion": false, "Workprint": false,
	}
	for _, p := range editionPatterns {
		cut, ok := want[p.name]
		if !ok || p.cut != cut {
			t.Errorf("%s: a cut %v, decided %v", p.name, p.cut, ok)
		}
		for _, needle := range p.needles {
			if got, _ := ReleaseCut("The.Signal.1999."+needle+".1080p.BluRay.x264-GRP", "", nil); (got == p.name) != cut || !cut && got != "" {
				t.Errorf("%s: %q", needle, got)
			}
		}
	}
	if len(want) != len(editionPatterns) {
		t.Errorf("%d editions, %d decided", len(editionPatterns), len(want))
	}
}

func TestReleaseCut(t *testing.T) {
	film := &core.Title{Type: core.TypeMovie, Title: "The Signal", OriginalTitle: "Le Signal", Year: 1999}
	for _, tc := range []struct{ name, file, want string }{
		{"The.Signal.1999.1080p.BluRay.x264-GRP", "", ""},
		{"The.Signal.1999.DC.1080p.BluRay.x264-GRP", "", "Director's Cut"},
		{"The.Signal.1999.1080p.BluRay.x264-DC", "", ""},
		{"The.Signal.1999.IMAX.Extended.2160p.WEB-DL-GRP", "", "Extended"},
		{"The.Signal.1999.IMAX.Unrated.2160p.WEB-DL-GRP", "", "Unrated"},
		{"The.Signal.1999.Restored.International.Cut.1080p.BluRay-GRP", "", "International Cut"},
		{"The.Final.Cut.2004.1080p.BluRay.x264-GRP", "", ""},
		{"The.Final.Cut.2004.Remastered.1080p.BluRay.x264-GRP", "", ""},
		{"The Signal (1999) {edition-Extended Edition} 1080p.mkv", "", "Extended"},
		{"The Signal (1999) {edition-Theatrical} Extended 1080p.mkv", "", ""},
		{"The Signal (1999) {edition-Extended Cut IMAX} 1080p.mkv", "", "Extended"},
		{"The Signal (1999) {edition-IMAX Restored Edition} 1080p.mkv", "", ""},
		{"The Signal (1999) {edition-4K UHD Remastered Collection} 1080p.mkv", "", ""},
		{"The Signal (1999) {edition-40th Anniversary Edition} 1080p.mkv", "", ""},
		{"The Signal (1999) {edition-40th Anniversary Extended Cut} 1080p.mkv", "", "Extended"},
		{"The Signal (1999) {edition-DC} 1080p.mkv", "", "Director's Cut"},
		{"The.Signal.1999.Extended.1080p-GRP", "The Signal (1999) {edition-IMAX Remastered}.mkv", "Extended"},
		{"The.Signal.1999.Extended.1080p-GRP", "The.Signal.1999.IMAX.Theatrical.1080p.mkv", ""},
		{"The Signal (1999) {edition-Extended in Colour} 1080p.mkv", "", "extended in colour"},
		{"The Signal (1999) {edition-The Long One} 1080p.mkv", "", "the long one"},
		{"The Signal (1999) [edition_the.long.ONE] 2160p.mkv", "", "the long one"},
		{"The.Signal.1999.1080p.BluRay.x264-GRP", "Pack/The.Signal.1999.Extended.1080p.mkv", "Extended"},
		{"The.Signal.1999.1080p.BluRay.x264-GRP", `Pack\The.Signal.1999.Extended.1080p.mkv`, "Extended"},
		{"The.Signal.1999.Extended.1080p.BluRay.x264-GRP", "Extended/signal.mkv", "Extended"},
		{"The.Signal.1999.Extended.Remastered.1080p.BluRay.x264-GRP", "The.Signal.1999.Remastered.1080p.mkv", "Extended"},
		{"The.Signal.1999.Theatrical.and.Extended.1080p.BluRay.x264-GRP", "The.Signal.1999.Theatrical.1080p.mkv", ""},
		{"The.Signal.1999.Theatrical.and.Extended.1080p.BluRay.x264-GRP", "The.Signal.1999.Extended.1080p.mkv", "Extended"},
		// Any other word makes a cut of its own, a tag of the release does not.
		{"The.Signal.1999.US.Cut.1080p.BluRay.x264-GRP", "", "us cut"},
		{"The.Signal.1999.U.S.Cut.1080p.BluRay.x264-GRP", "", "us cut"},
		{"The Signal (1999) {edition-U.S. Cut} 1080p.mkv", "", "us cut"},
		{"The.Signal.1999.UK.Cut.1080p.BluRay.x264-GRP", "", "uk cut"},
		{"The.Signal.1999.Alternate.Cut.1080p.BluRay.x264-GRP", "", "alternate cut"},
		{"The.Signal.1999.ALTERNATIVE.CUT.1080p.BluRay.x264-GRP", "", "alternate cut"},
		{"The.Signal.1999.The.Long.Cut.1080p.BluRay.x264-GRP", "", "long cut"},
		{"The Signal (1999) Dir Cut - 1080p", "", "Director's Cut"},
		{"The.Signal.1999.Director_s.Cut.1080p.BluRay.x264-GRP", "", "Director's Cut"},
		{"The.Signal.1999.1080p.Cut.BluRay.x264-GRP", "", ""},
		{"The.Signal.1999.WEB.Cut.1080p.x264-GRP", "", ""},
		{"The.Signal.1999.German.Cut.1080p.BluRay.x264-GRP", "", ""},
		{"The.Signal.1999.Cut.1080p.BluRay.x264-GRP", "", ""},
		{"The.Signal.1999.Original.Theatrical.Cut.1080p.BluRay.x264-GRP", "", ""},
		{"The.Signal.1999.Anniversary.Cut.1080p.BluRay.x264-GRP", "", ""},
		{"The.Signal.1999.IMAX.Cut.1080p.BluRay.x264-GRP", "", ""},
		// Before the year the parser takes it for the title.
		{"The.Signal.The.Final.Cut.1999.1080p.BluRay.x264-GRP", "", "Final Cut"},
		{"Le.Signal.Extended.1999.1080p.BluRay.x264-GRP", "", "Extended"},
		{"The.Signal.1999.1080p.BluRay.x264-GRP", "The Signal Extended (1999).mkv", "Extended"},
		{"The.Signal.1999.1080p.BluRay.x264-GRP", "The Signal - Extended.mkv", "Extended"},
		{"The.Signal.1999.Theatrical.and.Extended.1080p.BluRay.x264-GRP", "The.Signal.Theatrical.mkv", ""},
		{"The Signal (1999) {edition-IMAX DC} 1080p.mkv", "", "Director's Cut"},
		{"[Signal.Uncut] The.Signal.1999.IMAX.1080p.BluRay-GRP", "", ""},
		{"The.Signal.\u00e2\u20ac\u201c.Part.1.1999.IMAX.Unrated.1080p.BluRay.x264-GRP", "", "Unrated"},
		{"Another.Name.Extended.1999.1080p.BluRay.x264-GRP", "", ""},
	} {
		if got, _ := ReleaseCut(tc.name, tc.file, film); got != tc.want {
			t.Errorf("%q, file %q: %q, want %q", tc.name, tc.file, got, tc.want)
		}
	}
}

func TestReleaseCutSaid(t *testing.T) {
	for name, want := range map[string]bool{"The Signal 1999": false, "The Signal 1999 IMAX": false, "The Signal 1999 Theatrical": true, "The Signal 1999 Extended": true, "The Signal {edition-IMAX Restored}": false} {
		if _, said := ReleaseCut(name, "", nil); said != want {
			t.Errorf("%q: %v", name, said)
		}
	}
}

// The titles themselves are no cut, before the year and after an episode's number.
func TestReleaseCutBesideTitles(t *testing.T) {
	cut := &core.Title{Type: core.TypeMovie, Title: "The Final Cut", Year: 2004}
	family := &core.Title{Type: core.TypeEpisode, ShowTitle: "Signal", Title: "Extended Family", Season: 1, Episode: 5}
	uncut := &core.Title{Type: core.TypeEpisode, ShowTitle: "Uncut", Title: "It's Uncut!", Season: 1, Episode: 5}
	for _, tc := range []struct {
		title      *core.Title
		name, want string
	}{
		{cut, "The.Final.Cut.2004.1080p.BluRay.x264-GRP", ""},
		{cut, "The.Final.Cut.Extended.2004.1080p.BluRay.x264-GRP", "Extended"},
		{cut, "Final.Cut.2004.Unrated.1080p.BluRay.x264-GRP", "Unrated"},
		{family, "Signal.S01E05.Extended.Family.1080p.WEB-DL.H264-GRP", ""},
		{family, "Signal.S01E05.Extended.Family.EXTENDED.1080p.WEB-DL.H264-GRP", "Extended"},
		{family, "Signal.S01E05.EXTENDED.1080p.WEB-DL.H264-GRP", "Extended"},
		{family, "Signal.S01E05.1080p.WEB-DL.H264-GRP", ""},
		{family, "Signal.Extended.S01.1080p.WEB-DL.H264-GRP", "Extended"},
		{&core.Title{Type: core.TypeMovie, Title: "Time Cut"}, "Time.Cut.2024.1080p.WEB-DL.H264-GRP", ""},
		{&core.Title{Type: core.TypeEpisode, ShowTitle: "Signal", Title: "Paper Cut"}, "Signal.S01E05.Paper.Cut.1080p.WEB-DL.H264-GRP", ""},
		{uncut, "Uncut.S01E05.Its.Uncut.1080p.WEB-DL.H264-GRP", ""},
	} {
		if got, _ := ReleaseCut(tc.name, "", tc.title); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.name, got, tc.want)
		}
	}
}
