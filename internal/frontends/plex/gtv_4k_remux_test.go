package plex

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// The Google TV Streamer's Plex for Android (TV) 2026.24 request, as the lab
// logged it on beta 9: a Matroska HLS target that lists PGS, HEVC up to
// 4096x2304 at 10 bits, and Dolby audio without TrueHD.
var gtvStreamerHeaders = []string{
	"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android", "X-Plex-Platform-Version", "14",
	"X-Plex-Device", "Google TV Streamer", "X-Plex-Model", "kirkwood", "X-Plex-Version", "2026.24.0",
}

const gtvStreamerProfileExtra = "add-transcode-target(type=videoProfile&context=all&protocol=hls&container=mkv&videoCodec=h264,hevc,vp8,vp9&audioCodec=aac,pcm,mp3,ac3,dca,eac3&subtitleCodec=ass,ssa,pgs,srt,smi,dvd_subtitle,mov_text,eia_608,eia_708,vobsub,vtt,webvtt,text,ttxt,tx3g)" +
	"+add-limitation(scope=videoTranscodeTarget&scopeName=hevc&scopeType=videoCodec&context=all&protocol=hls&type=upperBound&name=video.width&value=4096)" +
	"+add-limitation(scope=videoTranscodeTarget&scopeName=hevc&scopeType=videoCodec&context=all&protocol=hls&type=upperBound&name=video.height&value=2304)" +
	"+add-limitation(scope=videoTranscodeTarget&scopeName=h264&scopeType=videoCodec&context=all&protocol=hls&type=upperBound&name=video.bitDepth&value=10)" +
	"+add-limitation(scope=videoTranscodeTarget&scopeName=h264&scopeType=videoCodec&context=all&protocol=hls&type=upperBound&name=video.width&value=4096)" +
	"+add-limitation(scope=videoTranscodeTarget&scopeName=h264&scopeType=videoCodec&context=all&protocol=hls&type=upperBound&name=video.height&value=2304)" +
	"+add-limitation(scope=videoTranscodeTarget&scopeName=hevc&scopeType=videoCodec&context=all&protocol=hls&type=upperBound&name=video.bitDepth&value=10)"

// The Martian UHD remux: HEVC Main 10 HDR10, TrueHD Atmos 7.1 and a forced
// English PGS track among the image subtitles.
func martianUHDRemuxInfo() core.MediaInfo {
	return core.MediaInfo{Container: "mkv", Duration: 141*time.Minute + 12*time.Second, BitrateKbps: 42700, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", Width: 3840, Height: 2160, BitDepth: 10, PixelFormat: "yuv420p10le",
			ColorPrimaries: "bt2020", ColorTransfer: "smpte2084", ColorSpace: "bt2020nc", FrameRate: 23.976, Default: true},
		{Index: 1, Type: "audio", Codec: "truehd", Language: "en", Channels: 8, ChannelLayout: "7.1", Title: "TrueHD Atmos 7.1", Default: true},
		{Index: 2, Type: "audio", Codec: "ac3", Language: "en", Channels: 6, ChannelLayout: "5.1(side)"},
		{Index: 3, Type: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "en"},
		{Index: 4, Type: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "en", Title: "English (Forced)", Forced: true},
		{Index: 5, Type: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "fr"},
	}}
}

type gtvDecider struct{ *fakeTranscoder }

func (d gtvDecider) Decide(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions) core.Decision {
	return transcode.Decide(info, caps, opts, transcode.Policy{})
}

