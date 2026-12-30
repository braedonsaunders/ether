package transcode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDistributedPlanWritesASourceSubtitleIntoMatroska(t *testing.T) {
	m, req := distributedFixture()
	req.Info.Container = "mkv"
	req.Info.Streams = append(req.Info.Streams, core.StreamInfo{Index: 2, Type: "subtitle", Codec: "mov_text"})
	req.Decision.Container, req.Decision.SubtitleStream = ContainerMatroska, 2
	if !MuxedSourceSubtitle(req.Info, req.Decision, req.Protocol) {
		t.Fatal("embedded text track not recognised")
	}
	feat := m.hardware().feat
	feat.encoders["srt"], feat.decoders["mov_text"] = true, true
	if reason := m.DistributedRefusal(req); reason != "" {
		t.Fatalf("refused: %q", reason)
	}
	delete(feat.decoders, "mov_text")
	if m.SupportsDistributedRequest(req) {
		t.Fatal("admitted a subtitle this converter cannot read")
	}
	feat.decoders["mov_text"] = true
	delete(feat.encoders, "srt")
	if m.SupportsDistributedRequest(req) {
		t.Fatal("admitted a subtitle this converter cannot write")
	}
}
