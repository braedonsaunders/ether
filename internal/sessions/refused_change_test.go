package sessions

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// admittingTranscoder is asked before a film has to end for a change.
type admittingTranscoder struct {
	*capTranscoder
	refuse error
	asked  int
	t      *testing.T
}

func (a *admittingTranscoder) AdmitReplacement(_ context.Context, req core.HLSRequest) error {
	a.asked++
	if _, runs := a.Session(req.SessionID); !runs {
		a.t.Error("the film ended before its change was admitted")
	}
	return a.refuse
}

// A change of the audio, the subtitle or the quality that the server refuses leaves
// the film that runs alone, in every app that keeps its session for it.
func TestRefusedChangeLeavesTheFilmRunning(t *testing.T) {
	audio, subtitle, height := 2, 3, 720
	info := capUHD
	info.Streams = append(append([]core.StreamInfo{}, info.Streams...),
		core.StreamInfo{Type: "audio", Index: audio, Codec: "aac", Channels: 2, BitrateKbps: 192, Language: "fr"},
		core.StreamInfo{Type: "subtitle", Index: subtitle, Codec: "hdmv_pgs_subtitle", Language: "en"})
	for _, protocol := range []frontend.Protocol{"vela", "jellyfin", "emby", "silo"} {
		for name, change := range map[string]frontend.StreamRequest{
			"audio":    {AudioStream: &audio},
			"subtitle": {SubtitleStream: &subtitle, BurnImageSubtitles: true},
			"quality":  {MaxHeight: &height},
		} {
			t.Run(string(protocol)+" "+name, func(t *testing.T) {
				b, tc := capBrokerWithMedia(t, info, 0, false)
				admitting := &admittingTranscoder{capTranscoder: tc, t: t}
				b.deps.Transcoder = admitting
				req := capRequest(0, 0, 0)
				req.Protocol, req.Intent.Options.DirectPlay, req.Intent.OriginalPlayback = protocol, false, nil
				plan, err := b.Plan(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				s, err := b.Open(t.Context(), frontend.OpenRequest{Viewer: req.Viewer, Device: req.Device, Protocol: protocol, PlanID: plan.ID})
				if err != nil {
					t.Fatal(err)
				}
				access := frontend.SessionAccess{Viewer: req.Viewer, Device: req.Device, Protocol: protocol}
				start := frontend.StreamRequest{Format: frontend.StreamHLS, LazyStart: true, Continuous: protocol == "vela"}
				if _, err := b.StartStream(t.Context(), access, s.ID, start); err != nil {
					t.Fatal(err)
				}
				film, runs := tc.Session(s.ID)
				if !runs || tc.starts != 1 || admitting.asked != 0 {
					t.Fatalf("film runs %t, %d starts, asked %d times", runs, tc.starts, admitting.asked)
				}
				change.Format, change.LazyStart, change.Continuous = start.Format, true, start.Continuous

				admitting.refuse = transcode.ErrVAAPIToneCapacity
				_, err = b.StartStream(t.Context(), access, s.ID, change)
				var capacity *frontend.TranscodeCapacityError
				if !errors.As(err, &capacity) {
					t.Fatalf("the change was answered with %v", err)
				}
				if now, runs := tc.Session(s.ID); !runs || now != film || tc.starts != 1 {
					t.Fatalf("after the refusal: film runs %t, the same %t, %d starts", runs, now == film, tc.starts)
				}

				admitting.refuse = nil
				if _, err := b.StartStream(t.Context(), access, s.ID, change); err != nil {
					t.Fatalf("a change that is possible: %v", err)
				}
				if now, _ := tc.Session(s.ID); now == film || tc.starts != 2 {
					t.Fatalf("a change that is possible was not made (%d starts)", tc.starts)
				}
			})
		}
	}
}
