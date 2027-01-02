package sessions

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
)

// Jellyfin Web in Chrome refuses interlaced H.264 and HEVC.
const chromeInterlaceProfile = `{
	"DirectPlayProfiles": [{"Type": "Video", "Container": "mp4,m4v", "VideoCodec": "h264,hevc,vp9,av1", "AudioCodec": "aac,mp3,opus,flac"}],
	"TranscodingProfiles": [
		{"Type": "Video", "Container": "mp4", "Protocol": "hls", "Context": "Streaming", "VideoCodec": "av1,hevc,h264,vp9", "AudioCodec": "aac,mp2,opus,flac", "MaxAudioChannels": "2", "MinSegments": "2", "BreakOnNonKeyFrames": true},
		{"Type": "Video", "Container": "ts", "Protocol": "hls", "Context": "Streaming", "VideoCodec": "h264", "AudioCodec": "aac,mp3,mp2", "MaxAudioChannels": "2", "MinSegments": "2", "BreakOnNonKeyFrames": true}
	],
	"CodecProfiles": [
		{"Type": "Video", "Codec": "h264", "Conditions": [
			{"Condition": "EqualsAny", "Property": "VideoProfile", "Value": "high|main|baseline|constrained baseline|high 10", "IsRequired": false},
			{"Condition": "EqualsAny", "Property": "VideoRangeType", "Value": "SDR", "IsRequired": false},
			{"Condition": "LessThanEqual", "Property": "VideoLevel", "Value": "52", "IsRequired": false},
			{"Condition": "NotEquals", "Property": "IsInterlaced", "Value": "true", "IsRequired": false}
		]},
		{"Type": "Video", "Codec": "hevc", "Conditions": [
			{"Condition": "EqualsAny", "Property": "VideoProfile", "Value": "main|main 10", "IsRequired": false},
			{"Condition": "NotEquals", "Property": "IsInterlaced", "Value": "true", "IsRequired": false}
		]}
	]
}`

// An encoder writes full pictures, so a converted interlaced film satisfies a
// client that refuses interlaced ones.
func TestInterlacedFilmIsConvertedForAClientThatRefusesInterlaced(t *testing.T) {
	var profile caps.DeviceProfile
	if err := json.Unmarshal([]byte(chromeInterlaceProfile), &profile); err != nil {
		t.Fatal(err)
	}
	client, err := (caps.Builder{}).Build(context.Background(), caps.DeviceInfo{Product: "Jellyfin Web", Platform: "Chrome", Device: "Chrome"}, profile, nil, "Mozilla/5.0 Chrome/140")
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	for _, video := range []core.StreamInfo{
		{Codec: "h264", Width: 1920, Height: 1080, FrameRate: 29.97, Interlaced: true, FieldOrder: "tt", ProbedInterlaced: &yes},
		{Codec: "h264", Width: 1920, Height: 1080, FrameRate: 25, Interlaced: true},
		{Codec: "mpeg2video", Width: 720, Height: 576, FrameRate: 25, Interlaced: true, FieldOrder: "tt"},
	} {
		video.Type, video.Profile, video.Level, video.BitDepth, video.PixelFormat = "video", "High", 41, 8, "yuv420p"
		info := core.MediaInfo{Container: "mkv", BitrateKbps: 30000, Streams: []core.StreamInfo{video, {Index: 1, Type: "audio", Codec: "flac", Channels: 2, SampleRate: 48000}}}
		broker := &Broker{deps: BrokerDeps{SurfacePolicy: testSessionPolicy, Transcoder: profileTranscoder{}}}
		req := frontend.PlanRequest{Protocol: "jellyfin", Caps: client, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: 1, SubtitleStream: -1}}}
		d, err := broker.decideProfile(&core.PlaySession{Info: info}, req)
		if err != nil || d.VideoCopy || d.VideoCodec == "" {
			t.Errorf("%s %s: %+v, %v", video.Codec, video.FieldOrder, d, err)
		}
	}
}
