package transcode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestRelayRestartRate(t *testing.T) {
	for _, height := range []int{1080, 1440} {

		fr := newFakeRunner()
		fr.segDelay = time.Second
		m := newTestManager(t, fr, config.Transcode{HWAccel: AccelNone})
		f := newEncodeSpeedFixture(core.ProtocolHLS)
		d := f.r.spec.Decision
		d.Container = ContainerMPEGTS
		d.MaxHeight = height
		d.BitrateKbps = 8000
		info := f.r.spec.Info
		info.Container = "mpegts"
		s := startSession(t, m, core.HLSRequest{SessionID: "livetv-reader", InputURL: "http://localhost/input", LiveInput: true, OwnedRelay: true, Info: info, Decision: d, SegmentDuration: 2 * time.Second, LazyStart: true})
		s.mu.Lock()

		if err := s.startRunForLocked(0, false, "first"); err != nil {
			s.mu.Unlock()
			t.Fatal(err)
		}
		r := s.cur
		s.firstSentLogged = true
		r.produced = 2
		r.maxDone = 1
		s.ladderSpeeds = map[int]ladderSpeedSample{r.track: {beforeLiveStep: .70}}
		s.lowerForSpeedLocked(r, encodeSpeedKey{height: height}, .70, nextEncodeHeight(height))
		if s.cur == nil || s.cur == r || s.cur.spec.Decision.H264FrameRate != 25 || argValue(fr.lastStart(), "-r") != "25" || argValue(fr.lastStart(), "-skip_frame") != "noref" {
			t.Errorf("restart at %dp, expected 25 fps and non-reference skip, got %v", height, fr.lastStart())
		}
		s.mu.Unlock()
	}
}
