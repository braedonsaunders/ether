package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type fakeDecodeCapabilities struct {
	allow func(core.HWAccel, *core.StreamInfo) bool
}

func (f fakeDecodeCapabilities) supports(hw core.HWAccel, v *core.StreamInfo) bool {
	return f.allow(hw, v)
}
func (fakeDecodeCapabilities) reject(core.HWAccel, *core.StreamInfo) {}

// Each accelerator must independently admit the source's profile/depth/chroma,
// retain its encoder on rejection, and honour the explicit runtime retry flag.
func TestDecodeCapabilityGraphs(t *testing.T) {
	for _, tc := range []struct{ accel, encoder, filter string }{
		{AccelVAAPI, "h264_vaapi", "scale_vaapi="},
		{AccelQSV, "h264_qsv", "vpp_qsv="},
		{AccelNVENC, "h264_nvenc", "scale_cuda="},
		{AccelVideoToolbox, "h264_videotoolbox", "scale_vt="},
	} {
		t.Run(tc.accel, func(t *testing.T) {
			info := mustParse(t, "mp4_h264_aac.json")
			opts := allow()
			opts.MaxHeight = 720
			s := baseSpec(info, Decide(info, appleTV, opts, Policy{}))
			s.Accel = core.HWAccel{Name: tc.accel, Device: "test-device", Encoders: []string{tc.encoder}}
			s.Features.hwaccels = map[string]bool{"cuda": true, "qsv": true, "videotoolbox": true}
			for _, filter := range []string{"scale_cuda", "vpp_qsv", "scale_vt", "scale_vaapi"} {
				s.Features.filters[filter] = true
			}
			allowed := sourceDecodeKey(s.Accel, s.Info.Video())
			s.Features.decode = fakeDecodeCapabilities{allow: func(hw core.HWAccel, v *core.StreamInfo) bool { return sourceDecodeKey(hw, v) == allowed }}
			mustContain(t, buildArgs(s), "-hwaccel_output_format", tc.filter, "-c:v "+tc.encoder)
			original := *s.Info.Video()
			for _, change := range []func(*core.StreamInfo){
				func(v *core.StreamInfo) { v.Codec = "mpeg4"; v.Profile = "Simple Profile" },
				func(v *core.StreamInfo) { v.Profile = "High 10"; v.BitDepth = 10; v.PixelFormat = "yuv420p10le" },
				func(v *core.StreamInfo) { v.PixelFormat = "yuv422p" },
			} {
				*s.Info.Video() = original
				change(s.Info.Video())
				args := buildArgs(s)
				mustNotContain(t, args, "-hwaccel ", "-hwaccel_output_format", tc.filter)
				mustContain(t, args, "-c:v "+tc.encoder, "scale=1280:720")
				if tc.accel == AccelVAAPI {
					mustContain(t, args, "-vaapi_device test-device", "format=nv12,hwupload")
				}
			}
			*s.Info.Video() = original
			s.SoftwareDecode = true
			mustNotContain(t, buildArgs(s), "-hwaccel ", tc.filter)
			mustContain(t, buildArgs(s), "-c:v "+tc.encoder)
			s.SoftwareDecode = false
			s.Features.decode = nil
			mustNotContain(t, buildArgs(s), "-hwaccel ", tc.filter)
		})
	}
}

