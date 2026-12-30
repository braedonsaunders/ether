package transcode

import (
	"runtime"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestFilmRemembersSlowOpening(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(16))
	for _, pct := range []int{90, 95, 97, 99, 120} {
		f := newEncodeSpeedFixture(core.ProtocolHLS)
		r, s := f.r, f.s
		r.spec.Info = mustParse(t, "mkv_hevc_hdr10.json")
		r.spec.Decision.ToneMap = true
		r.spec.Accel = core.HWAccel{Name: AccelNone}
		r.spec.Features = features{filters: map[string]bool{"tonemapx": true}, encoders: map[string]bool{"libx264": true}}
		r.speedCommand = continuationCommand(r.spec)
		r.started = time.Now().Add(-2 * time.Minute)
		for i := 1; i <= 60; i++ {
			at := time.Duration(i) * 2 * time.Second
			f.sample(at, at*time.Duration(pct)/100)
		}
		got := s.m.measuredEncodeSpeed(r.spec, r.speedCommand)
		limit := s.m.processorHDRLimit(&hardwareState{hw: r.spec.Accel, feat: r.spec.Features}, r.spec.Info, r.spec.Decision)
		t.Logf("%d%% remembered %v size limit %d, session ladder %+v", pct, got, limit, s.ladderSpeeds)
		if (limit > 0) != (pct < 100) || got == 0 {
			t.Errorf("at %d percent got speed %g and limit %d", pct, got, limit)
		}
	}
}
