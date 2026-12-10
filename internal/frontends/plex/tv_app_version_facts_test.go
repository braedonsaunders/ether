package plex

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Plex's HTML TV apps (Samsung, LG, VIDAA...) build their playback
// settings, MediaVersion included, from each Media's facts and streams.
// A version published without them is left out of MediaVersion, and Play
// then fails with "Unable to find setting item: MediaVersion" before any
// decision request. Those apps keep the estimate for a version that still
// needs a download; other Plex apps keep the factless shape from v0.3.35.
func TestTVAppsKeepFactsOnVersionsThatNeedDownload(t *testing.T) {
	for _, tc := range []struct {
		product, platform string
		wantFacts         bool
	}{
		{"Plex for Samsung", "Tizen", true},
		{"Plex for LG", "webOS", true},
		{"Plex for VIDAA", "VIDAA", true},
		{"Plex for Android (TV)", "Android", false},
	} {
		t.Run(tc.product, func(t *testing.T) {
			f, _, resolver := configuredVariantFixture(t)
			plan := testVariantLists()[fightClub.Key][:2]
			plan[1].Availability = core.VersionFetch
			f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: resolver, plan: plan})
			path := "/library/metadata/" + fightClub.Key.String()
			media := configuredResponseMedia(t, f.get(t, path,
				"X-Plex-Product", tc.product, "X-Plex-Platform", tc.platform, "Accept", "application/json"), fightClub.Key)
			if len(media) != 2 || !media[0].Selected {
				t.Fatalf("want Auto selected plus one version: %+v", media)
			}
			fetch := media[1]
			video := false
			for _, s := range fetch.Part[0].Stream {
				video = video || int64(s.StreamType) == 1
			}
			if got := fetch.Height > 0 && video; got != tc.wantFacts {
				t.Fatalf("version needing a download: height=%d video stream=%t, want facts=%t", fetch.Height, video, tc.wantFacts)
			}
		})
	}
}
