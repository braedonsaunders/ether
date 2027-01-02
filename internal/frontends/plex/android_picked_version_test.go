package plex

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Plex for Android asks for the conversion of every version the
// viewer picks, because the list shows no picture facts for it. A file the
// device can show is copied all the same. Auto and other apps keep their answer.
func TestAndroidPickedVersionIsNotConvertedForNothing(t *testing.T) {
	for _, tc := range []struct {
		name, product, index string
		copies               bool
	}{
		{"a picked version", "Plex for Android (TV)", "2", true},
		{"a picked version on a phone", "Plex for Android (Mobile)", "2", true},
		{"Auto", "Plex for Android (TV)", "0", false},
		{"another app", "Plex for Roku", "2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _ := configuredVariantFixture(t)
			hdr := []string{"X-Plex-Product", tc.product, "X-Plex-Platform", "Android", "Accept", "application/json"}
			if media := configuredResponseMedia(t, f.get(t, "/library/metadata/"+fightClub.Key.String(), hdr...), fightClub.Key); len(media) != 3 {
				t.Fatalf("the title lists %d versions, want 3", len(media))
			}
			q := url.Values{"path": {"/library/metadata/" + fightClub.Key.String()}, "mediaIndex": {tc.index}, "partIndex": {"0"},
				"protocol": {"hls"}, "hasMDE": {"1"}, "directPlay": {"0"}, "directStream": {"0"}, "session": {"picked"}}
			if rec := f.get(t, "/video/:/transcode/universal/decision?"+q.Encode(), hdr...); rec.Code != http.StatusOK {
				t.Fatalf("decision HTTP %d: %s", rec.Code, rec.Body.String())
			}
			tr := f.srv.transcoder().(*fakeTranscoder)
			tr.mu.Lock()
			opts := tr.lastOpts
			tr.mu.Unlock()
			if opts.DirectStream != tc.copies || opts.DirectPlay {
				t.Errorf("direct stream = %t and direct play = %t, want %t and false", opts.DirectStream, opts.DirectPlay, tc.copies)
			}
		})
	}
}

// The copy still has to fit what the device decodes and what the request limits.
func TestAndroidPickedVersionKeepsItsLimits(t *testing.T) {
	// The app names its formats in every request (Plex 2026.24.1).
	extra := ""
	for _, protocol := range []string{"hls", "http", "dash"} {
		extra += "+add-transcode-target(type=videoProfile&context=all&protocol=" + protocol + "&container=mkv&videoCodec=h264,hevc,vp9,av1&audioCodec=aac,mp3,ac3,eac3)"
	}
	picked := core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjEwODAsIm4iOjF9"
	for _, tc := range []struct {
		name, codec string
		limit       int
		copies      bool
	}{
		{"H.264", "h264", 0, true},
		{"HEVC", "hevc", 0, true},
		{"a codec the device lacks", "av1", 0, false},
		{"over the chosen bitrate", "h264", 4000, false},
	} {
		for _, protocol := range []string{core.ProtocolHLS, core.ProtocolHTTP, core.ProtocolDASH} {
			for _, client := range []struct{ product, profile string }{
				{"Plex for Android (TV)", "Android"}, {"Plex for Android (TV)", ""}, {"Plex for Android (Mobile)", "Android"}, {"Plex for Android (Mobile)", ""},
			} {
				t.Run(tc.name+"/"+protocol+"/"+client.product+"/"+client.profile, func(t *testing.T) {
					f := newFixture()
					defer f.srv.Close()
					info := core.MediaInfo{Container: "mkv", BitrateKbps: 9000, Streams: []core.StreamInfo{
						{Index: 0, Type: "video", Codec: tc.codec, Width: 1920, Height: 1080, BitrateKbps: 8500},
						{Index: 1, Type: "audio", Codec: "ac3", Channels: 6},
					}}
					pr := &Request{Product: client.product, Platform: "Android", ProfileName: client.profile, ProfileExtra: extra[1:], User: &ownerUser}
					p := playRequest{key: fightClub.Key, protocol: protocol, mde: true, variantRelease: picked,
						caps: core.ClientCaps{Platform: "Android", Containers: []string{"mkv", "mp4"}, VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"}, MaxBitrateKbps: tc.limit},
						opts: core.DecideOptions{AudioStream: -1, SubtitleStream: -1, Protocol: protocol, MaxBitrateKbps: tc.limit}}
					if err := f.srv.applyDeviceProfile(pr, &fightClub, &core.PlaySession{Info: info}, &p); err != nil {
						t.Fatal(err)
					}
					d := transcode.Decide(info, p.caps, p.opts, transcode.Policy{})
					if d.VideoCopy != tc.copies {
						t.Errorf("video copy = %t, want %t: %+v", d.VideoCopy, tc.copies, d)
					}
				})
			}
		}
	}
}
