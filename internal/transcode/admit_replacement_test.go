package transcode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A change that this server can't convert is refused before the film that runs has to
// end for it, and one that it can convert is not. The film's own place on the card
// counts as free: with room for one film it can still be changed.
func TestReplacementIsAdmittedBeforeTheFilmEnds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		occupied int // what others use of the card
		runs     bool
		change   func(*core.HLSRequest)
		refused  bool
	}{
		{name: "room for one film, which runs", occupied: integratedEncodeBudget - 4, runs: true},
		{name: "others have the card", occupied: integratedEncodeBudget, change: func(r *core.HLSRequest) { r.QualityPinned = true }, refused: true},
		{name: "others have the card, any size will do", occupied: integratedEncodeBudget, refused: true},
		{name: "a smaller size fits beside the others", occupied: integratedEncodeBudget - 4},
		{name: "a picture that is only copied", occupied: integratedEncodeBudget, change: func(r *core.HLSRequest) { r.Decision.VideoCopy = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, gate, req := uhdCapacityFixture(t, tc.occupied)
			req.SessionID = "film"
			if tc.runs {
				first, err := m.StartHLS(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				defer first.(*Session).Close()
			}
			used := func() int {
				gate.mu.Lock()
				defer gate.mu.Unlock()
				return gate.devices["qsv:default"].used
			}
			before := used()
			if tc.change != nil {
				tc.change(&req)
			}
			err := m.AdmitReplacement(t.Context(), req)
			if (err != nil) != tc.refused {
				t.Fatalf("admission: %v, want refused %t", err, tc.refused)
			}
			if got := used(); got != before {
				t.Fatalf("the question left %d units reserved, before it were %d", got, before)
			}
			if tc.runs {
				if s, ok := m.Session("film"); !ok || core.OutputStopped(s) {
					t.Fatal("the question ended the film")
				}
			}
			// The start itself says the same.
			next, startErr := m.StartHLS(t.Context(), req)
			if startErr == nil {
				defer next.(*Session).Close()
			}
			if (startErr != nil) != tc.refused {
				t.Fatalf("start: %v, admission: %v", startErr, err)
			}
		})
	}
}

// A server without a card says so for a 4K picture whose size was chosen.
func TestReplacementOnTheProcessor(t *testing.T) {
	m, _, req := uhdCapacityFixture(t, 0)
	m.editTestState(func(st *hardwareState) { st.hw = core.HWAccel{Name: AccelNone} })
	req.SessionID, req.QualityPinned = "film", true
	if err := m.AdmitReplacement(t.Context(), req); err == nil {
		t.Fatal("a 4K picture that nobody has measured was admitted")
	}
	req.QualityPinned = false
	if err := m.AdmitReplacement(t.Context(), req); err != nil {
		t.Fatalf("a smaller picture would do: %v", err)
	}
	// An ordinary stream with an H.264 level is tried without a measurement, also in
	// a chosen size. The start says so, too.
	req.Decision.VideoCodec, req.Decision.H264Level, req.Decision.Container, req.Decision.ToneMap = "h264", 51, ContainerMPEGTS, true
	for _, pinned := range []bool{true, false} {
		req.QualityPinned = pinned
		asked := m.AdmitReplacement(t.Context(), req)
		film, err := m.StartHLS(t.Context(), req)
		if asked != nil || err != nil {
			t.Fatalf("pinned %t: the question says %v, the start %v", pinned, asked, err)
		}
		_ = film.(*Session).Close()
	}
}

// A fixed step is offered only where a start in that picture isn't refused for good.
func TestFixedQualityRefusalSaysWhatTheStartSays(t *testing.T) {
	m, _, req := uhdCapacityFixture(t, integratedEncodeBudget)
	if err := m.FixedQualityRefusal(req.Info, req.Decision); err != nil {
		t.Fatalf("a card that is busy now: %v", err)
	}
	m.editTestState(func(st *hardwareState) { st.hw = core.HWAccel{Name: AccelNone} })
	for _, tc := range []struct {
		height  int
		copied  bool
		refused bool
	}{{2160, false, true}, {1080, false, false}, {2160, true, false}} {
		r := req
		r.SessionID, r.QualityPinned = "film", true
		r.Decision.MaxHeight, r.Decision.VideoCopy = tc.height, tc.copied
		err := m.FixedQualityRefusal(r.Info, r.Decision)
		if (err != nil) != tc.refused {
			t.Errorf("%+v: %v", tc, err)
		}
		film, startErr := m.StartHLS(t.Context(), r)
		if startErr == nil {
			_ = film.(*Session).Close()
		}
		if !tc.copied && (startErr != nil) != tc.refused {
			t.Errorf("%+v: the start says %v", tc, startErr)
		}
	}
	m.editTestState(func(st *hardwareState) { st.pending = true })
	if err := m.FixedQualityRefusal(req.Info, req.Decision); err != nil {
		t.Errorf("the card wasn't looked for yet: %v", err)
	}
	m.editTestState(func(st *hardwareState) { st.pending, st.unsettled = false, true })
	if m.FixedQualityRefusal(req.Info, req.Decision) == nil {
		t.Error("looked for and not found, but offered")
	}
}
