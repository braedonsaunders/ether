package transcode

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestStereoVideoAdmission(t *testing.T) {
	m := &Manager{}
	for _, layout := range []string{"HSBS", "HOU", "MVC", "MV-HEVC"} {
		info := core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Stereo3D: layout}}}
		encode := core.Decision{Kind: core.DecisionTranscode}
		if err := m.AdmitDecision(info, encode); !errors.Is(err, core.ErrStereoVideoEncode) {
			t.Errorf("%s video encode admission = %v", layout, err)
		}
		audioOnly := core.Decision{Kind: core.DecisionTranscode, VideoCopy: true}
		if err := m.AdmitDecision(info, audioOnly); err != nil {
			t.Errorf("%s video copy with audio conversion = %v", layout, err)
		}
	}
}

func TestSessionCanSwapToVideoCopy(t *testing.T) {
	sdr := core.MediaInfo{
		Container: "mkv",
		Streams: []core.StreamInfo{
			{Type: "video", Codec: "hevc", Width: 3840, Height: 1600, BitDepth: 10},
		},
	}

	// Fixed encoded fMP4 HLS session (no Matroska copy contract, VideoCopy == false)
	// cannot transition to a video copy via SwapInput.
	fixedEncoded := &Session{
		container: ContainerFMP4,
		info:      sdr,
		decision:  core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, VideoCodec: "hevc", MaxHeight: 1600},
	}
	if fixedEncoded.CanSwapToVideoCopy() || fixedEncoded.SwapWouldCopyVideo(sdr) {
		t.Fatal("encoded fMP4 session reported it could swap to video copy")
	}

	// An adaptive session currently producing a non-primary encoded rung (wantTrack != 0)
	// stays on that encoded rung across SwapInput and cannot swap to a video copy.
	copyContract, ok := contractOf(sdr, core.Decision{Kind: core.DecisionRemux, VideoCopy: true})
	if !ok {
		t.Fatal("expected copy contract")
	}
	fixedRung := &Session{
		container: ContainerMatroska,
		info:      sdr,
		decision:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true},
		contract:  copyContract,
		wantTrack: 1,
	}
	if fixedRung.CanSwapToVideoCopy() || fixedRung.SwapWouldCopyVideo(sdr) {
		t.Fatal("non-zero wantTrack reported it could swap to video copy")
	}

	// Once copyFallback is latched, the session always encodes.
	fallbackSess := &Session{
		container:    ContainerMatroska,
		info:         sdr,
		decision:     core.Decision{Kind: core.DecisionRemux, VideoCopy: true},
		contract:     copyContract,
		copyFallback: true,
	}
	if fallbackSess.CanSwapToVideoCopy() || fallbackSess.SwapWouldCopyVideo(sdr) {
		t.Fatal("copyFallback session reported it could swap to video copy")
	}

	// A Matroska session with a copied contract on track 0 currently encoding
	// an incompatible fallback source can still swap back to a matching video copy.
	recoverable := &Session{
		container: ContainerMatroska,
		info:      sdr,
		decision:  core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, VideoCodec: "hevc"},
		contract:  copyContract,
	}
	if !recoverable.CanSwapToVideoCopy() || !recoverable.SwapWouldCopyVideo(sdr) {
		t.Fatal("Matroska session with copied contract could not recover to matching SDR copy")
	}
}
