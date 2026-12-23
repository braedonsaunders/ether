package transcode

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func testHardwareIdentity(driver string) Option {
	return func(o *options) {
		o.hardwareIdentity = func() ([]string, error) { return []string{driver}, nil }
	}
}

func waitForHardwareCache(t *testing.T, ready func() bool) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-timer.C:
			t.Fatal("timed out waiting for the graphics cache worker")
		case <-tick.C:
		}
	}
}

func makeSavedHardware(t *testing.T, dir string) string {
	t.Helper()
	path := CapabilityCachePath(dir, "hardware.json")
	m := newDeferredManagerIn(t, newFakeRunner(), dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	waitForHardwareCache(t, func() bool { return hardwareBaselineComplete(m.currentHardware()) })
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	recordKey, snapshot, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
	if err != nil || recordKey == "" || len(snapshot.Devices) == 0 || snapshot.Devices[0].Hardware.Name != AccelVideoToolbox {
		t.Fatalf("initial graphics cache did not save the detected GPU: %v", err)
	}
	return path
}

func TestHardwareCacheMatchingRestartRunsNoProbes(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	fr := newFakeRunner()
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
	if hw := m.HWAccel(); hw.Name != AccelVideoToolbox || len(hw.Encoders) == 0 || fr.commands() != 0 {
		t.Fatalf("restored hardware = %s with %v, commands = %d", hw.Name, hw.Encoders, fr.commands())
	}
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	if m.HardwareCapabilityKey() == "" || !m.hardware().feat.hasFilter("zscale") {
		t.Fatal("the matched cache did not restore the verified features")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if n := fr.commands(); n != 0 {
		t.Fatalf("matching restart ran %d probe commands", n)
	}
}

func TestHardwareCacheDriverChangeWaitsUntilQuiet(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	var idle atomic.Bool
	fr := newFakeRunner()
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path),
		testHardwareIdentity("GPU:driver2"), WithHardwareProbeIdle(idle.Load))
	m.StartHardwareDetection()
	info := mustParse(t, "mkv_hevc_hdr10.json")
	m.Decide(info, plexWeb, allow())
	if hw := m.HWAccel(); hw.Name != AccelNone || fr.commands() != 0 || m.HardwareCompatibilityKey() != "" || m.HardwareCapabilityKey() != "" {
		t.Fatalf("busy restart used the incompatible GPU: %s, %d commands", hw.Name, fr.commands())
	}
	idle.Store(true)
	awaitHardwareDetection(t, m)
	if fr.commands() == 0 || m.HardwareCapabilityKey() == "" {
		t.Fatal("driver change did not trigger a background refresh")
	}
}

func TestHardwareCacheUpgradeKeepsVerifiedGraphicsUntilQuiet(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	old, saved, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
	if err != nil || old == "" || saved.Compatibility == "" {
		t.Fatalf("saved identity is incomplete: %v", err)
	}
	var idle atomic.Bool
	fr := newFakeRunner()
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path),
		WithCapabilityIdentity("", "updated-release"), testHardwareIdentity("GPU:driver1"), WithHardwareProbeIdle(idle.Load))
	m.StartHardwareDetection()
	if hw := m.HWAccel().Name; hw != AccelVideoToolbox || m.HardwareCompatibilityKey() != saved.Compatibility ||
		m.HardwareCapabilityKey() != "" || fr.commands() != 0 {
		t.Fatalf("busy upgrade did not retain the verified graphics: %s, %d commands", hw, fr.commands())
	}
	idle.Store(true)
	awaitHardwareDetection(t, m)
	if got := m.HardwareCapabilityKey(); got == "" || got == old || m.HardwareCompatibilityKey() != saved.Compatibility || fr.commands() == 0 {
		t.Fatal("idle update did not replace only the versioned identity")
	}
}

