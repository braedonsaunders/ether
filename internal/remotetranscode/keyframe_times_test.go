package remotetranscode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A server that doesn't know a field refuses the whole message, so only one
// that says it takes keyframe times is sent them.
func TestKeyframeTimesGoOnlyToAWorkerThatTakesThem(t *testing.T) {
	req := core.HLSRequest{
		Info: core.MediaInfo{Container: "mkv", KeyframeTimes: []byte{1, 2}, Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264"}, {Index: 2, Type: "subtitle", Codec: "pgs"},
		}},
		Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", SubtitleStream: 2, BurnSubtitles: true},
	}
	if got := forWorker(req, Capabilities{}).Info.KeyframeTimes; got != nil {
		t.Errorf("an older worker is sent %v", got)
	}
	if got := forWorker(req, Capabilities{KeyframeTimes: true}).Info.KeyframeTimes; len(got) != 2 {
		t.Errorf("sent %v", got)
	}
	if len(req.Info.KeyframeTimes) != 2 {
		t.Error("the caller's request was changed")
	}
}
