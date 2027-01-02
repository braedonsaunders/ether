package transcode

import (
	"context"
	"github.com/braedonsaunders/ether/internal/core"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOpenCLToneOptionsFromBuild(t *testing.T) {
	const mode = " tonemap_mode <int> Tonemap mode selection\n max 0 Brightest channel based tonemap\n"
	const peak = " peak <double> Signal peak override\n"
	for _, tc := range []struct {
		name, help string
		want       bool
	}{
		{"both", mode + peak, true}, {"missing mode", peak, false}, {"missing peak", mode, false}, {"no help", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := newFakeRunner()
			fr.filters += " ... tonemap_opencl V->V Tone map\n"
			fr.runFunc = func(_ context.Context, cmd Command) error {
				if argValue(cmd.Args, "-h") != "filter=tonemap_opencl" {
					return errUnhandled
				}
				_, err := io.WriteString(cmd.Stdout, tc.help)
				return err
			}
			f, err := probeFeatures(t.Context(), fr, "ffmpeg", true, true)
			if err != nil {
				t.Fatal(err)
			}
			f.filters = map[string]bool{"tonemap_opencl": true}
			f.hwaccels = map[string]bool{"opencl": true}
			f.openCL = &openCLProbe{check: func() bool { return true }}
			for _, feat := range []features{f, saveHardwareFeatures(f).restore()} {
				feat.openCL = f.openCL
				graph, ok := cpuToneMap(feat)
				if !ok || !strings.Contains(graph, "tonemap_opencl=") || strings.Contains(graph, "tonemap_mode=max") != tc.want || strings.Contains(graph, ":peak=") != tc.want {
					t.Errorf("filter %q", graph)
				}
			}
		})
	}
}

func TestOpenCLOldBuildOptionsRecheckedIdleOnce(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	key, old, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
	if err != nil {
		t.Fatal(err)
	}
	old.Devices[0].Features.Filters["tonemap_opencl"] = true
	if err := WriteCapabilityCache(path, hardwareCacheVersion, key, old); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		fr := newFakeRunner()
		fr.filters += " ... tonemap_opencl V->V Tone map\n"
		fr.hwaccels += "opencl\n"
		var asks atomic.Int32
		fr.runFunc = func(_ context.Context, cmd Command) error {
			if argValue(cmd.Args, "-h") != "filter=tonemap_opencl" {
				return errUnhandled
			}
			asks.Add(1)
			if i == 0 {
				return context.DeadlineExceeded
			}
			_, err := io.WriteString(cmd.Stdout, " tonemap_mode <int> mode\n max 0 brightest channel\n peak <double> peak\n")
			return err
		}
		m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
		if fr.commands() != 0 || len(m.HWAccel().Encoders) != 2 {
			t.Fatal("opening waited or lost encoders")
		}
		m.StartHardwareDetection()
		awaitHardwareDetection(t, m)
		waitForHardwareCache(t, func() bool { return hardwareBaselineComplete(m.currentHardware()) })
		if m.currentHardware().feat.openCLPeak != (i > 0) {
			t.Errorf("start %d wrong OpenCL settings", i)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		if asks.Load() != min(1, int32(2-i)) {
			t.Fatalf("start %d asked for filter help %d times", i, asks.Load())
		}
	}
}