func TestHardwareCacheOffDiscardsSavedGPU(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	fr := newFakeRunner()
	m := newDeferredManagerConfigured(t, fr, dir, config.Transcode{HWAccel: AccelNone},
		WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
	if hw := m.HWAccel().Name; hw != AccelNone || m.HardwareCompatibilityKey() != "" || fr.commands() != 0 {
		t.Fatalf("switching graphics off reused hardware %s or started a probe", hw)
	}
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	if hw := m.HWAccel().Name; hw != AccelNone {
		t.Fatalf("hardware detection with graphics switched off selected %s", hw)
	}
	dir = t.TempDir()
	busy := newDeferredManagerIn(t, newFakeRunner(), dir, WithHardwareCapabilityCache(makeSavedHardware(t, dir)),
		testHardwareIdentity("GPU:driver1"), WithHardwareProbeIdle(func() bool { return false }))
	busy.UpdateConfig(config.Transcode{HWAccel: AccelNone, TempDir: filepath.Join(dir, "tmp")})
	if hw := busy.HWAccel().Name; hw != AccelNone || busy.HardwareCompatibilityKey() != "" {
		t.Fatalf("switching off the current device still selects %s", hw)
	}
}

func TestHardwareCacheOffFreshAndRestoredExcludeOpenCL(t *testing.T) {
	dir := t.TempDir()
	path := CapabilityCachePath(dir, "hardware.json")
	newOff := func(fr *fakeRunner) *Manager {
		return newDeferredManagerConfigured(t, fr, dir, config.Transcode{HWAccel: AccelNone}, WithHardwareCapabilityCache(path),
			func(o *options) {
				o.hardwareIdentity = func() ([]string, error) {
					t.Error("graphics Off queried the device identity")
					return nil, nil
				}
			})
	}
	fr := newFakeRunner()
	fr.hwaccels = "Hardware acceleration methods:\nopencl\n"
	fr.filters = "Filters:\n .. tonemap_opencl VV->V     GPU tone mapping\n"
	m := newOff(fr)
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	if _, enabled := cpuToneMap(m.hardware().feat); enabled {
		t.Fatal("graphics Off selected the OpenCL mapper")
	}
	for _, args := range fr.runCalls {
		if hasArg(args, "-hwaccels") || hasArg(args, "-init_hw_device") {
			t.Fatalf("graphics Off ran a hardware command: %v", args)
		}
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	key, saved, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
	if err != nil || len(saved.Devices) != 1 {
		t.Fatalf("cannot reopen CPU snapshot: %v", err)
	}
	saved.Devices[0].Features.HWAccels = map[string]bool{"opencl": true}
	yes := true
	saved.Devices[0].Features.OpenCL = &yes
	if err := WriteCapabilityCache(path, hardwareCacheVersion, key, saved); err != nil {
		t.Fatal(err)
	}
	fr = newFakeRunner()
	reopened := newOff(fr)
	reopened.StartHardwareDetection()
	awaitHardwareDetection(t, reopened)
	if _, enabled := cpuToneMap(reopened.hardware().feat); enabled || fr.commands() != 0 {
		t.Fatal("graphics Off reused an older OpenCL verdict or started a probe")
	}
}

func TestHardwareCacheOwnerRetestWaitsUntilQuiet(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	var idle atomic.Bool
	fr := newFakeRunner()
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path),
		testHardwareIdentity("GPU:driver1"), WithHardwareProbeIdle(idle.Load))
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	old := m.HardwareCapabilityKey()
	m.RetestHardware()
	waitForHardwareCache(t, func() bool {
		_, record, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
		return err == nil && record.Invalidated
	})
	if old == "" || m.HardwareRetestEpoch() != 1 || m.HardwareCapabilityKey() != "" || fr.commands() != 0 {
		t.Fatal("Re-test did not invalidate the cache while keeping the current GPU available")
	}
	idle.Store(true)
	waitForHardwareCache(t, func() bool { return m.HardwareCapabilityKey() == old })
	if fr.commands() == 0 {
		t.Fatal("Re-test reused the invalidated result")
	}
}

