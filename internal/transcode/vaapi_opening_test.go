package transcode

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

func TestAMDHDRPublishedSize(t *testing.T) {
	for _, proto := range []string{core.ProtocolHLS, core.ProtocolDASH} {
		for _, tc := range []struct {
			name          string
			threads, want int
		}{
			{"small", 2, 720}, {"HD", 4, 1080}, {"UHD", 8, 2160},
		} {
			t.Run(proto+"/"+tc.name, func(t *testing.T) {
				defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(tc.threads))
				m := newTestManager(t, newFakeRunner(), config.Transcode{ABRLadder: true})
				st := toneCard(AccelVAAPI, func(st *hardwareState) {
					st.feat.drm = &drmGraphicsFacts{Vendor: "amd", VCNMajor: 4}
					st.feat.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return "" }
					st.feat.filters["tonemapx"], st.feat.filters["scale_vaapi"] = true, true
				})
				m.state.Store(st)
				req := ladderEncodeRequest(t, "hdr", 10*time.Minute)
				req.Info = mustParse(t, "mkv_hevc_hdr10.json")
				req.Protocol, req.LazyStart = proto, true
				req.Decision.MaxHeight, req.Decision.ToneMap, req.Decision.Container = 2160, true, ContainerFMP4
				s := startSession(t, m, req)
				if got := s.rungs[0].height; got != tc.want {
					t.Errorf("published %dp with %d threads, want %dp", got, tc.threads, tc.want)
				}
				for _, r := range s.rungs {
					spec := baseSpec(req.Info, r.decision)
					spec.Accel, spec.Features = st.hw, st.feat
					graph := filterGraph(buildArgs(spec))
					if r.height > tc.want || !strings.Contains(graph, "tonemapx=") || !strings.Contains(graph, "bt709") {
						t.Errorf("published %dp: %s", r.height, graph)
					}
				}
			})
		}
	}
}

func TestSlowHDRFilmOpeningWithoutHardware(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	for _, proto := range []string{core.ProtocolHLS, core.ProtocolDASH} {
		t.Run(proto, func(t *testing.T) {
			m := newTestManager(t, newFakeRunner(), config.Transcode{ABRLadder: true, HWAccel: AccelNone})
			req := ladderEncodeRequest(t, "hdr-off", 10*time.Minute)
			req.TryUnmeasuredSoftware = true
			req.Info = mustParse(t, "mkv_hevc_hdr10.json")
			req.Protocol, req.LazyStart = proto, true
			req.Decision.MaxHeight, req.Decision.ToneMap, req.Decision.Container = 2160, true, ContainerFMP4
			s := startSession(t, m, req)
			if got := s.rungs[0].height; got != 720 {
				t.Errorf("four threads, software HDR: published %dp", got)
			}
			for _, r := range s.rungs {
				if r.height > 720 || !r.decision.ToneMap {
					t.Errorf("unusable rung %+v", r)
				}
			}
		})
	}
}

func TestIntelUploadFilmOpening(t *testing.T) {
	for _, tc := range []struct {
		name          string
		threads, want int
		method        qsvToneMapMethod
	}{
		{"old Intel", 4, 1080, qsvToneMapOpenCLUpload},
		{"strong processor", 8, 2160, qsvToneMapOpenCLUpload},
		{"mapped", 4, 2160, qsvToneMapOpenCL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(tc.threads))
			m := newTestManager(t, newFakeRunner(), config.Transcode{ABRLadder: true})
			m.state.Store(toneCard(AccelQSV, func(st *hardwareState) {
				st.feat = qsvHDRTestFeatures(staticQSVToneMapper{m: tc.method})
				st.feat.goos = "windows"
			}))
			req := ladderEncodeRequest(t, "hdr-intel", 10*time.Minute)
			req.Info = mustParse(t, "mkv_hevc_hdr10.json")
			req.LazyStart = true
			req.Decision.MaxHeight, req.Decision.ToneMap = 2160, true
			s := startSession(t, m, req)
			if got := s.rungs[0].height; got != tc.want {
				t.Errorf("published %dp, want %dp", got, tc.want)
			}
		})
	}
}

func TestHDRFilmUsesRecentPlayback(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	m := newTestManager(t, newFakeRunner(), config.Transcode{HWAccel: AccelNone})
	req := ladderEncodeRequest(t, "measured-hdr", 10*time.Minute)
	req.Info = mustParse(t, "mkv_hevc_hdr10.json")
	req.Decision.MaxHeight, req.Decision.ToneMap = 2160, true
	hw := m.hardware()
	spec := runSpec{Info: req.Info, Decision: req.Decision, Accel: hw.hw, Features: hw.feat}
	m.encodeSpeeds = lru.New(lru.Options[encodeSpeedKey, encodeSpeedSample]{MaxEntries: 8})
	record := func(s runSpec, speed float64, age time.Duration) {
		m.encodeSpeeds.Add(m.encodeSpeedKey(s, continuationCommand(s), nil), encodeSpeedSample{at: time.Now().Add(-age), speed: speed})
	}
	check := func(want int) {
		t.Helper()
		if got := m.processorHDRLimit(hw, req.Info, req.Decision); got != want {
			t.Fatalf("opening limit %d, want %d", got, want)
		}
	}
	record(spec, 1.4, 0)
	check(0)
	record(spec, 1.4, 2*speedSampleTTL)
	check(720)
	record(lowerEncodeSpec(spec, 1440, lowerQualityForSpeed), 1.2, 0)
	check(1440)
	record(lowerEncodeSpec(spec, 1440, lowerQualityForSpeed), .8, 0)
	record(spec, .43, 0)
	record(lowerEncodeSpec(spec, 1080, lowerQualityForSpeed), 1.15, 0)
	check(1080)
	record(lowerEncodeSpec(spec, 1080, lowerQualityForSpeed), .8, 0)
	check(720)
}
