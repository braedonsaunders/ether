package livetv

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// An audio-only live source (a plugin library's direct radio stream) carries
// VideoCopy=false because there is no video stream to copy. LiveVideoEncoded
// must not report it as a video encode: clients would call a radio tune a
// video transcode while its audio plays.
func TestLiveVideoEncodedAudioOnlyRelayIsNotVideoEncoded(t *testing.T) {
	audioOnly := core.MediaInfo{Container: "mp3", Streams: []core.StreamInfo{
		{Index: 0, Type: "audio", Codec: "mp3", Channels: 2},
	}}
	video := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264"},
		{Index: 1, Type: "audio", Codec: "aac"},
	}}
	cases := []struct {
		name string
		info core.MediaInfo
		dec  core.Decision
		want bool
	}{
		{"audio_only_remux", audioOnly, core.Decision{Kind: core.DecisionRemux, VideoCopy: false, AudioCopy: true}, false},
		{"audio_only_audio_transcode", audioOnly, core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, AudioCopy: false}, false},
		{"video_encoded", video, core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, AudioCopy: false}, true},
		{"video_copy", video, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{}
			ss := &session{owned: &ownedLease{relay: &relayProducer{info: tc.info, dec: tc.dec}}}
			const id = "live-relay"
			s.mu.Lock()
			s.sessions = map[string]*session{id: ss}
			s.mu.Unlock()
			got, err := s.LiveVideoEncoded(id)
			if err != nil {
				t.Fatalf("LiveVideoEncoded: %v", err)
			}
			if got != tc.want {
				t.Fatalf("LiveVideoEncoded(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}