func TestHardwareCacheRuntimeDeviceFailureFallsBackDuringSamePlay(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	var idle atomic.Bool
	var fingerprints atomic.Int64
	fr := newFakeRunner()
	fr.failEncode = map[string]bool{"h264_videotoolbox": true, "hevc_videotoolbox": true}
	fr.hwaccels = ""
	fr.failStart = func(args []string) (string, bool) {
		if argValue(args, "-c:v") == "h264_videotoolbox" {
			return "Device creation failed: no graphics device", true
		}
		return "", false
	}
	identity := func(o *options) {
		o.hardwareIdentity = func() ([]string, error) {
			fingerprints.Add(1)
			return []string{"GPU:driver1"}, nil
		}
	}
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), identity, WithHardwareProbeIdle(idle.Load))
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	savedKey := m.HardwareCapabilityKey()
	if savedKey == "" {
		t.Fatal("the verified GPU result was not restored")
	}
	m.mu.Lock()
	startupEpoch := m.hwDetect.epoch
	m.mu.Unlock()
	req := transcodeRequest(t, "stale-gpu")
	session := startSession(t, m, req)
	if res := get(t, session, 0); res.Code != 200 {
		t.Fatalf("first segment after GPU removal = %d: %s", res.Code, res.Body.String())
	}
	fr.mu.Lock()
	sawGPU, sawCPU := false, false
	for _, args := range fr.starts {
		sawGPU = sawGPU || argValue(args, "-c:v") == "h264_videotoolbox"
		sawCPU = sawCPU || argValue(args, "-c:v") == "libx264"
	}
	probesDuringPlay := 0
	for _, args := range fr.runCalls {
		if hasArg(args, "-version") || hasArg(args, "-filters") || hasArg(args, "-encoders") {
			probesDuringPlay++
		}
	}
	fr.mu.Unlock()
	if !sawGPU || !sawCPU || probesDuringPlay != 0 {
		t.Fatalf("same play: GPU tried = %t, CPU tried = %t, probe commands = %d", sawGPU, sawCPU, probesDuringPlay)
	}
	waitForHardwareCache(t, func() bool {
		_, record, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
		return err == nil && record.Invalidated
	})
	m.mu.Lock()
	epoch := m.hwDetect.epoch
	m.mu.Unlock()
	if m.HardwareCapabilityKey() != "" || m.HardwareCompatibilityKey() != "" || m.HWAccel().Name != AccelNone ||
		epoch != startupEpoch || fingerprints.Load() != 1 {
		t.Fatal("playback queued detection or kept using disproven graphics facts")
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	// A real device fault starts a cooldown longer than this test's deadline.
	// Let the quiet worker reach the capacity wait, then expire the cooldown
	// on this manager's private fake-runner gate and wake the waiting probe.
	gate := m.hwGate
	device, _, _ := hardwareCommand(Command{Args: []string{"-c:v", "h264_videotoolbox"}})
	gate.mu.Lock()
	state := gate.devices[device]
	cooling := state != nil && time.Now().Before(state.until)
	gate.mu.Unlock()
	if !cooling {
		t.Fatal("the failed GPU did not enter cooldown")
	}
	idle.Store(true)
	waitForHardwareCache(t, func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.changed != nil
	})
	if m.HardwareCapabilityKey() != "" {
		t.Fatal("the worker published a result before probing the cooling device")
	}
	gate.mu.Lock()
	state.until = time.Time{}
	close(gate.changed)
	gate.changed = nil
	gate.mu.Unlock()

	waitForHardwareCache(t, func() bool { return m.HardwareCapabilityKey() == savedKey })
	if hw := m.HWAccel(); hw.Name != AccelNone {
		t.Fatalf("after refresh hardware = %s, want CPU", hw.Name)
	}
	waitForHardwareCache(t, func() bool {
		key, record, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
		return err == nil && key == savedKey && !record.Invalidated &&
			len(record.Devices) == 1 && record.Devices[0].Hardware.Name == AccelNone
	})
}

func TestHardwareCacheCorruptOrOldFileStartsOnCPU(t *testing.T) {
	for label, contents := range map[string]string{
		"truncated": `{"version":1,"key":"test"`,
		"old":       `{"version":0,"key":"test","result":{}}`,
	} {
		t.Run(label, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "hardware.json")
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			fr := newFakeRunner()
			m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
			if got := m.HWAccel().Name; got != AccelNone || fr.commands() != 0 {
				t.Fatalf("startup with invalid cache selected %s, ran %d commands", got, fr.commands())
			}
			m.StartHardwareDetection()
			awaitHardwareDetection(t, m)
			if got := m.HWAccel().Name; got != AccelVideoToolbox {
				t.Fatalf("background refresh selected %s", got)
			}
		})
	}
}

