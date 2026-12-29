package remotetranscode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Each rule that keeps a request off remote encoders names itself, and the
// reason is empty exactly when SupportsRequest admits the request.
func TestUnsupportedReasonNamesTheRule(t *testing.T) {
	_, _, start := fixture(t)
	base := core.HLSRequest{Decision: start.Decision}
	if reason := UnsupportedReason(base, Supported()); reason != "" || !SupportsRequest(base, Supported()) {
		t.Fatalf("baseline request: reason %q, supported %v", reason, SupportsRequest(base, Supported()))
	}
	cases := []struct {
		want string
		edit func(*core.HLSRequest)
	}{
		{"audio filters", func(r *core.HLSRequest) { r.Decision.AudioFilters = []string{"loudnorm"} }},
		{"burned subtitles", func(r *core.HLSRequest) { r.Decision.BurnSubtitles = true }},
		{"local input", func(r *core.HLSRequest) { r.InputHeaders = map[string]string{"Authorization": "x"} }},
		{"live input", func(r *core.HLSRequest) { r.LiveInput = true }},
		{"copied timestamps", func(r *core.HLSRequest) { r.CopyTimestamps = true }},
		{"slate", func(r *core.HLSRequest) { r.SlateText = []string{"Starting"} }},
		{"session identity", func(r *core.HLSRequest) { r.ManifestSessionID = "m" }},
		{"external stream", func(r *core.HLSRequest) {
			r.Info.Streams = append(r.Info.Streams, core.StreamInfo{Type: "subtitle", External: true})
		}},
	}
	for _, tc := range cases {
		r := base
		r.Decision.AudioFilters = nil
		tc.edit(&r)
		got := UnsupportedReason(r, Supported())
		if got != tc.want {
			t.Errorf("%s: reason %q", tc.want, got)
		}
		if SupportsRequest(r, Supported()) {
			t.Errorf("%s: request still supported", tc.want)
		}
	}
}

func TestLongIndexOnlyBlocksCopiedVideo(t *testing.T) {
	_, _, start := fixture(t)
	r := core.HLSRequest{Decision: start.Decision}
	r.Info.Streams = []core.StreamInfo{{Type: "video", Codec: "hevc"}}
	for i := range 1025 {
		r.Info.Keyframes = append(r.Info.Keyframes, core.KeyframePoint{Time: time.Duration(i) * time.Second, Offset: int64(i)})
	}
	r.Decision.Kind, r.Decision.VideoCopy = core.DecisionTranscode, false
	if reason := UnsupportedReason(r, Supported()); reason != "" {
		t.Errorf("converted video: reason %q", reason)
	}
	r.Decision.Kind, r.Decision.VideoCopy = core.DecisionRemux, true
	if reason := UnsupportedReason(r, Supported()); reason != "keyframe index" {
		t.Errorf("copied video: reason %q", reason)
	}
}
