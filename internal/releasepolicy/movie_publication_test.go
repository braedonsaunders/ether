package releasepolicy

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A home date more than a year after the cinema date is a new edition's: what
// was posted before it is real. Any other home date still marks fakes.
func TestMoviePublicationHomeDate(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return now.AddDate(0, 0, n) }
	old, never := time.Date(1985, 6, 1, 0, 0, 0, 0, time.UTC), time.Time{}
	cinema := now.AddDate(-3, 0, 0)
	for _, tc := range []struct {
		name                 string
		cinema, home, posted time.Time
		want                 string
	}{
		{"old film, new edition ahead", old, day(90), now.AddDate(-10, 0, 0), ""},
		{"old film, new edition ahead, no posting date", old, day(90), never, ""},
		{"old film, new edition out", old, day(-90), now.AddDate(-10, 0, 0), ""},
		{"old film, its first home date", old, old.AddDate(0, 8, 0), now.AddDate(-10, 0, 0), ""},
		{"old film, no home date", old, never, now.AddDate(-10, 0, 0), ""},
		{"13 months after cinemas", now.AddDate(0, -13, 0), day(14), day(-1), ""},
		{"a year after cinemas", now.AddDate(0, -11, 0), now.AddDate(0, 1, 0), day(-1), PostedBeforeHomeRelease},
		{"new film, home date ahead", day(-150), day(21), day(-1), PostedBeforeHomeRelease},
		{"new film, home date ahead, no posting date", day(-150), day(21), never, PostedBeforeHomeRelease},
		{"posted in its cinema weeks, home date long past", cinema, cinema.AddDate(0, 4, 0), cinema.AddDate(0, 0, 7), PostedBeforeHomeRelease},
		{"posted after its home date", cinema, cinema.AddDate(0, 4, 0), cinema.AddDate(0, 5, 0), ""},
		{"in cinemas, no home date", day(-10), never, day(-1), PostedBeforeHomeRelease},
		{"in cinemas, only a far home date", day(-10), now.AddDate(2, 0, 0), day(-1), PostedBeforeHomeRelease},
		{"only a home date, ahead", never, day(21), day(-1), PostedBeforeHomeRelease},
		{"no date", never, never, day(-1), ""},
	} {
		title := &core.Title{Type: core.TypeMovie, Released: tc.cinema, HomeVideoReleased: tc.home}
		for _, name := range []string{"Paper.Harbour.1080p.BluRay.x264-GRP", "Paper.Harbour.1080p.WEB-DL.H264-GRP"} {
			if got := MoviePublicationFor(title, now).Reject(core.Release{Name: name, PubDate: tc.posted}); got != tc.want {
				t.Errorf("%s: %s: %q, want %q", tc.name, name, got, tc.want)
			}
		}
	}
}