func TestHardwareCacheCodecObservationDoesNotQueuePlaybackProbes(t *testing.T) {
	fr := newFakeRunner()
	fr.probeJSON = []string{`{"streams":[{"codec_name":"av1","profile":"Main","pix_fmt":"yuv420p10le","width":3840,"height":2160}]}`}
	fr.runFunc = func(ctx context.Context, cmd Command) error {
		if argValue(cmd.Args, "-hwaccel") == "qsv" {
			return nil
		}
		return errUnhandled
	}
	c := newDecodeProbeCache(fr, "ffmpeg", "ffprobe", t.TempDir(), map[string]bool{"libaom-av1": true})
	t.Cleanup(c.close)
	c.nonblocking = true
	hw := core.HWAccel{Name: AccelQSV}
	st := &hardwareState{hw: hw, feat: features{decode: c}}
	v := &core.StreamInfo{Codec: "av1", Profile: "main", PixelFormat: "yuv420p10le", BitDepth: 10, Width: 3840, Height: 2160}
	key := c.key(hw, v)
	if ok := st.feat.decodeAllowed(hw, v, time.Second, false); ok {
		t.Fatal("an unmeasured format was admitted to hardware for VOD")
	}
	if route, software := liveDecodeAdmission(st, v); route != "" || !software {
		t.Fatalf("unmeasured live format selected %q, software = %t", route, software)
	}
	if len(c.observed) != 1 || c.pending[key] != nil || c.running || fr.commands() != 0 {
		t.Fatal("playback started or queued a graphics check")
	}
	c.checkObserved()
	waitForHardwareCache(t, func() bool { return hardwareBaselineComplete(st) })
	count := fr.commands()
	if route, software := liveDecodeAdmission(st, v); route != "qsv" || software || count == 0 || fr.commands() != count {
		t.Fatalf("after the idle check the route is %q, software = %t, commands = %d", route, software, count)
	}
}

func TestHardwareCacheDolbyVisionUsesDistinctVerifiedSamples(t *testing.T) {
	c := &decodeProbeCache{nonblocking: true}
	hw := core.HWAccel{Name: AccelVAAPI}
	v := core.StreamInfo{Codec: "hevc", Profile: "main 10", PixelFormat: "yuv420p10le", BitDepth: 10, Width: 3840, Height: 2160, ColorTransfer: "smpte2084"}
	hdr := c.key(hw, &v)
	v.DolbyVision = true
	v.DolbyVisionProfile, v.DolbyVisionCompatibilityID = 8, 1
	dv := c.key(hw, &v)
	if hdr == dv || dolbyDecodeSampleProfile(dv.variant) != "8.1" {
		t.Fatalf("HDR10 and Dolby Vision shared a probe: HDR=%+v Dolby=%+v", hdr, dv)
	}
	if decodeSampleMatchesSizeAndTransfer("3840x2160", 1920, 1080, "smpte2084", dv.variant) ||
		decodeSampleMatchesSizeAndTransfer("3840x2160", 3840, 2160, "arib-std-b67", dv.variant) {
		t.Fatal("a Dolby Vision 8.1 sample accepted unexpected geometry or transfer")
	}
}

func TestHardwareCacheKeepsExistingDecodeVerdictsDuringUpgrade(t *testing.T) {
	c := newDecodeProbeCache(newFakeRunner(), "ffmpeg", "ffprobe", t.TempDir(), nil)
	t.Cleanup(c.close)
	c.nonblocking = true
	hw := core.HWAccel{Name: AccelAMF}
	v := &core.StreamInfo{Codec: "hevc", Profile: "main 10", PixelFormat: "yuv420p10le", BitDepth: 10, Width: 3840, Height: 2160}
	key := sourceDecodeKey(hw, v)
	c.results[key] = true
	c.reasons[key] = "stored: hardware decode/download probe passed: dxva2"
	if !c.supports(hw, v) || c.route(hw, v) != "dxva2" {
		t.Fatal("existing codec verdict and decode route were lost during upgrade")
	}
	sized := c.key(hw, v)
	c.results[sized] = false
	c.reasons[sized] = "sample encoding failed"
	if !c.supports(hw, v) || c.route(hw, v) != "dxva2" {
		t.Fatal("an inconclusive new probe displaced an existing decoder verdict")
	}
	c.reasons[sized] = decodeFailurePrefix + "device rejected the size"
	if c.supports(hw, v) || c.route(hw, v) != "" {
		t.Fatal("an actual failed size-specific device probe was masked")
	}
}