func TestOpenCLUsesSameCurveAtEveryUpload(t *testing.T) {
	const want = "tonemap_opencl=tonemap=hable:desat=0:format=nv12:t=bt709:m=bt709:p=bt709:tonemap_mode=max:peak=10"
	for _, method := range []qsvToneMapMethod{qsvToneMapOpenCL, qsvToneMapOpenCLUpload} {
		_, filters, ok := qsvToneMapGraph(true, method, "", 1920, 1080)
		if !ok || !slices.Contains(filters, want) {
			t.Errorf("QSV %s: %v", method, filters)
		}
	}
	_, filters, _ := vaapiToneGraph(true, vaapiToneOpenCL, DefaultVAAPIDevice, 1920, 1080, true, false, false)
	if !slices.Contains(filters, want) {
		t.Errorf("VAAPI: %v", filters)
	}
	info := mustParse(t, "mkv_hevc_hdr10.json")
	s := baseSpec(info, core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", ToneMap: true, BurnSubtitles: true, SubtitleStream: 4, MaxHeight: 720})
	s.Accel = core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}
	s.Features.hwaccels = map[string]bool{"qsv": true, "opencl": true}
	s.Features.filters = map[string]bool{"scale": true, "format": true, "overlay": true, "hwdownload": true, "hwupload": true, "tonemap_opencl": true}
	s.Features.openCL = &openCLProbe{check: func() bool { return true }}
	s.Features.openCLPeak = true
	_, filters, _, _, ok := bitmapPipeline(s, info.Video(), picturePlan{tonemap: true, w: 1280, h: 720}, AccelQSV, "nv12")
	if !ok || !slices.Contains(filters, want) {
		t.Errorf("bitmap: %v", filters)
	}
	graph, ok := softwareLibraryTone(s.Features)
	if !ok || !strings.Contains(graph, "tonemap_mode=max:peak=10") {
		t.Errorf("library: %s", graph)
	}
	s.Features.filters["tonemapx"] = true
	graph, _ = softwareLibraryTone(s.Features)
	if graph != "format=yuv420p10le,tonemapx=tonemap=hable:desat=0:t=bt709:m=bt709:p=bt709:format=yuv420p" {
		t.Errorf("reference changed: %s", graph)
	}
	_, filters, _ = qsvToneMapGraph(true, qsvToneMapVPP, "", 1920, 1080)
	if strings.Join(filters, ",") != "vpp_qsv=w=1920:h=1080:format=nv12:tonemap=1" {
		t.Errorf("VPP changed: %v", filters)
	}
}

func TestOpenCLUpgrade(t *testing.T) {
	t.Run("unanswered", testOpenCLHelpNeedsAnAnswer)
	t.Run("old method", testOpenCLUpgradeKeepsOldMethod)
}
func testOpenCLHelpNeedsAnAnswer(t *testing.T) {
	fr := newFakeRunner()
	fr.filters += " ... tonemap_opencl V->V Tone map\n"
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if argValue(cmd.Args, "-h") == "filter=tonemap_opencl" {
			return context.DeadlineExceeded
		}
		return errUnhandled
	}
	f, err := probeFeatures(t.Context(), fr, "ffmpeg", true, true)
	if err != nil {
		t.Fatal(err)
	}
	if !f.hasFilter("tonemap_opencl") || saveHardwareFeatures(f).OpenCLPeak != nil {
		t.Fatal("timeout saved as an answer")
	}
}

func testOpenCLUpgradeKeepsOldMethod(t *testing.T) {
	c := newDecodeProbeCache(nil, "", "", "", nil)
	defer c.close()
	c.nonblocking = true
	hw := core.HWAccel{Name: AccelQSV, Device: "/dev/dri/renderD128", Encoders: []string{"h264_qsv"}}
	f := qsvHDRTestFeatures(&qsvToneMapCache{c})
	f.decode = c
	key, _ := sourceQSVToneMapKey(hw, f)
	key.height = 2160
	old := key.capabilityKey()
	c.results[old], c.reasons[old] = true, "stored: "+string(qsvToneMapVPP)+": previous"
	f.openCLPeak = true
	if got := qsvToneMethodAt(f, hw, true, 2160); got != qsvToneMapVPP {
		t.Errorf("first press changed QSV to %s", got)
	}
	hw.Name, hw.Encoders = AccelVAAPI, []string{"h264_vaapi"}
	f.drm = &drmGraphicsFacts{Vendor: "intel"}
	f.filters["tonemap_vaapi"], f.filters["scale_vaapi"] = true, true
	k := vaapiToneKey{encoder: "h264_vaapi", source: rangeHDR10, probeHeight: 2160}
	f.openCLPeak = false
	variant := vaapiToneVariant(f, hw, k, vaapiToneCandidates(f, hw, k))
	old = decodeKey{operation: "hdr-to-sdr", accel: AccelVAAPI, device: vaapiDevice(hw), codec: k.encoder, profile: k.source, variant: variant + ":2160p"}
	c.results[old], c.reasons[old] = true, "stored: "+string(vaapiToneOpenCL)+": previous"
	f.openCLPeak = true
	method := newVAAPIToneMapper(c, hwDetector{}, f, hw, "ffprobe", t.TempDir())
	if got := method(k); got != vaapiToneOpenCL {
		t.Errorf("first press changed VAAPI to %s", got)
	}
	if len(c.observed) != 2 || len(c.pending) != 0 {
		t.Errorf("wanted two observations and no probes at play: %d/%d", len(c.observed), len(c.pending))
	}
}
