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

func TestSourceSubtitleInMatroskaNeedsACapableWorker(t *testing.T) {
	_, _, start := fixture(t)
	base := core.HLSRequest{Decision: start.Decision}
	base.Info.Container = "mp4"
	base.Info.Streams = []core.StreamInfo{{Index: 0, Type: "video", Codec: "hevc"}, {Index: 2, Type: "subtitle", Codec: "mov_text"}}
	base.Decision.Kind, base.Decision.VideoCopy = core.DecisionTranscode, false
	base.Decision.Container, base.Decision.SubtitleStream = "mkv", 2
	capable := Supported()
	capable.MuxedSubtitles = true
	if reason := UnsupportedReason(base, capable); reason != "" {
		t.Fatalf("capable worker: reason %q", reason)
	}
	if reason := UnsupportedReason(base, Supported()); reason != "subtitle selection" {
		t.Errorf("older worker: reason %q", reason)
	}
	for name, edit := range map[string]func(*core.HLSRequest){
		"burned":         func(r *core.HLSRequest) { r.Decision.BurnSubtitles = true },
		"not Matroska":   func(r *core.HLSRequest) { r.Decision.Container = "mpegts" },
		"DASH":           func(r *core.HLSRequest) { r.Protocol = core.ProtocolDASH },
		"not a subtitle": func(r *core.HLSRequest) { r.Decision.SubtitleStream = 0 },
		"missing track":  func(r *core.HLSRequest) { r.Decision.SubtitleStream = 9 },
		"picture subtitle": func(r *core.HLSRequest) {
			r.Info.Streams = []core.StreamInfo{r.Info.Streams[0], {Index: 2, Type: "subtitle", Codec: "hdmv_pgs_subtitle"}}
		},
		"external subtitle": func(r *core.HLSRequest) {
			r.Info.Streams = []core.StreamInfo{r.Info.Streams[0], {Index: 2, Type: "subtitle", Codec: "subrip", External: true}}
		},
	} {
		r := base
		edit(&r)
		if UnsupportedReason(r, capable) == "" {
			t.Errorf("%s: accepted", name)
		}
	}
}