// Cold/warm admission and bounded waiting are coupled:
// the first HDR run must not stall and tries the card, and a later run uses the
// exact device/profile/chroma result, including after a restart.
func TestDecodeToneMapAdmission(t *testing.T) {
	for _, tc := range []struct{ accel, hw string }{{AccelVideoToolbox, "videotoolbox"}, {AccelNVENC, "cuda"}, {AccelQSV, "qsv"}} {
		for _, dv := range []int{0, 5, 7, 8} {
			t.Run(fmt.Sprintf("%s/dv%d", tc.accel, dv), func(t *testing.T) {
				info := mustParse(t, "mkv_hevc_hdr10.json")
				v := info.Video()
				v.Codec, v.Profile, v.PixelFormat, v.BitDepth = "hevc", "Main 10", "yuv420p10le", 10
				v.Width, v.Height = 3840, 2160
				v.DolbyVision, v.DolbyVisionProfile = dv != 0, dv
				d := Decide(info, plexWeb, allow(), Policy{})
				d.Kind, d.VideoCopy, d.VideoCodec, d.MaxHeight, d.ToneMap = core.DecisionTranscode, false, "h264", 720, true
				s := baseSpec(info, d)
				s.Accel = core.HWAccel{Name: tc.accel, Encoders: []string{"h264_" + tc.accel}}
				s.Features.hwaccels = map[string]bool{tc.hw: true}
				s.Features.filters = map[string]bool{"scale": true, "format": true, "tonemapx": true}
				c := newDecodeProbeCache(main10ProbeRunner(nil), "ffmpeg", "ffprobe", t.TempDir(), map[string]bool{"libx265": true})
				defer c.close()
				s.Features.decode = c
				if !s.canGPUDecode() {
					t.Fatal("a format that nobody has tested is not tried on the card")
				}
				args := buildArgs(s)
				mustContain(t, args, "-hwaccel "+tc.hw, "-c:v h264_"+tc.accel, "tonemapx=", "scale=1280:720")
				if tc.accel == AccelQSV {
					// QSV surfaces are downloaded before the software tone map.
					mustContain(t, args, "-hwaccel_output_format qsv", "[0:0]hwdownload,format=p010le,")
				} else {
					mustNotContain(t, args, "-hwaccel_output_format")
				}
				graph := joined(args)
				if dv == 5 {
					mustContain(t, args, "apply_dovi=1")
				} else if strings.Index(graph, "scale=1280:720") > strings.Index(graph, "tonemapx=") {
					t.Fatal("tone map ran before downscale")
				}
				s.SoftwareDecode = true
				mustNotContain(t, buildArgs(s), "-hwaccel ")
			})
		}
	}
	t.Run("cold-main10-dv7-full-gpu", func(t *testing.T) {
		info := mustParse(t, "mkv_hevc_hdr10.json")
		info.Video().DolbyVision, info.Video().DolbyVisionProfile = true, 7
		d := Decide(info, plexWeb, allow(), Policy{})
		d.Kind, d.VideoCopy, d.VideoCodec, d.MaxHeight, d.ToneMap = core.DecisionTranscode, false, "h264", 720, true
		s := baseSpec(info, d)
		s.Accel = core.HWAccel{Name: AccelVideoToolbox, Encoders: []string{"h264_videotoolbox"}}
		s.Features.filters["scale_vt"], s.Features.filters["tonemap_videotoolbox"] = true, true
		c := newDecodeProbeCache(main10ProbeRunner(nil), "ffmpeg", "ffprobe", t.TempDir(), map[string]bool{"libx265": true})
		defer c.close()
		s.Features.decode = c
		args := buildArgs(s)
		mustContain(t, args, "-hwaccel videotoolbox -hwaccel_output_format videotoolbox_vld", "tonemap_videotoolbox=", "scale_vt=w=1280:h=720", "-c:v h264_videotoolbox")
		mustNotContain(t, args, "tonemapx=", "scale=1280:720")
	})
	t.Run("deadline-and-next-run", func(t *testing.T) {
		release := make(chan struct{})
		c := newDecodeProbeCache(main10ProbeRunner(release), "ffmpeg", "ffprobe", t.TempDir(), map[string]bool{"libx265": true})
		defer c.close()
		info := mustParse(t, "mkv_hevc_hdr10.json")
		hw := core.HWAccel{Name: AccelVideoToolbox}
		if c.supportsWithin(hw, info.Video(), 300*time.Millisecond) {
			t.Fatal("pending probe admitted")
		}
		c.mu.Lock()
		done := c.pending[sourceDecodeKey(hw, info.Video())]
		c.mu.Unlock()
		close(release)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("probe did not finish")
		}
		if !c.supports(hw, info.Video()) {
			t.Fatal("next run did not see completed probe")
		}
	})
}

func waitDecodeProbe(c *decodeProbeCache, key decodeKey) {
	c.mu.Lock()
	done := c.pending[key]
	c.mu.Unlock()
	if done != nil {
		<-done
	}
}

