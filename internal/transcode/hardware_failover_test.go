package transcode

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

func TestSelectRunHardwareFailover(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failed   bool
		full     bool
		hdr      bool
		thirdGPU bool
		want     string
	}{
		{name: "device failure", failed: true, want: AccelNVENC},
		{name: "device full", full: true, want: AccelNVENC},
		{name: "no capable device", failed: true, hdr: true, want: AccelNone},
		{name: "HDR skips device without tone mapping", failed: true, hdr: true, thirdGPU: true, want: AccelVideoToolbox},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decode := fakeDecodeCapabilities{allow: func(core.HWAccel, *core.StreamInfo) bool { return true }}
			first := &hardwareState{hw: core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}, feat: features{decode: decode}}
			second := &hardwareState{hw: core.HWAccel{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}}, feat: features{decode: decode}}
			first.alternatives = []*hardwareState{second}
			if tc.thirdGPU {
				first.alternatives = append(first.alternatives, &hardwareState{
					hw: core.HWAccel{Name: AccelVideoToolbox, Encoders: []string{"h264_videotoolbox"}},
					feat: features{
						decode:   decode,
						hwaccels: map[string]bool{"videotoolbox": true},
						filters:  map[string]bool{"scale_vt": true, "tonemap_videotoolbox": true},
					},
				})
			}
			gate := &hardwareCapacity{}
			if tc.full {
				res, err := gate.acquire(t.Context(), Command{Args: []string{"-c:v", "h264_qsv"}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer res.release()
			}
			m := &Manager{runner: hardwareRunner{gate: gate}}
			fallback := &hardwareFailover{}
			video := core.StreamInfo{Type: "video", Codec: "hevc", Width: 1920, Height: 1080}
			if tc.hdr {
				video.BitDepth, video.ColorTransfer = 10, "smpte2084"
			}
			spec := runSpec{
				Info:     core.MediaInfo{Streams: []core.StreamInfo{video}},
				Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", ToneMap: tc.hdr},
			}
			selectDevice := func() string {
				_, picked := m.selectRunHardware(first, spec, fallback.failed, "play", func(*runSpec, *hardwareState) {})
				return picked.Accel.Name
			}
			if !tc.hdr && !tc.full && selectDevice() != AccelQSV {
				t.Fatal("healthy preferred device was not selected")
			}
			if tc.failed {
				fallback.reject(first.hw, "device failed")
			}
			if got := selectDevice(); got != tc.want {
				t.Fatalf("selected %s, want %s", got, tc.want)
			}
		})
	}
}

type capacityRefuseOnceRunner struct {
	*fakeRunner
	mu             sync.Mutex
	hardwareStarts int
	refused        bool
}

func (r *capacityRefuseOnceRunner) Start(cmd Command) (Process, error) {
	if hardwareVideoBackend(argValue(cmd.Args, "-c:v")) != "" {
		r.mu.Lock()
		r.hardwareStarts++
		refuse := !r.refused
		r.refused = true
		r.mu.Unlock()
		if refuse {
			return nil, errHardwareCapacity
		}
	}
	return r.fakeRunner.Start(cmd)
}

func (r *capacityRefuseOnceRunner) hardwareStartCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hardwareStarts
}

