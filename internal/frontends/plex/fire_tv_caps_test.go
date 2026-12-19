package plex

import (
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestFireTVAutoSourceBudgetDoesNotCapDelivery(t *testing.T) {
	caps := core.ClientCaps{Product: "Plex for Amazon FireTV", MaxHeight: 2160}
	p := playRequest{caps: caps, protocol: core.ProtocolHLS, opts: core.DecideOptions{DirectPlay: true, DirectStream: true}}
	if source := p.sourceSelectionCaps(); source.MaxBitrateKbps != 40_000 || source.MaxHeight != 2160 || p.caps.MaxBitrateKbps != 0 {
		t.Fatalf("Auto source = %+v, delivery bitrate = %d", source, p.caps.MaxBitrateKbps)
	}
	p.mediaIndex = 1
	if source := p.sourceSelectionCaps(); source.MaxBitrateKbps != 0 {
		t.Fatalf("explicit version inherited Auto budget: %+v", source)
	}
	p.mediaIndex = 0
	p.caps.NoVideoTranscode = true
	if source := p.sourceSelectionCaps(); source.MaxBitrateKbps != 0 {
		t.Fatalf("copy-only Auto inherited the bandwidth preference as a hard limit: %+v", source)
	}
}

func TestFireTVCubeOriginalQualityAddsNoDeliveryCap(t *testing.T) {
	cfg := config.Defaults(t.TempDir())
	f := newFixture(func(d *testServerDeps) {
		setDepsConfig(d, func() config.Config { return cfg })
	})
	defer f.srv.Close()
	for _, tc := range []struct {
		endpoint   string
		directPlay string
	}{
		{"decision", "1"},
		{"start.m3u8", "0"},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			pr := &Request{User: &ownerUser, ClientID: "fire-cube", Product: "Plex for Amazon FireTV", Platform: "Android", Model: "AFTR", Remote: true,
				ProfileExtra: "add-transcode-target(type=videoProfile&context=streaming&protocol=hls&container=mp4&videoCodec=h264,hevc&audioCodec=eac3)" +
					"+add-limitation(scope=videoTranscodeTarget&scopeName=h264,hevc&type=upperBound&name=video.width&value=3840)" +
					"+add-limitation(scope=videoTranscodeTarget&scopeName=h264,hevc&type=upperBound&name=video.height&value=2160)",
			}
			path := "/video/:/transcode/universal/" + tc.endpoint + "?path=/library/metadata/" + fightClub.Key.String() +
				"&protocol=hls&videoQuality=100&videoResolution=&directStream=1&directStreamAudio=1&directPlay=" + tc.directPlay
			r := httptest.NewRequest("GET", path, nil)
			p, err := f.srv.parsePlayRequest(r.WithContext(withRequest(r.Context(), pr)))
			if err != nil {
				t.Fatal(err)
			}
			if p.caps.MaxHeight != 2160 || p.caps.MaxBitrateKbps != 0 || p.opts.MaxHeight != 0 || p.opts.MaxBitrateKbps != 0 {
				t.Fatalf("Original quality set a delivery limit: caps=%+v options=%+v", p.caps, p.opts)
			}
			if p.opts.DirectPlay != (tc.directPlay == "1") || !p.opts.DirectStream {
				t.Fatalf("loader flags changed during parsing: %+v", p.opts)
			}
		})
	}
}

