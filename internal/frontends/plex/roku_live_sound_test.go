package plex

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type tuneCapsFixture struct {
	liveQualityRouteFixture
	caps frontend.ClientCaps
}

func (f *tuneCapsFixture) TuneWithSession(ctx context.Context, u *frontend.User, id string, caps frontend.ClientCaps, session string) (frontend.LiveTVSessionInfo, error) {
	f.caps = caps
	return f.liveQualityRouteFixture.TuneWithSession(ctx, u, id, caps, session)
}

// Plex for Roku lists AC-3 and E-AC-3 among its audio decoders only while its output
// decodes them. A channel's tune carries that list, and Live TV converts what it
// leaves out. Other apps and a tune without a list keep what the registry gives them.
// Films read the same list differently and are not touched.
func TestPlexLiveTuneTakesDolbyFromTheRokuDecoderList(t *testing.T) {
	const surround = "videoDecoders=h264{profile:high&resolution:1080&level:41};audioDecoders=aac{channels:2},ac3{channels:6},eac3{channels:8}"
	const stereo = "videoDecoders=h264{profile:high&resolution:1080&level:41};audioDecoders=aac{channels:2}"
	roku := []string{"X-Plex-Product", "Plex for Roku", "X-Plex-Platform", "Roku", "X-Plex-Device", "Roku Express"}
	for _, tc := range []struct {
		name      string
		headers   []string
		ac3, eac3 bool
		aac       int // the most channels AAC may have, 0 for no limit
	}{
		{"Roku without a Dolby output", append(slices.Clone(roku), "X-Plex-Client-Capabilities", stereo), false, false, 2},
		{"Roku with a Dolby output", append(slices.Clone(roku), "X-Plex-Client-Capabilities", surround), true, true, 2},
		{"Roku without Dolby Digital Plus", append(slices.Clone(roku), "X-Plex-Client-Capabilities", "audioDecoders=aac,ac3{channels:6}"), true, false, 0},
		{"Roku that lists nothing", roku, true, true, 0},
		{"Google TV", []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android", "X-Plex-Client-Capabilities", stereo, "X-Plex-Client-Profile-Extra", rokuMDEExtra(false)}, true, true, 0},
		{"Apple TV", []string{"X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS", "X-Plex-Client-Capabilities", stereo, "X-Plex-Client-Profile-Extra", rokuMDEExtra(false)}, true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			t.Cleanup(func() { _ = f.srv.Close() })
			live := &tuneCapsFixture{liveQualityRouteFixture: liveQualityRouteFixture{info: frontend.LiveTVSessionInfo{
				ID: "live-quality-fixture", Channel: frontend.LiveTVChannel{ID: "7", Name: "Fixture channel"}, StartedAt: fixedNow,
			}}}
			f.srv.setLiveTV(live)
			f.srv.setTestSubscription(true)
			headers := map[string]string{}
			for i := 0; i+1 < len(tc.headers); i += 2 {
				headers[tc.headers[i]] = tc.headers[i+1]
			}
			if tune := f.request(t, http.MethodPost, "/livetv/dvrs/1/channels/7/tune", headers); tune.Code != http.StatusOK {
				t.Fatalf("tune: %d %s", tune.Code, tune.Body.String())
			}
			if ac3, eac3 := slices.Contains(live.caps.AudioCodecs, "ac3"), slices.Contains(live.caps.AudioCodecs, "eac3"); ac3 != tc.ac3 || eac3 != tc.eac3 || !slices.Contains(live.caps.AudioCodecs, "aac") {
				t.Fatalf("tuned with %v", live.caps.AudioCodecs)
			}
			limit := 0
			for _, l := range live.caps.AudioLimits {
				if l.Codec == "aac" && l.Name == "audio.channels" && l.Type == "upperBound" && l.Value == 2 {
					limit = l.Value
				}
			}
			if limit != tc.aac {
				t.Fatalf("tuned with limits %v", live.caps.AudioLimits)
			}
		})
	}
}
