package sessions

import (
	"bytes"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// A player that reads the original file needs this very file. Once the play has
// become a conversion it doesn't, and another copy can take over when this one is
// too slow. Back at the original, the file is held again.
func TestConversionOfAnOriginalPlayLetsGoOfTheFile(t *testing.T) {
	ctx := t.Context()
	b, _ := capBroker(t, 0)
	pb := b.deps.Playback.(*sourceTrackPlayback)
	req := capRequest(0, 0, 0)
	plan, err := b.Plan(ctx, req)
	if err != nil || plan.Decision.Reason != "original_runtime" || pb.pins != 1 {
		t.Fatalf("original not selected and held: %+v, %d pins, %v", plan.Decision, pb.pins, err)
	}
	session, err := b.Open(ctx, frontend.OpenRequest{Protocol: "vela", PlanID: plan.ID, Viewer: req.Viewer, Device: req.Device})
	if err != nil {
		t.Fatal(err)
	}
	start := func(r frontend.StreamRequest) error {
		r.Continuous = true
		_, err := b.StartStream(ctx, frontend.SessionAccess{Viewer: req.Viewer, Device: req.Device, Protocol: "vela"}, session.ID, r)
		return err
	}
	original := frontend.StreamRequest{Format: frontend.StreamDirect}
	conversion := frontend.StreamRequest{Format: frontend.StreamHLS, AdaptiveHLS: true, ReencodeVideo: true}
	prepared := frontend.StreamRequest{Format: frontend.StreamHLS, AdaptiveHLS: true, PrepareOnly: true}
	for i, step := range []struct {
		what   string
		stream frontend.StreamRequest
		pins   int
	}{
		{"the original", original, 1},
		{"a conversion that is only prepared", prepared, 1},
		{"the conversion", conversion, 0},
		{"the conversion after a jump", frontend.StreamRequest{Format: frontend.StreamHLS, AdaptiveHLS: true}, 0},
		{"the original again", original, 1},
		{"the conversion again", conversion, 0},
	} {
		if err := start(step.stream); err != nil || pb.pins != step.pins {
			t.Fatalf("step %d, %s: held %d times, want %d, %v", i, step.what, pb.pins, step.pins, err)
		}
	}
	// Another copy takes over during the conversion.
	b.mu.Lock()
	playID := b.sessions[session.ID].playID
	b.mu.Unlock()
	ps, ok := pb.Session(playID)
	if !ok {
		t.Fatal("no source")
	}
	pb.fakePlayback.mu.Lock()
	pb.sessions[ps.ID].Source = &revisionSource{Reader: bytes.NewReader(nil), id: "smaller", name: "video.mp4", size: 100}
	pb.fakePlayback.mu.Unlock()
	if err := start(frontend.StreamRequest{Format: frontend.StreamHLS, AdaptiveHLS: true}); err != nil {
		t.Fatalf("the conversion of the other copy: %v", err)
	}
	if err := start(original); !errors.Is(err, frontend.ErrSourceGone) {
		t.Fatalf("the player reads on in another file: %v", err)
	}
	if err := b.Stop(ctx, frontend.SessionAccess{Viewer: req.Viewer, Device: req.Device, Protocol: "vela"}, session.ID); err != nil {
		t.Fatal(err)
	}
	if pb.pins != 0 {
		t.Fatalf("held %d times after the end", pb.pins)
	}
}

var _ core.PlaybackRevisionPin = (*sourceTrackPlayback)(nil)