func TestPickRunHardwareSkipsCoolingCandidateBeforeProbe(t *testing.T) {
	cache := &decodeProbeCache{
		nonblocking: true,
		results:     make(map[decodeKey]bool),
		observed:    make(map[decodeKey]decodeObservation),
	}
	qsv := &hardwareState{hw: core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}}
	nvenc := &hardwareState{
		hw:   core.HWAccel{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}},
		feat: features{decode: cache},
	}
	qsv.alternatives = []*hardwareState{nvenc}
	gate := &hardwareCapacity{devices: map[string]*hardwareDeviceState{
		"nvenc:0": {until: time.Now().Add(time.Minute)},
	}}
	m := &Manager{runner: hardwareRunner{gate: gate}}
	spec := runSpec{
		Info:     core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 1920, Height: 1080}}},
		Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264"},
	}
	failed := map[hardwareRoute]bool{routeFor(qsv.hw): true}
	var rejected string
	contended := false
	_, picked := m.pickRunHardware(qsv, spec, failed, "cooldown-probe", func(*runSpec, *hardwareState) {}, &contended, nil, func(detail string) {
		rejected = detail
	})
	if len(cache.observed) != 0 {
		t.Fatalf("cooling route reached decoder planning/probe: %#v", cache.observed)
	}
	if picked.Accel.Name != AccelNone || picked.softwareEncodeReason != core.SoftwareEncodeFailed {
		t.Fatalf("cooldown fallback = %+v, want software with failed reason", picked)
	}
	if !strings.Contains(rejected, "recovering after a failure") || contended {
		t.Fatalf("cooldown rejection detail = %q, contended = %v", rejected, contended)
	}
}

func TestPickRunHardwareRequiresMeasuredOvercommitAndPrefersNormalCapacity(t *testing.T) {
	decode := fakeDecodeCapabilities{allow: func(core.HWAccel, *core.StreamInfo) bool { return true }}
	qsv := &hardwareState{hw: core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}, feat: features{decode: decode}}
	nvenc := &hardwareState{hw: core.HWAccel{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}}, feat: features{decode: decode}}
	qsv.alternatives = []*hardwareState{nvenc}
	gate := &hardwareCapacity{}
	blocker, err := gate.acquire(t.Context(), Command{Args: []string{"-c:v", "h264_qsv"}, hardwareLoad: hardwareLoad{width: 3840, height: 2160, tenBit: true}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.release()
	blocker.speedKeyKnown, blocker.speedMeasured = true, true
	blocker.speed = 3
	blocker.speedAt = time.Now()
	m := &Manager{runner: hardwareRunner{gate: gate}}
	spec := runSpec{Info: core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 3840, Height: 2160}}}, Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 1080}}
	selectDevice := func() runSpec {
		_, picked := m.selectRunHardware(qsv, spec, nil, "pick", func(*runSpec, *hardwareState) {})
		return picked
	}
	if got := selectDevice(); got.Accel.Name != AccelNVENC {
		t.Fatalf("full route without sample selected %q, want normal-capacity NVENC", got.Accel.Name)
	}
	m.hardwareSpeeds = lru.New(lru.Options[encodeSpeedKey, encodeSpeedSample]{MaxEntries: 16})
	for _, hw := range []*hardwareState{qsv} {
		candidate := spec
		candidate.Accel, candidate.Features = hw.hw, hw.feat
		candidate.waitDecode = candidate.Decision.ToneMap || candidate.waitsForStartupAVCDecode()
		plan := planVideo(candidate, candidate.Info.Video())
		cmd := Command{Args: append(plan.inputArgs, "-filter_complex", plan.graph, "-c:v", "h264_qsv"), hardwareDevice: hw.hw.Device, hardwareLoad: candidate.hardwareLoad()}
		key := m.encodeSpeedKey(candidate, cmd, nil)
		key.otherGPU = 0
		m.hardwareSpeeds.Add(key, encodeSpeedSample{at: time.Now(), speed: 3})
	}
	qsv.alternatives = []*hardwareState{nvenc}
	if got := selectDevice(); got.Accel.Name != AccelNVENC {
		t.Fatalf("normal-capacity device lost to measured overcommit: selected %q, want NVENC", got.Accel.Name)
	}
	qsv.alternatives = nil
	if got := selectDevice(); got.Accel.Name != AccelQSV || !got.hardwareOvercommit {
		t.Fatalf("full route with valid samples selected %q (overcommit=%v), want QSV measured fallback", got.Accel.Name, got.hardwareOvercommit)
	}
}