func TestHardwareStatusKeepsExpiredFailureAfterRestart(t *testing.T) {
	db := store.OpenTest(t)
	hw := core.HWAccel{Name: AccelQSV}
	cache := newDecodeProbeCache(nil, "", "", "", nil)
	t.Cleanup(cache.close)
	cache.db, cache.build, cache.deviceIdentity, cache.nonblocking = db, "build", "device", true
	cache.buildOnce.Do(func() {})
	now := time.Date(2026, time.December, 28, 18, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return now }
	video := core.StreamInfo{Codec: "hevc", Profile: "main 10", PixelFormat: "yuv420p10le", BitDepth: 10, Height: 2160, ColorTransfer: "smpte2084"}
	const reason = decodeFailurePrefix + "driver rejected the test sample"
	key := cache.key(hw, &video)
	cache.saveResult(key, false, reason, capabilityRetry{at: now.Add(-time.Hour), attempts: 2})
	cache.loadStoredHardwareVerdicts(context.Background(), hw)
	build, device, verdicts := cache.snapshotForHardwareCache()
	restored := newDecodeProbeCache(nil, "", "", "", nil)
	t.Cleanup(restored.close)
	restored.now, restored.nonblocking = cache.now, true
	restored.restoreHardwareCache(cachedHardwareDevice{DecodeBuild: build, DecodeIdentity: device, Decode: verdicts})
	m := &Manager{}
	for _, c := range []*decodeProbeCache{cache, restored} {
		m.state.Store(&hardwareState{hw: hw, feat: features{decode: c}})
		statuses := m.HardwareVerdicts()
		i := slices.IndexFunc(statuses, func(v HardwareVerdict) bool { return v.Reason == reason })
		if i < 0 {
			t.Fatalf("status hid the last failed test after restart: %+v", statuses)
		}
		v := statuses[i]
		if v.Supported || v.Variant != "2160p:hdr" || v.CheckedAt == nil || !v.CheckedAt.Equal(now.Add(-time.Hour-2*time.Minute)) {
			t.Fatalf("stored verdict should identify the test and when it failed: %+v", v)
		}
	}
	cache.mu.Lock()
	started := cache.enqueueLocked(key, true)
	cache.probes[key] = func(context.Context) (bool, string) { return true, "new sample passed" }
	cache.mu.Unlock()
	if !started {
		t.Fatal("could not queue the new capability check")
	}
	waitDecodeProbe(cache, key)
	m.state.Store(&hardwareState{hw: hw, feat: features{decode: cache}})
	statuses := m.HardwareVerdicts()
	if slices.ContainsFunc(statuses, func(v HardwareVerdict) bool { return v.Reason == reason }) ||
		!slices.ContainsFunc(statuses, func(v HardwareVerdict) bool { return v.Supported && v.Reason == "new sample passed" }) {
		t.Fatalf("new check did not replace the expired verdict: %+v", statuses)
	}
}

func TestExpiredHardwareFailuresDoNotChangeFirstPlayback(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Unix(1000, 0)
	hw := core.HWAccel{Name: AccelQSV, Device: "/dev/dri/renderD128", Encoders: []string{"h264_qsv"}}
	info := mustParse(t, "mkv_hevc_hdr10.json")
	opts := allow()
	opts.MaxHeight = 720
	decision := Decide(info, plexWeb, opts, Policy{})
	cache := newDecodeProbeCache(nil, "", "", "", nil)
	t.Cleanup(cache.close)
	cache.db, cache.build, cache.deviceIdentity, cache.nonblocking = db, "build", "device", true
	cache.buildOnce.Do(func() {})
	cache.now = func() time.Time { return now }
	f := qsvHDRTestFeatures(&qsvToneMapCache{cache})
	f.decode = cache
	st := &hardwareState{hw: hw, feat: f}
	plan := func() (string, qsvToneMapMethod, []string) {
		route, _ := liveDecodeAdmission(st, info.Video())
		tone := qsvToneMethodAt(f, hw, false, info.Video().Height)
		spec := baseSpec(info, decision)
		spec.Accel, spec.Features = hw, f
		return route, tone, buildArgs(spec)
	}
	wantRoute, wantTone, wantArgs := plan()
	if wantRoute != AccelQSV || wantTone != qsvToneMapOpenCL || !strings.Contains(strings.Join(wantArgs, " "), "-c:v h264_qsv") {
		t.Fatalf("fixture did not choose hardware decoding, tone mapping and encoding: %s/%s %v", wantRoute, wantTone, wantArgs)
	}
	key, _ := sourceQSVToneMapKey(hw, f)
	key.height = capabilitySampleHeight(info.Video().Height)
	retry := capabilityRetry{at: now.Add(-time.Minute), attempts: 1}
	cache.saveResult(key.capabilityKey(), false, noToneMethod+": driver rejected the test sample", retry)
	cache.saveResult(cache.key(hw, info.Video()), false, decodeFailurePrefix+noDecoder+"test rejected", retry)
	cache.loadStoredHardwareVerdicts(t.Context(), hw)
	gotRoute, gotTone, gotArgs := plan()
	if gotRoute != wantRoute || gotTone != wantTone || !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("expired tests changed first playback: decode %q -> %q, tone map %q -> %q, command changed=%v", wantRoute, gotRoute, wantTone, gotTone, !slices.Equal(gotArgs, wantArgs))
	}
}

