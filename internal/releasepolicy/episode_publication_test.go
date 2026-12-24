package releasepolicy

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEpisodePostedEarly(t *testing.T) {
	// The first episode of a show that began in 2024, unless a row says otherwise.
	aired := time.Date(2024, 3, 10, 0, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return aired.AddDate(0, 0, n) }
	never, january := time.Time{}, time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name           string
		listed, usenet time.Time
		aired          time.Time
		show           int
		want           bool
	}{
		{"years before", day(-5000), never, aired, 2024, true},
		{"the year before", day(-100), never, aired, 2024, true},
		{"the last day of the year before", time.Date(2023, 12, 31, 23, 0, 0, 0, time.UTC), never, aired, 2024, true},
		{"the show's first year", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), never, aired, 2024, false},
		{"31 days before, the year before", january.AddDate(0, 0, -31), never, january, 2024, true},
		{"30 days before, the year before", january.AddDate(0, 0, -30), never, january, 2024, false},
		{"after it", day(1), never, aired, 2024, false},
		{"a later season, on the day the show began", day(0), never, day(1000), 2024, false},
		{"a later season, before the show began", day(-400), never, day(1000), 2024, true},
		{"no year of the show", day(-5000), never, aired, 0, false},
		{"only the upload's date", never, day(-100), aired, 2024, true},
		{"only the upload's date, near", never, day(-29), aired, 2024, false},
		{"listed later than uploaded", day(1), day(-100), aired, 2024, true},
		{"listed before the upload", day(-100), day(1), aired, 2024, false},
		{"no date of the posting", never, never, aired, 2024, false},
		{"no date of the episode", day(-5000), never, never, 2024, false},
		{"a placeholder for the date", time.Unix(0, 0), never, aired, 2024, false},
		{"a placeholder for the upload's date", day(-100), time.Unix(0, 0), aired, 2024, true},
	} {
		r := core.Release{Name: "Paper.Lanterns.S01E01.1080p.WEB-DL.H264-GRP", PubDate: tc.listed, UsenetDate: tc.usenet}
		if got := EpisodePostedEarly(r, tc.aired, tc.show); got != tc.want {
			t.Errorf("%s: %t", tc.name, got)
		}
	}
	// A file at home has the date it was written.
	if EpisodePostedEarly(core.Release{Protocol: "direct", GUID: "local-file:1", Size: 1, PubDate: day(-5000)}, aired, 2024) {
		t.Error("a file at home")
	}
}
