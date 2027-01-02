package transcode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A copied audio track never costs the picture a step that fits the limit (#2209).
func TestCopiedAudioNeverCostsAPictureStep(t *testing.T) {
	film := func(video core.StreamInfo, bitrate int) core.MediaInfo {
		return core.MediaInfo{Container: "mkv", BitrateKbps: bitrate, Streams: []core.StreamInfo{
			video,
			{Index: 1, Type: "audio", Codec: "dts", Channels: 6, BitrateKbps: 3576},
			{Index: 2, Type: "subtitle", Codec: "pgs", BitrateKbps: 41},
		}}
	}
	remux1080 := core.StreamInfo{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, BitrateKbps: 24841}
	caps := core.ClientCaps{Product: "Plex for Amazon FireTV", Platform: "Android", Remote: true,
		VideoCodecs: []string{"h264"}, AudioCodecs: []string{"dts", "aac"}, HLSContainers: []string{ContainerMatroska}}
	decide := func(info core.MediaInfo, caps core.ClientCaps, limit, height, subtitle int) core.Decision {
		return Decide(info, caps, core.DecideOptions{Protocol: core.ProtocolHLS, DirectStream: true, MaxHeight: height,
			MaxBitrateKbps: limit, AudioStream: 1, SubtitleStream: subtitle}, Policy{})
	}

	t.Run("the reported limits", func(t *testing.T) {
		info := film(remux1080, 29299)
		for _, limit := range []int{2999, 3000, 3775, 3776, 4000} {
			for _, subtitle := range []int{2, -1} {
				d := decide(info, caps, limit, 720, subtitle)
				if d.MaxHeight != 720 || d.AudioCopy || d.AudioCodec != "aac" || d.AudioChannels != 6 || d.BitrateKbps > limit {
					t.Errorf("limit %d, subtitle %d: %dp, audio %s %dch copy=%t at %d kbps: %s",
						limit, subtitle, d.MaxHeight, d.AudioCodec, d.AudioChannels, d.AudioCopy, d.BitrateKbps, d.Reason)
				}
			}
		}
	})

	t.Run("a higher limit never gives a lower picture", func(t *testing.T) {
		info := film(remux1080, 29299)
		aacOnly := caps
		aacOnly.AudioCodecs = []string{"aac"}
		last, copied := 0, false
		for limit := 1000; limit <= 20000; limit++ {
			d, converted := decide(info, caps, limit, 0, -1), decide(info, aacOnly, limit, 0, -1)
			if d.MaxHeight < last {
				t.Fatalf("limit %d: %dp after %dp: %s", limit, d.MaxHeight, last, d.Reason)
			}
			if d.MaxHeight < converted.MaxHeight {
				t.Fatalf("limit %d: %dp, %dp with the audio converted: %s", limit, d.MaxHeight, converted.MaxHeight, d.Reason)
			}
			last, copied = d.MaxHeight, d.AudioCopy
		}
		// Where the whole track fits beside the best picture, it is kept.
		if last != 1080 || !copied {
			t.Fatalf("at the highest limit: %dp, audio copied %t", last, copied)
		}
	})

	t.Run("the video is copied when only the audio is too much", func(t *testing.T) {
		small := core.StreamInfo{Index: 0, Type: "video", Codec: "h264", Width: 1280, Height: 720, BitrateKbps: 3000}
		info := film(small, 6617)
		for _, limit := range []int{3384, 4000, 6000, 6575} {
			d := decide(info, caps, limit, 720, -1)
			if !d.VideoCopy || d.AudioCopy || d.AudioCodec != "aac" || d.BitrateKbps > limit {
				t.Errorf("limit %d: video copy=%t, audio %s copy=%t at %d kbps: %s", limit, d.VideoCopy, d.AudioCodec, d.AudioCopy, d.BitrateKbps, d.Reason)
			}
		}
		if d := decide(info, caps, 6576, 720, -1); !d.VideoCopy || !d.AudioCopy {
			t.Errorf("everything fits: %s", d.Reason)
		}
		if d := decide(info, caps, 3383, 720, -1); d.VideoCopy {
			t.Errorf("nothing but a re-encode fits: %s", d.Reason)
		}
	})

	t.Run("a client that plays only the copied codec keeps it while there is a picture", func(t *testing.T) {
		dtsOnly := caps
		dtsOnly.AudioCodecs = []string{"dts"}
		if d := decide(film(remux1080, 29299), dtsOnly, 4000, 720, -1); !d.AudioCopy {
			t.Errorf("converted to a codec the client did not list: %s", d.Reason)
		}
	})
}
