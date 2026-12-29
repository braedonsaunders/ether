package releasepolicy

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A home release posted since the time asked for counts before the home date, though no
// other copy bears it out, and nothing else does: not one without a posting date, not
// one from before the film was shown anywhere or from its first days in cinemas, and
// none that could be another film of this name.
func TestBelievedSince(t *testing.T) {
	now := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	at := func(days int) time.Time { return now.AddDate(0, 0, days) }
	web, cam := "Paper.Harbour.2030.1080p.WEB-DL.H264-GRP", "Paper.Harbour.2030.HDCAM.x264-GRP"
	film := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Paper Harbour", Year: 2030, Released: at(-20), FirstPublicScreening: at(-20), HomeVideoReleased: at(10), HomeReleaseChecked: true, TheatricalReleaseKnown: true}
	namesake := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Paper Harbour", Year: 2029, Released: at(-300), HomeVideoReleased: at(-200), HomeReleaseChecked: true}
	for _, tc := range []struct {
		name, release string
		posted, since time.Time
		others        []core.Title
		want          CopyUse
	}{
		{"by the copies alone", web, at(-1), time.Time{}, nil, CopyDoubted},
		{"believed", web, at(-1), at(-4), nil, CopyPlays},
		{"posted that day", web, at(-4), at(-4), nil, CopyPlays},
		{"posted before", web, at(-5), at(-4), nil, CopyDoubted},
		{"no posting date", web, time.Time{}, at(-4), nil, CopyDoubted},
		{"in its first days in cinemas", web, at(-15), at(-16), nil, CopyDoubted},
		{"before any screening", web, at(-70), at(-80), nil, CopyRefused},
		{"a recording", cam, at(-1), at(-4), nil, CopyCinema}, // the profile's and Keep's to refuse
		{"names no source", "Paper.Harbour.2030.1080p.H264-GRP", at(-1), at(-4), nil, CopyDoubted},
		{"another film of this name", "Paper.Harbour.1080p.WEB-DL.H264-GRP", at(-1), at(-4), []core.Title{namesake}, CopyDoubted},
	} {
		r := core.Release{Name: tc.release, PubDate: tc.posted}
		judged := DefaultFilmRule.JudgeAmong(&film, tc.others, []FilmCopy{{Release: r, Posted: PostedAt(r), Fits: tc.others == nil}}, now).Copies[0]
		if got := judged.BelievedSince(tc.since, r); got.Use != tc.want {
			t.Errorf("%s: %+v, was %+v, want %q", tc.name, got, judged, tc.want)
		}
	}
}
