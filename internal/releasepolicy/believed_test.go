package releasepolicy

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A home release posted since the time asked for passes before the home date, and
// nothing else does: not one without a posting date, not one from before the film was
// shown anywhere, and none while the film is new in cinemas and has no home date.
func TestRejectSince(t *testing.T) {
	now := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	at := func(days int) time.Time { return now.AddDate(0, 0, days) }
	web, cam := "Paper.Harbour.2030.1080p.WEB-DL.H264-GRP", "Paper.Harbour.2030.HDCAM.x264-GRP"
	film := core.Title{Type: core.TypeMovie, Released: at(-60), FirstPublicScreening: at(-60), HomeVideoReleased: at(10), HomeReleaseChecked: true, TheatricalReleaseKnown: true}
	for _, tc := range []struct {
		name, release string
		posted, since time.Time
		want          string
	}{
		{"by the date alone", web, at(-1), time.Time{}, PostedBeforeHomeRelease},
		{"believed", web, at(-1), at(-4), ""},
		{"posted that day", web, at(-4), at(-4), ""},
		{"posted before", web, at(-5), at(-4), PostedBeforeHomeRelease},
		{"no posting date", web, time.Time{}, at(-4), PostedBeforeHomeRelease},
		{"before any screening", web, at(-70), at(-80), PostedBeforeScreening},
		{"a recording", cam, at(-1), at(-4), ""}, // the profile's and Keep's to refuse
	} {
		p := MoviePublicationFor(&film, now)
		was := p
		if got := p.RejectSince(tc.since, core.Release{Name: tc.release, PubDate: tc.posted}); got != tc.want || p != was {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	waiting := core.Title{Type: core.TypeMovie, Released: at(-10), HomeReleaseChecked: true, TheatricalReleaseKnown: true}
	for _, since := range []time.Time{{}, at(-4)} {
		if got := MoviePublicationFor(&waiting, now).RejectSince(since, core.Release{Name: web, PubDate: at(-1)}); got != PostedBeforeHomeRelease {
			t.Errorf("in its first weeks in cinemas: %q", got)
		}
	}
}