func TestFireTV4KMaxModelDoesNotUsePhoneHeight(t *testing.T) {
	quality := config.Quality{Default: "4K", Profiles: []core.QualityProfile{{Name: "4K", MaxHeight: 2160, AllowHDR: true, AllowDolbyVision: true}}}
	for _, model := range []string{"AFTKA", "AFTKRT", "AFTKM", "AFTMA08C15", "AFTR", "AFTGAZL"} {
		for _, header := range []string{"X-Plex-Device", "X-Plex-Model"} {
			t.Run(model+"/"+header, func(t *testing.T) {
				r := httptest.NewRequest("GET", "/library/metadata/1", nil)
				r.Header.Set("X-Plex-Product", "Plex for Android")
				r.Header.Set("X-Plex-Platform", "Android")
				r.Header.Set(header, model)
				caps := ParseRequest(r).ClientCaps(0)
				p := resolver.SelectProfile(quality, caps, nil)
				if caps.MaxHeight != 2160 || !caps.HDR10 || caps.DolbyVision {
					t.Fatalf("4K Fire TV delivery caps = %+v, want 2160p HDR10", caps)
				}
				if p.MaxHeight != 2160 || !p.AllowHDR || !p.AllowDolbyVision {
					t.Fatalf("4K source profile lost configured formats: %+v", p)
				}
				r.Header.Set("X-Plex-Client-Profile-Extra", "add-limitation(scope=videoCodec&scopeName=hevc&type=upperBound&name=video.height&value=1080)+add-limitation(scope=videoCodec&scopeName=hevc&type=upperBound&name=video.bitDepth&value=8)")
				limited := ParseRequest(r).ClientCaps(0)
				if limited.MaxHeight != 2160 || limited.VideoMaxHeights["hevc"] != 1080 || limited.HDR10 {
					t.Fatalf("explicit codec constraints lost: %+v", limited)
				}
				r.Header.Set("X-Plex-Client-Profile-Extra", "add-limitation(scope=videoCodec&scopeName=*&type=upperBound&name=video.height&value=1080)+add-limitation(scope=videoCodec&scopeName=hevc&type=upperBound&name=video.bitDepth&value=8)")
				limitedAll := ParseRequest(r).ClientCaps(0)
				if limitedAll.MaxHeight != 1080 || limitedAll.HDR10 {
					t.Fatalf("explicit wildcard constraints lost: %+v", limitedAll)
				}
				r.Header.Del("X-Plex-Client-Profile-Extra")
				r.Header.Set("X-Plex-Client-Capabilities", "videoDecoders=h264{resolution:720}")
				if legacy := ParseRequest(r).ClientCaps(8000); legacy.MaxHeight != 2160 || legacy.VideoMaxHeights["h264"] != 720 || legacy.MaxBitrateKbps != 8000 {
					t.Fatalf("legacy/remote limits lost: %+v", legacy)
				}
				caps.Remote = true
				applyDecisionQuery(&caps, url.Values{"videoResolution": {"1280x720"}, "maxVideoBitrate": {"3000"}})
				if caps.MaxHeight != 720 || caps.MaxBitrateKbps != 3000 {
					t.Fatalf("quality constraints lost: %+v", caps)
				}
			})
		}
	}
}

func TestFireTVModelRecognitionDoesNotPromoteHDOrFriendlyNames(t *testing.T) {
	for _, model := range []string{"AFTSS", "AFTSSS", "AFTKA002", "AFTKRT-new", "Pixel 8", ""} {
		pr := Request{Product: "Plex for Android", Platform: "Android", Device: model, Model: model, DeviceName: "Fire TV Stick 4K Max"}
		if c := pr.ClientCaps(0); c.MaxHeight != 1080 || c.HDR10 || c.DolbyVision {
			t.Fatalf("unverified model %q promoted: %+v", model, c)
		}
	}
}

func TestFireTVAV1DirectPlayDecision(t *testing.T) {
	av1Media := core.MediaInfo{
		Container:   "mkv",
		BitrateKbps: 16000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "av1", Width: 3840, Height: 2160, BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020"},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: "eng"},
		},
	}
	hevcMedia := core.MediaInfo{
		Container:   "mkv",
		BitrateKbps: 16000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020"},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: "eng"},
		},
	}
	opts := core.DecideOptions{Protocol: core.ProtocolHLS, DirectPlay: true, DirectStream: true, AudioStream: 1, SubtitleStream: -1}

	for _, tc := range []struct {
		product, device string
		wantAV1Direct   bool
	}{
		{"Plezy", "AFTR", false},
		{"Plex for Android (TV)", "AFTR", false},
		{"Plex for Android (TV)", "AFTMM", false},
		{"Plex for Android (TV)", "AFTSS", false},
		{"Plezy", "AFTGAZL", true},
		{"Plezy", "AFTKM", true},
		{"Plezy", "AFTMA08C15", true},
		{"Plex for Android", "AFTKRT", true},
	} {
		t.Run(tc.product+"/"+tc.device, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/video/:/transcode/universal/decision", nil)
			r.Header.Set("X-Plex-Product", tc.product)
			r.Header.Set("X-Plex-Platform", "Android")
			r.Header.Set("X-Plex-Device", tc.device)
			caps := ParseRequest(r).ClientCaps(0)

			if slices.Contains(caps.VideoCodecs, "av1") != tc.wantAV1Direct {
				t.Fatalf("caps.VideoCodecs = %v, want av1=%v", caps.VideoCodecs, tc.wantAV1Direct)
			}
			dAV1 := transcode.Decide(av1Media, caps, opts, transcode.Policy{})
			if tc.wantAV1Direct {
				if dAV1.Kind != core.DecisionDirectPlay {
					t.Fatalf("AV1 decision = %s (%s), want direct play", dAV1.Kind, dAV1.Reason)
				}
			} else {
				if dAV1.Kind != core.DecisionTranscode || dAV1.VideoCopy {
					t.Fatalf("AV1 decision = %+v, want video transcode", dAV1)
				}
			}
			if tc.device != "AFTSS" {
				dHEVC := transcode.Decide(hevcMedia, caps, opts, transcode.Policy{})
				if dHEVC.Kind != core.DecisionDirectPlay {
					t.Fatalf("4K HEVC decision = %s (%s), want direct play", dHEVC.Kind, dHEVC.Reason)
				}
			}
		})
	}
}