// TestGoogleTVStreamerUHDRemuxDirectStreams replays the lab's Google TV
// Streamer play of a 4K HDR10 TrueHD remux with a forced PGS subtitle and a
// resume point. The app declares PGS in its Matroska HLS target, so the
// video is copied, the forced track rides in the segments and only the
// TrueHD audio is converted. The encoder starts once, at the resume point.
func TestGoogleTVStreamerUHDRemuxDirectStreams(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.setTranscoder(gtvDecider{f.trans})
	f.playback.info = martianUHDRemuxInfo()
	f.state.set(ownerUser.ID, core.WatchStatus{Key: fightClub.Key, ViewOffset: 5*time.Minute + 12*time.Second})
	key := fightClub.Key.String()
	hdr := append(append([]string(nil), gtvStreamerHeaders...), "X-Plex-Client-Profile-Extra", gtvStreamerProfileExtra)
	forced := ""
	for _, tag := range subtitleTags(f.get(t, "/library/metadata/"+key, hdr...).Body.String()) {
		if streamAttr(tag, "index") == "4" {
			forced = streamAttr(tag, "id")
		}
	}
	if forced == "" {
		t.Fatal("forced PGS track missing from metadata")
	}
	q := url.Values{"path": {"/library/metadata/" + key}, "protocol": {"hls"}, "directPlay": {"0"}, "directStream": {"1"}, "hasMDE": {"1"},
		"mediaIndex": {"0"}, "partIndex": {"0"}, "videoQuality": {"100"}, "subtitles": {"auto"}, "subtitleStreamID": {forced}, "session": {"gtv-martian"}}
	rec := f.get(t, "/video/:/transcode/universal/decision?"+q.Encode(), hdr...)
	if rec.Code != http.StatusOK {
		t.Fatalf("decision: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	row := selectedTag(subtitleTags(body))
	if streamAttr(row, "index") != "4" || streamAttr(row, "burn") == "1" || streamAttr(row, "decision") == "burn" {
		t.Errorf("forced PGS row: %s", row)
	}
	if !strings.Contains(body, `videoDecision="copy"`) && !strings.Contains(body, `decision="copy"`) {
		t.Errorf("video is not copied:\n%s", body)
	}
	rec = f.get(t, "/video/:/transcode/universal/start.m3u8?"+q.Encode(), hdr...)
	if rec.Code != http.StatusOK {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	hs := f.trans.sessions["gtv-martian"]
	if hs == nil {
		t.Fatal("no encoder")
	}
	d := hs.req.Decision
	t.Logf("decision: kind=%s videoCopy=%t audioCopy=%t audio=%s/%d container=%s burn=%t subtitle=%d reason=%q",
		d.Kind, d.VideoCopy, d.AudioCopy, d.AudioCodec, d.AudioChannels, d.Container, d.BurnSubtitles, d.SubtitleStream, d.Reason)
	if !d.VideoCopy || d.BurnSubtitles || d.AudioCopy || d.Container != transcode.ContainerMatroska || d.SubtitleStream != 4 {
		t.Errorf("want 4K HDR10 video copy, forced PGS muxed, audio converted: %+v", d)
	}
	if hs.req.StartOffset != 0 || hs.req.ResumeHint != 5*time.Minute+12*time.Second {
		t.Errorf("start offset %v, resume hint %v: want 0 and 5m12s", hs.req.StartOffset, hs.req.ResumeHint)
	}
}

// TestPlexHLSEncodeStartsAtResumePoint covers a real video conversion with
// the same request shape: the client resumes by requesting the resume
// segment of a full-timeline playlist, so the encoder starts there instead
// of encoding from zero and restarting.
func TestPlexHLSEncodeStartsAtResumePoint(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		want        time.Duration
	}{
		{name: "omitted", want: 5*time.Minute + 12*time.Second},
		{name: "explicit-zero", extra: "&offset=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			f.trans.decision = core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", AudioCodec: "eac3", Container: "mkv"}
			f.playback.info = martianUHDRemuxInfo()
			f.state.set(ownerUser.ID, core.WatchStatus{Key: fightClub.Key, ViewOffset: 5*time.Minute + 12*time.Second})
			hdr := append(append([]string(nil), gtvStreamerHeaders...), "X-Plex-Client-Profile-Extra", gtvStreamerProfileExtra)
			q := "path=/library/metadata/" + fightClub.Key.String() + "&protocol=hls&directPlay=0&directStream=1&hasMDE=1&session=gtv-encode&videoQuality=100"
			f.get(t, "/video/:/transcode/universal/decision?"+q+tc.extra, hdr...)
			if rec := f.get(t, "/video/:/transcode/universal/start.m3u8?"+q+tc.extra, hdr...); rec.Code != http.StatusOK {
				t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
			}
			hs := f.trans.sessions["gtv-encode"]
			if hs == nil {
				t.Fatal("no encoder")
			}
			if hs.req.StartOffset != 0 || hs.req.FirstSegmentAt != tc.want || hs.req.ResumeHint != 0 {
				t.Fatalf("StartOffset=%v FirstSegmentAt=%v ResumeHint=%v, want 0/%v/0", hs.req.StartOffset, hs.req.FirstSegmentAt, hs.req.ResumeHint, tc.want)
			}
		})
	}
}
