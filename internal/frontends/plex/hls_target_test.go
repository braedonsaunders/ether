package plex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestEnhancedPlayerHLSTargetSurvivesDecision(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.setTranscoder(realDecideTranscoder{fakeTranscoder: f.trans})
	pr := &Request{User: &ownerUser, ClientID: "enhanced-player", Product: "Plex for Apple TV", Platform: "tvOS", ProfileExtra: "add-transcode-target(type=videoProfile&context=all&protocol=hls&container=mkv&videoCodec=h264,hevc&audioCodec=aac,eac3)"}
	caps := pr.ClientCaps(0)
	if len(caps.HLSContainers) != 1 || caps.HLSContainers[0] != "mkv" {
		t.Fatalf("explicit target was discarded: %+v", caps)
	}
	ps, err := f.playback.Prepare(context.Background(), &ownerUser, fightClub.Key, caps)
	if err != nil {
		t.Fatal(err)
	}
	ps.Resolution = &core.Resolution{Release: core.Release{ID: "on-demand"}}
	p := playRequest{key: fightClub.Key, caps: caps, mde: true, sessionID: "enhanced", protocol: "hls", opts: core.DecideOptions{DirectStream: true}} // the original is off
	title, session, d, err := f.srv.prepare(context.Background(), pr, &p)
	if err != nil {
		t.Fatal(err)
	}
	if d.Kind != core.DecisionRemux || d.Container != transcode.ContainerMatroska || !d.VideoCopy || !d.AudioCopy {
		t.Fatalf("explicit Matroska remux target lost: %+v", d)
	}
	m := f.srv.decisionMedia(title, session, d, p, &ownerUser, "")
	if m.Container != "mkv" || m.Part[0].Container != "mkv" || m.Protocol != "hls" {
		t.Fatalf("decision metadata disagrees with output: %+v", m)
	}
	// Direct-play support for MKV does not opt native AVPlayer into custom
	// segmented Matroska. Only the explicit HLS target can do that.
	pr.ProfileExtra = "add-direct-play-profile(type=videoProfile&container=mkv&videoCodec=hevc&audioCodec=eac3)"
	if got := pr.ClientCaps(0).HLSContainers; len(got) != 0 {
		t.Fatalf("direct-play format leaked into HLS: %v", got)
	}
}

// Plex for Apple TV allows the original and names the container it takes when a film has to
// be repackaged. A film it can play goes out as it is, from wherever it comes (#2026). One
// whose sound it can't take is repackaged into that container with its own picture, 4K too,
// also when the start that follows no longer names the original.
func TestAppleTVPlaysTheOriginal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		release  core.Release
		audio    string
		original bool
	}{
		{"own file", core.Release{ID: "local:film", Name: "Film.1999.2160p.mkv"}, "eac3", true},
		{"entry of an own folder that names a stream", core.Release{ID: "local:film", Name: "Film.1999.strm"}, "eac3", true},
		{"film from Usenet", core.Release{ID: "on-demand", Protocol: core.ProtocolUsenet}, "eac3", true},
		{"film from debrid", core.Release{ID: "on-demand", Protocol: core.ProtocolTorrent}, "eac3", true},
		{"film from Usenet with DTS", core.Release{ID: "on-demand", Protocol: core.ProtocolUsenet}, "dts", false},
		{"own file with DTS", core.Release{ID: "local:film", Name: "Film.1999.2160p.mkv"}, "dts", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			f.srv.setTranscoder(realDecideTranscoder{fakeTranscoder: f.trans})
			f.playback.info = core.MediaInfo{Container: "mkv", Duration: time.Hour, Size: 9_000_000_000, BitrateKbps: 20000, Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, FrameRate: 23.976, BitDepth: 10, BitrateKbps: 19000},
				{Index: 1, Type: "audio", Codec: tc.audio, Language: "en", Channels: 6, SampleRate: 48000, Default: true, BitrateKbps: 640},
			}}
			f.playback.resolution = &core.Resolution{Title: fightClub.Key, Release: tc.release, HealthVerified: true}
			headers := map[string]string{
				"Accept": "application/json", "X-Plex-Token": ownerToken, "X-Plex-Client-Identifier": "apple-tv", "X-Plex-Session-Identifier": "apple-play",
				"X-Plex-Product": "Plex for Apple TV", "X-Plex-Version": "2027.0.0", "X-Plex-Platform": "tvOS", "X-Plex-Platform-Version": "27.4", "X-Plex-Device": "Apple TV",
				"X-Plex-Client-Profile-Extra": "add-direct-play-profile(type=videoProfile&container=mkv,mp4&videoCodec=h264,hevc&audioCodec=aac,ac3,eac3)+" +
					"add-transcode-target(type=videoProfile&context=streaming&protocol=hls&container=mkv&videoCodec=h264,hevc&audioCodec=aac,eac3)",
			}
			ask := func(path, direct string) *httptest.ResponseRecorder {
				rec := f.request(t, http.MethodGet, "/video/:/transcode/universal/"+path+"?path=/library/metadata/"+fightClub.Key.String()+
					"&protocol=hls&hasMDE=1&directPlay="+direct+"&directStream=1&directStreamAudio=1&session=atv", headers)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: HTTP %d %s", path, rec.Code, rec.Body)
				}
				return rec
			}
			answer := decodeJSON(t, ask("decision", "1"))
			code, _ := answer["mdeDecisionCode"].(float64)
			if original := int(code) == codeDirectPlayOK; original != tc.original {
				t.Fatalf("original = %v, want %v", original, tc.original)
			}
			if tc.original {
				return
			}
			for i := range 2 { // the app's loader asks again
				ask("start.m3u8", "0")
				entry, ok := f.srv.transcodes.get("atv")
				if !ok || !entry.decision.VideoCopy || entry.decision.AudioCopy || entry.decision.Container != transcode.ContainerMatroska {
					t.Fatalf("start %d: %+v", i+1, entry.decision)
				}
			}
		})
	}
}

func TestMatroskaTextSubtitleIsInBand(t *testing.T) {
	st := model.Stream{StreamType: 3, Codec: "srt", Selected: model.Ptr(true), ID: 42, Key: "/library/streams/42", Format: "srt"}
	src := core.StreamInfo{Type: "subtitle", Codec: "subrip"}
	mkv := core.Decision{Kind: core.DecisionTranscode, Container: transcode.ContainerMatroska}
	got, keep := applyStreamDecision(st, src, mkv, true, true, false, "auto", false)
	// PMS 1.42 names the copied track's format (recorded PMS 1.42.2 capture).
	if !keep || got.Location != "segments-av" || got.Key != "" || got.Format != "srt" || got.Decision != "copy" {
		t.Fatalf("matroska text track: %+v", got)
	}
	ts := core.Decision{Kind: core.DecisionTranscode, Container: transcode.ContainerMPEGTS}
	got, _ = applyStreamDecision(st, src, ts, true, true, false, "auto", false)
	if got.Location != "sidecar" || got.Key != "/library/streams/42" || got.Format != "srt" {
		t.Fatalf("mpegts sidecar changed: %+v", got)
	}
}
