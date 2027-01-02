package releaseparse

import "testing"

func TestSeriesUnderAnotherName(t *testing.T) {
	for _, c := range []struct {
		name, series string
		countries    []string
		dated, mark  bool
	}{
		{"Sam.Pell.2026.12.14.Some.Guest.1080p.WEB.h264-QUAY", "Sam Pell Live!", nil, true, false},
		{"Ann.Orrin.2026.12.14.Some.Guest.1080p.WEB.h264-QUAY", "The Late Harbour with Ann Orrin", nil, true, false},
		{"Guess.What.Follows.Live.2026.12.14.1080p.WEB.h264-QUAY", "Guess What Follows Live with Tom Quay", nil, true, false},
		{"Slam.2026.12.14.1080p.WEB.h264-QUAY", "Monday Night Slam", nil, false, false}, // one word
		{"Sam.Pell.S24E40.1080p.WEB.h264-QUAY", "Sam Pell Live!", nil, false, false},
		{"Early.Harbour.North.2026.12.14.1080p.WEB.h264-QUAY", "Early Harbour South", nil, false, false},
		{"Spoon.en.Parade.BE.S02E05.DUTCH.1080p.WEB.h264-ORRIN", "Spoon en Parade", []string{"Belgium"}, false, true},
		{"Spoon.en.Parade.BE.S02E05.DUTCH.1080p.WEB.h264-ORRIN", "Spoon en Parade", []string{"Netherlands"}, false, false},
		{"SpoonChef.NL.S02E05.DUTCH.1080p.WEB.h264-ORRIN", "SpoonChef", nil, false, false},
	} {
		info := Parse(c.name)
		if got := DatedSeriesMatches(info, c.series); got != c.dated {
			t.Errorf("%s by its date as %q: %v", c.name, c.series, got)
		}
		if got := MarkedSeriesMatches(info.Title, c.series, c.countries); got != c.mark {
			t.Errorf("%s by its country as %q: %v", c.name, c.series, got)
		}
	}
	if got := Parse("www.example-site.org - Site Kiln S02E03 1080p WEB h264-NOGRP").Title; got != "Site Kiln" {
		t.Errorf("a site's advert stays in the title %q", got)
	}
}