func TestDecodeCapabilityPersistenceAndRecovery(t *testing.T) {
	db := store.OpenTest(t)
	binary := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(binary, []byte("build one"), 0600); err != nil {
		t.Fatal(err)
	}
	hw := core.HWAccel{Name: AccelVideoToolbox}
	video := &main10DecodeSample
	key := sourceDecodeKey(hw, video)
	now := time.Unix(100, 0)
	workDir := t.TempDir()
	newCache := func(r Runner) *decodeProbeCache {
		c := newDecodeProbeCache(r, binary, "ffprobe", workDir, map[string]bool{"libx265": true})
		c.db, c.now, c.node = db, func() time.Time { return now }, "node one"
		c.identity = func(context.Context) string { return "driver one" }
		t.Cleanup(c.close)
		return c
	}
	failRunner := &fakeRunner{runFunc: func(context.Context, Command) error {
		t.Error("valid stored result unexpectedly reprobed")
		return errors.New("unexpected probe")
	}}
	goodRunner := main10ProbeRunner(nil)
	c := newCache(goodRunner)
	c.identifyBuild()
	// This is the exact kind of key and reason written by the old code.
	host, _ := os.Hostname()
	legacy := fmt.Sprintf(`[3,%q,"videotoolbox","","hevc","main 10","yuv420p10le",10]`, host)
	if _, err := db.Exec(`INSERT INTO transcode_decode_caps(build, source, supported, reason) VALUES(?,?,0,?)`,
		c.build, legacy, "runtime decoder rejection"); err != nil {
		t.Fatal(err)
	}
	c.supports(hw, video)
	waitDecodeProbe(c, key)
	if !c.supports(hw, video) {
		t.Fatal("old poisoned verdict survived the upgrade")
	}
	c.close()

	// Confirm a bad stream using the known-good sample; the positive stays
	// visible while that controlled probe is running.
	started, release := make(chan struct{}), make(chan struct{})
	c = newCache(&fakeRunner{runFunc: func(ctx context.Context, cmd Command) error {
		if contains(cmd.Args, "-hwaccel") {
			close(started)
			<-release
		}
		return goodRunner.Run(ctx, cmd)
	}})
	c.supports(hw, video)
	waitDecodeProbe(c, key)
	c.reject(hw, video)
	<-started
	if !c.supports(hw, video) {
		t.Error("stream failure disabled hardware in another session")
	}
	close(release)
	waitDecodeProbe(c, key)
	c.close()

	c = newCache(failRunner)
	c.supports(hw, video)
	waitDecodeProbe(c, key)
	if !c.supports(hw, video) {
		t.Fatal("stream rejection replaced persisted success")
	}
	c.close()

	c = newCache(&fakeRunner{runFunc: func(ctx context.Context, cmd Command) error {
		if contains(cmd.Args, "-hwaccel") {
			return errors.New("device rejected the controlled sample")
		}
		return goodRunner.Run(ctx, cmd)
	}})
	c.supports(hw, video)
	waitDecodeProbe(c, key)
	c.reject(hw, video)
	waitDecodeProbe(c, key)
	if c.supports(hw, video) || !c.retries[key].at.Equal(now.Add(time.Minute)) {
		t.Fatal("controlled failure did not produce a temporary negative")
	}
	c.close()

	c = newCache(failRunner)
	c.supports(hw, video)
	waitDecodeProbe(c, key)
	if c.supports(hw, video) {
		t.Fatal("unexpired negative did not survive restart")
	}
	c.close()

	for _, tc := range []struct {
		name   string
		change func(*decodeProbeCache)
	}{
		{"new node", func(c *decodeProbeCache) { c.node = "node two" }},
		{"new driver", func(c *decodeProbeCache) { c.identity = func(context.Context) string { return "driver two" } }},
		{"new build", func(c *decodeProbeCache) {
			c.ffmpeg = filepath.Join(workDir, "ffmpeg-two")
			if err := os.WriteFile(c.ffmpeg, []byte("build two"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(goodRunner)
			tc.change(c)
			c.supports(hw, video)
			waitDecodeProbe(c, key)
			if !c.supports(hw, video) {
				t.Fatal("changed probe identity reused a previous negative")
			}
			c.close()
		})
	}

	c = newCache(goodRunner)
	c.supports(hw, video)
	waitDecodeProbe(c, key)
	now = now.Add(time.Minute)
	c.retryExpired()
	waitDecodeProbe(c, key)
	if !c.supports(hw, video) {
		t.Fatal("background retry did not recover the expired negative")
	}
}

func main10ProbeRunner(release <-chan struct{}) Runner {
	return &fakeRunner{runFunc: func(ctx context.Context, cmd Command) error {
		if release != nil {
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if strings.Contains(cmd.Path, "ffprobe") {
			_, err := io.WriteString(cmd.Stdout, `{"streams":[{"codec_name":"hevc","profile":"Main 10","pix_fmt":"yuv420p10le"}]}`)
			return err
		}
		return nil
	}}
}

func TestWindowsIntelDecodeFallsBackToVerifiedD3D11(t *testing.T) {
	good := main10ProbeRunner(nil)
	r := &fakeRunner{runFunc: func(ctx context.Context, cmd Command) error {
		switch argValue(cmd.Args, "-hwaccel") {
		case "qsv":
			return errors.New("QSV surface cannot be downloaded")
		case "d3d11va":
			if !contains(cmd.Args, intelD3D11Device) || argValue(cmd.Args, "-vf") != "hwdownload,format=p010le" {
				t.Error("D3D11 probe omitted the Intel device or Main10 download")
			}
		}
		return good.Run(ctx, cmd)
	}}
	c := newDecodeProbeCache(r, "ffmpeg", "ffprobe", t.TempDir(), map[string]bool{"libx265": true})
	t.Cleanup(c.close)
	c.goos = "windows"
	hw := core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}
	c.supports(hw, &main10DecodeSample)
	waitDecodeProbe(c, sourceDecodeKey(hw, &main10DecodeSample))
	if got := c.route(hw, &main10DecodeSample); got != "d3d11va" {
		t.Fatalf("decode route = %q, want d3d11va", got)
	}
}

// Indexed facts (Radarr/Sonarr) carry codec and bit depth only. They must
// resolve to the same capability as an ffprobed 4:2:0 source of that format,
// and never to a format decodeSample cannot reproduce.
func TestCompleteDecodeKey(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		in                    decodeKey
		codec, profile, pixel string
		depth                 int
		assumed, sampleAdmits bool
	}{
		{"hevc 10-bit, profile and chroma unknown", decodeKey{codec: "hevc", depth: 10}, "hevc", "main 10", "yuv420p10le", 10, true, true},
		{"hevc 8-bit", decodeKey{codec: "hevc", depth: 8}, "hevc", "main", "yuv420p", 8, true, true},
		{"h265 spelling", decodeKey{codec: "h265", depth: 10}, "hevc", "main 10", "yuv420p10le", 10, true, true},
		{"h264 8-bit", decodeKey{codec: "h264", depth: 8}, "h264", "high", "yuv420p", 8, true, true},
		{"h264 10-bit", decodeKey{codec: "h264", depth: 10}, "h264", "high 10", "yuv420p10le", 10, true, true},
		{"vp9 10-bit", decodeKey{codec: "vp9", depth: 10}, "vp9", "profile 2", "yuv420p10le", 10, true, true},
		{"av1 10-bit", decodeKey{codec: "av1", depth: 10}, "av1", "main", "yuv420p10le", 10, true, true},
		{"mpeg2 8-bit", decodeKey{codec: "mpeg2video", depth: 8}, "mpeg2video", "main", "yuv420p", 8, true, true},
		// A known 4:2:0 profile implies the chroma exactly.
		{"known profile, unknown chroma", decodeKey{codec: "hevc", profile: "main 10", depth: 10}, "hevc", "main 10", "yuv420p10le", 10, false, true},
		// A known 4:2:0 pixel format leaves only the profile; High covers Main and Baseline.
		{"known chroma, unknown profile", decodeKey{codec: "h264", pixel: "yuv420p", depth: 8}, "h264", "high", "yuv420p", 8, false, true},
		{"depth from pixel format", decodeKey{codec: "hevc", pixel: "p010le"}, "hevc", "main 10", "p010le", 10, false, true},
		// Formats that must stay on software decode.
		{"known 4:2:2 pixel format", decodeKey{codec: "hevc", pixel: "yuv422p10le", depth: 10}, "hevc", "", "yuv422p10le", 10, false, false},
		{"known 4:2:2 profile", decodeKey{codec: "h264", profile: "high 4:2:2", depth: 10}, "h264", "high 4:2:2", "", 10, false, false},
		{"hevc range extensions", decodeKey{codec: "hevc", profile: "rext", depth: 10}, "hevc", "rext", "", 10, false, false},
		{"12-bit", decodeKey{codec: "hevc", depth: 12}, "hevc", "", "", 12, false, false},
		{"unknown depth", decodeKey{codec: "hevc"}, "hevc", "", "", 0, false, false},
		{"mpeg4 part 2", decodeKey{codec: "mpeg4", depth: 8}, "mpeg4", "", "", 8, false, false},
		{"vc1", decodeKey{codec: "vc1", depth: 8}, "vc1", "", "", 8, false, false},
		{"mismatched depth and pixel", decodeKey{codec: "hevc", pixel: "yuv420p", depth: 10}, "hevc", "", "yuv420p", 10, false, false},
		// Complete facts are never rewritten.
		{"complete facts", decodeKey{codec: "h264", profile: "main", pixel: "yuv420p", depth: 8}, "h264", "main", "yuv420p", 8, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, assumed := completeDecodeKey(tc.in)
			want := decodeKey{codec: tc.codec, profile: tc.profile, pixel: tc.pixel, depth: tc.depth}
			if got != want || assumed != tc.assumed {
				t.Fatalf("completeDecodeKey(%+v) = %+v, %v; want %+v, %v", tc.in, got, assumed, want, tc.assumed)
			}
			if enc, _, _ := decodeSample(got); (enc != "") != tc.sampleAdmits {
				t.Fatalf("decodeSample(%+v) encoder %q, want admitted=%v", got, enc, tc.sampleAdmits)
			}
		})
	}
}

