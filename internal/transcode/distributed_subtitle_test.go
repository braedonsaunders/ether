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

func TestDistributedPlanDrawsSubtitlesOfTheFilmsOwnFile(t *testing.T) {
	m, req := distributedFixture()
	req.Info.Streams = append(req.Info.Streams,
		core.StreamInfo{Index: 2, Type: "subtitle", Codec: "hdmv_pgs_subtitle"},
		core.StreamInfo{Index: 3, Type: "subtitle", Codec: "subrip"},
		core.StreamInfo{Index: 4, Type: "subtitle", Codec: "subrip", External: true, ExternalURL: "/films/film.srt"})
	feat := m.hardware().feat
	feat.filters["overlay"], feat.filters["subtitles"], feat.filters["setpts"] = true, true, true
	feat.filters["null"] = true
	feat.decoders["pgssub"], feat.muxers["srt"] = true, true
	req.Decision.Kind, req.Decision.VideoCopy, req.Decision.VideoCodec = core.DecisionTranscode, false, "h264"

	// The file beside the film is not read unless it was chosen, and the
	// caller's own list of tracks stays as it was.
	if reason := m.DistributedRefusal(req); reason != "" {
		t.Fatalf("a film with an unused sidecar refused: %q", reason)
	}
	if len(req.Info.Streams) != 5 {
		t.Fatalf("the request lost a track: %v", req.Info.Streams)
	}
	req.Decision.BurnSubtitles = true
	for track, needs := range map[int]func() map[string]bool{2: func() map[string]bool { return feat.decoders }, 3: func() map[string]bool { return feat.muxers }} {
		req.Decision.SubtitleStream = track
		if reason := m.DistributedRefusal(req); reason != "" {
			t.Fatalf("track %d refused: %q", track, reason)
		}
		name := map[int]string{2: "pgssub", 3: "srt"}[track]
		delete(needs(), name)
		if m.SupportsDistributedRequest(req) {
			t.Fatalf("track %d admitted without %s", track, name)
		}
		needs()[name] = true
		filter := map[int]string{2: "overlay", 3: "subtitles"}[track]
		delete(feat.filters, filter)
		if m.SupportsDistributedRequest(req) {
			t.Fatalf("track %d admitted without the %s filter, which would leave the words out", track, filter)
		}
		feat.filters[filter] = true
	}
	req.Decision.SubtitleStream = 4
	if m.SupportsDistributedRequest(req) {
		t.Fatal("admitted a burn-in from a file the converter cannot read")
	}
}