func TestHardwareCacheRestoresVAAPIDeviceFactsForPlayback(t *testing.T) {
	restored := saveHardwareFeatures(features{drm: &drmGraphicsFacts{Vendor: "amd", VCNMajor: 3}}).restore()
	hw := core.HWAccel{Name: AccelVAAPI, Device: "/nonexistent-test-device"}
	v := &core.StreamInfo{Codec: "hevc", BitDepth: 10, Width: 3840, Height: 2160}
	if !restored.amdVAAPIUHDHEVC(hw, v) || !restored.drmGraphics(hw).main10Unsafe() {
		t.Fatal("playback ignored the saved decoder guard for this device")
	}
}

func TestHardwareCachePlaybackDoesNotWaitForProbeDrain(t *testing.T) {
	var gate calibrationGate
	ctx, finish := gate.waitIdleFor(t.Context(), false)
	if finish == nil {
		t.Fatal("background probe failed to acquire the idle host")
	}
	defer func() {
		if finish != nil {
			finish()
		}
	}()
	viewer := make(chan struct{})
	go func() {
		release := gate.beginEncode()
		release()
		close(viewer)
	}()
	select {
	case <-viewer:
	case <-time.After(time.Second):
		t.Fatal("playback waited for a canceled probe process")
	}
	if ctx.Err() != context.Canceled {
		t.Fatal("playback did not preempt the background probe")
	}
	completed := finish()
	finish = nil
	if completed {
		t.Fatal("a preempted probe could publish its measurement")
	}
}

func TestHardwareCachePreemptedToneProbeRetriesWithoutFailure(t *testing.T) {
	var gate calibrationGate
	c := newDecodeProbeCache(nil, "", "", t.TempDir(), nil)
	defer c.close()
	c.nonblocking = true
	c.analysis = func(ctx context.Context) (context.Context, func() bool) { return gate.waitIdleFor(ctx, false) }
	key := decodeKey{operation: "hdr-to-sdr", accel: AccelQSV}
	started, preempted := make(chan struct{}), make(chan struct{})
	attempts := 0
	c.mu.Lock()
	c.observeLocked(key, func(ctx context.Context) (bool, string) {
		attempts++
		if attempts == 1 {
			close(started)
			<-ctx.Done()
			close(preempted)
			return false, "canceled"
		}
		return true, "vpp: sample passed"
	}, false)
	c.mu.Unlock()
	c.checkObserved()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("tone check did not start")
	}
	resume := sync.OnceFunc(gate.beginEncode())
	defer resume()
	select {
	case <-preempted:
	case <-time.After(5 * time.Second):
		t.Fatal("playback failed to cancel the sample")
	}
	c.mu.Lock()
	_, published := c.results[key]
	c.mu.Unlock()
	if published {
		t.Fatal("an interrupted sample changed the device verdict")
	}
	resume()
	waitForHardwareCache(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.results[key] && c.pending[key] == nil
	})
}

func TestHardwareCacheSharedWorkerRelaysMeasurements(t *testing.T) {
	parent := &Manager{}
	parent.opts.hardwareCachePath = "managed"
	private := &Manager{}
	private.opts.hardwareSource = parent
	hw := core.HWAccel{Name: AccelVAAPI, Device: "same-device"}
	makeState := func(m *Manager) *hardwareState {
		st := &hardwareState{hw: hw}
		st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
		t.Cleanup(st.vaapiSpeed.close)
		m.state.Store(st)
		return st
	}
	from, to := makeState(private), makeState(parent)
	key := vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"}, input: 2160, output: 1080}
	if _, done := from.vaapiSpeed.demand(key); done != nil || len(to.vaapiSpeed.observed) != 0 {
		t.Fatal("a private playback measurement started work on demand")
	}
	relaySharedObservations(from, to)
	if !to.vaapiSpeed.observed[key] || from.vaapiSpeed.observed[key] || to.vaapiSpeed.runs[key] != nil {
		t.Fatal("the private worker did not pass the format to the parent's quiet scheduler")
	}
}
