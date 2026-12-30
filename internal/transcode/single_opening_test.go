package transcode

import (
	"github.com/braedonsaunders/ether/internal/core"
	"testing"
)

func TestSingleOpeningDecision(t *testing.T) {
	q := core.HLSRequest{Info: core.MediaInfo{BitrateKbps: 8000, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}},
		Decision: core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true},
		QualityVariants: []core.QualityVariant{
			{Rung: core.HLSRung{Width: 640, Height: 360, Bandwidth: 500000}, Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", BitrateKbps: 400}},
			{Rung: core.HLSRung{Width: 1280, Height: 720, Bandwidth: 1500000}, Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", BitrateKbps: 1200}},
		}}
	if d, ok := SingleOpeningDecision(q); !ok || !d.VideoCopy {
		t.Fatalf("lost negotiated copy: %+v", d)
	}
	q.VelaOpening = &core.VelaOpeningPolicy{SustainableKbps: 1600}
	if d, ok := SingleOpeningDecision(q); !ok || d.BitrateKbps != 1200 {
		t.Fatalf("measured choice: %+v", d)
	}
	q.AdaptiveMaxKbps = 600
	if d, ok := SingleOpeningDecision(q); !ok || d.BitrateKbps != 400 {
		t.Fatalf("capped choice: %+v", d)
	}
	q.AdaptiveMaxKbps = 300
	if d, ok := SingleOpeningDecision(q); ok {
		t.Fatalf("exceeded hard cap: %+v", d)
	}
}