// #1742: a 4K HEVC Main10 file whose stored facts came from Radarr (no profile,
// no pixel format) decodes on the GPU once the GPU has passed the Main10 decode
// probe.
func TestIndexedSourceUsesStoredDecodeCapability(t *testing.T) {
	hw := core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128", Encoders: []string{"h264_vaapi"}}
	cache := newDecodeProbeCache(nil, "ffmpeg", "ffprobe", t.TempDir(), nil)
	t.Cleanup(cache.close)
	main10 := sourceDecodeKey(hw, &main10DecodeSample)
	cache.results[main10], cache.reasons[main10] = true, "hardware decode/download probe passed: vaapi"

	indexed := &core.StreamInfo{Type: "video", Codec: "hevc", BitDepth: 10, Width: 3840, Height: 2160, ColorTransfer: "smpte2084"}
	if got := sourceDecodeKey(hw, indexed); got != main10 {
		t.Fatalf("indexed key = %+v, want the Main10 key %+v", got, main10)
	}
	s := runSpec{Accel: hw, Info: core.MediaInfo{Streams: []core.StreamInfo{*indexed}}}
	s.Features.decode = cache
	if !s.canGPUDecode() {
		t.Fatal("indexed HEVC Main10 source was refused GPU decode")
	}
}

func TestSourceDecodeRefused(t *testing.T) {
	for _, tc := range []struct {
		stderr string
		want   bool
	}{
		{"[hevc @ 0x1] No support for codec hevc profile 4.\n[hevc @ 0x1] Failed setup for format vaapi: hwaccel initialisation returned error.", true},
		{"[hevc @ 0x1] Failed setup for format cuda: hwaccel initialisation returned error.", true},
		{"Device creation failed: -22.\nFailed to set value '/dev/dri/renderD128' for option 'vaapi_device': Invalid argument", false},
		{"Conversion failed!", false},
	} {
		if got := sourceDecodeRefused(tc.stderr); got != tc.want {
			t.Errorf("sourceDecodeRefused(%q) = %v, want %v", tc.stderr, got, tc.want)
		}
	}
}
