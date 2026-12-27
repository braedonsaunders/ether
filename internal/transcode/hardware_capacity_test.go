package transcode

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestHardwareCapacityHoldsUntilProcessExit(t *testing.T) {
	fake := newFakeRunner()
	waiting := make(chan struct{})
	log := slog.New(slog.NewTextHandler(&hardwareQueueLog{waiting: waiting}, nil))
	runner := hardwareRunner{Runner: fake, gate: &hardwareCapacity{}, log: log}
	other := hardwareRunner{Runner: fake, gate: runner.gate, log: log}
	heavy := Command{Args: []string{"-c:v", "hevc_vaapi", "-vaapi_device", "/dev/dri/renderD128"},
		hardwareLoad: hardwareLoad{width: 3840, height: 2160, tenBit: true}}
	light := Command{Args: []string{"-c:v", "h264_qsv", "-qsv_device", "/dev/dri/renderD128"},
		hardwareLoad: hardwareLoad{width: 1920, height: 1080}}
	// Use a controllable FFmpeg stand-in so the encoder stays charged even
	// after cancellation has been signaled but before process exit.
	child := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
	start := func(Command) (Process, error) { return child, nil }
	active, err := runner.startUsing(t.Context(), heavy, start)
	if err != nil {
		t.Fatal(err)
	}
	go active.Stop()
	<-child.kill

	result := make(chan *hardwareReservation, 1)
	go func() {
		res, _ := other.gate.acquire(t.Context(), light, log)
		result <- res
	}()
	<-waiting
	select {
	case <-result:
		t.Fatal("replacement admitted before the old encoder exited")
	default:
	}
	close(child.done)
	<-active.Done()
	if res := <-result; res == nil {
		t.Fatal("replacement was not admitted after process exit")
	} else {
		res.release()
	}

	failed := &fakeProc{done: make(chan struct{}), err: errors.New("driver failed")}
	p, err := runner.startUsing(t.Context(), heavy, func(Command) (Process, error) { return failed, nil })
	if err != nil {
		t.Fatal(err)
	}
	close(failed.done)
	<-p.Done()
	if _, err := other.gate.acquire(t.Context(), light, log); !errors.Is(err, ErrTooManyTranscodes) {
		t.Fatalf("same-device retry after failure: %v", err)
	}
	different := heavy
	different.Args = []string{"-c:v", "hevc_vaapi", "-vaapi_device", "/dev/dri/renderD199"}
	res, err := other.gate.acquire(t.Context(), different, log)
	if err != nil {
		t.Fatalf("different device blocked: %v", err)
	}
	res.release()
}

type hardwareQueueLog struct {
	waiting chan struct{}
	once    sync.Once
}

func (w *hardwareQueueLog) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "Waiting for the graphics processor") {
		w.once.Do(func() { close(w.waiting) })
	}
	return io.Discard.Write(p)
}

func TestHardwareEncodeWeight(t *testing.T) {
	hd := hardwareLoad{width: 1920, height: 1080}
	uhd := hardwareLoad{width: 3840, height: 2160, tenBit: true}
	if got := hd.weight(integratedEncodeBudget); got != 2 {
		t.Errorf("1080p 8-bit costs %d units, want 2", got)
	}
	if got := uhd.weight(integratedEncodeBudget); got != integratedEncodeBudget {
		t.Errorf("4K Main10 costs %d units, want all %d", got, integratedEncodeBudget)
	}
	hd.speed = 1.8
	if got := hd.weight(integratedEncodeBudget); got != integratedEncodeBudget {
		t.Errorf("measured 1.8x real-time route costs %d units, want all %d", got, integratedEncodeBudget)
	}
	_, _, weight := hardwareCommand(Command{Args: []string{"-hwaccel", "vaapi", "-c:v", "copy"}})
	if weight != 0 {
		t.Errorf("copy with hardware decode charged %d units", weight)
	}
}

func TestAMDVAAPIUHDDecodeReservationFollowsInputAndProcess(t *testing.T) {
	runner := hardwareRunner{gate: &hardwareCapacity{}, log: slog.New(slog.DiscardHandler)}
	args := []string{"-hwaccel", "vaapi", "-c:v", "hevc_vaapi"}
	cmd := Command{Args: args, hardwareDevice: "/dev/dri/renderD128",
		hardwareLoad: hardwareLoad{width: 852, height: 480, tenBit: true, amdUHDDecode: true}}
	ctx := t.Context()
	child := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
	active, err := runner.startUsing(ctx, cmd, func(Command) (Process, error) { return child, nil })
	if err != nil {
		t.Fatal(err)
	}
	go active.Stop()
	<-child.kill
	if _, err := runner.gate.acquire(ctx, cmd, runner.log); !errors.Is(err, errVAAPIUHDDecodeBusy) {
		t.Errorf("second UHD decoder while the first is stopping: %v", err)
	}
	raw := cmd
	raw.Args = args[:2]
	if _, err := runner.gate.acquire(ctx, raw, runner.log); !errors.Is(err, errVAAPIUHDDecodeBusy) {
		t.Errorf("decode-only UHD worker bypassed the occupied slot: %v", err)
	}

	for _, other := range []Command{
		{Args: args, hardwareDevice: "/dev/dri/renderD129", hardwareLoad: cmd.hardwareLoad},
		{Args: args[2:], hardwareDevice: cmd.hardwareDevice, hardwareLoad: cmd.hardwareLoad},
	} {
		res, err := runner.gate.acquire(ctx, other, runner.log)
		if err != nil {
			t.Error(err)
		}
		res.release()
	}
	close(child.done)
	<-active.Done()
	res, err := runner.gate.acquire(ctx, raw, runner.log)
	if err != nil {
		t.Fatal(err)
	}
	res.release()
}

func TestHardwareCapacitySharesRetiringPlaybackSlot(t *testing.T) {
	gate := &hardwareCapacity{}
	owner := hardwareOwner{&Manager{}, "viewer"}
	opening := Command{
		Args:          []string{"-hwaccel", "vaapi", "-c:v", "h264_vaapi"},
		hardwareLoad:  hardwareLoad{width: 426, height: 240, amdUHDDecode: true},
		hardwareOwner: owner,
		hardwareTry:   true,
	}
	log := slog.New(slog.DiscardHandler)
	ctx := t.Context()
	res, err := gate.acquire(ctx, opening, log)
	if err != nil {
		t.Fatal(err)
	}
	opening.hardwareReservation = res
	if err := res.borrow(opening); err != nil {
		t.Fatal(err)
	}
	res.release() // Retirement requested; the process still owns its claim.
	defer res.returnBorrowed()

	replacement := opening
	replacement.hardwareReservation = nil
	replacement.hardwareLoad.width, replacement.hardwareLoad.height = 1920, 1080
	replacement.hardwareLoad.speed = 1.5 // This route needs the full budget.
	if available, _ := gate.availability(replacement, log); !available {
		t.Fatal("outgoing rung blocked the replacement's route")
	}
	next, err := gate.acquire(ctx, replacement, log)
	if err != nil {
		t.Fatal(err)
	}
	device, _, _ := hardwareCommand(replacement)
	usage := next.state.usage(next.key)
	if usage.ownSlots != 1 || usage.ownWeight != integratedEncodeBudget || usage.otherSlots != 0 {
		t.Fatalf("overlapping claims must occupy one slot: %+v", usage)
	}
	other := replacement
	other.hardwareOwner.manager = &Manager{} // Another viewer can reuse the same session ID.
	if _, err := gate.acquire(ctx, other, log); !errors.Is(err, errVAAPIUHDDecodeBusy) {
		t.Fatalf("another viewer must still contend for UHD decode: %v", err)
	}
	next.release()
	if used := gate.otherLoad(device, other); used != 1 {
		t.Fatalf("retiring opening should retain its own weight after replacement release: %d", used)
	}
}

func TestLiveDecoderUpstreamFailureDoesNotCoolDownGPU(t *testing.T) {
	gate := &hardwareCapacity{}
	log := slog.New(slog.DiscardHandler)
	runner := hardwareRunner{gate: gate, log: log}
	d := &continuousDecoder{hardwareFault: make(chan struct{})}
	cmd := Command{
		Args:               []string{"-hwaccel", "vaapi", "-vaapi_device", "/dev/dri/renderD128"},
		hardwareDevice:     "/dev/dri/renderD128",
		hardwareBackend:    AccelVAAPI,
		hardwareDecodeOnly: true,
		hardwareTry:        true,
		hardwareOvercommit: true,
		hardwareRejectedParameters: func() bool {
			return d.unsupportedHardwareDecode() || !d.hasHardwareFault()
		},
	}
	child := &fakeProc{done: make(chan struct{}), err: errors.New("exit status 1")}
	p, err := runner.startUsing(t.Context(), cmd, func(Command) (Process, error) { return child, nil })
	if err != nil {
		t.Fatal(err)
	}
	// Simulate upstream HTTP 403 / disconnect with no GPU fault on stderr.
	close(child.done)
	<-p.Done()

	check := Command{Args: []string{"-c:v", "h264_vaapi", "-vaapi_device", "/dev/dri/renderD128"}, hardwareLoad: hardwareLoad{width: 1920, height: 1080}}
	if avail, _ := gate.availability(check, log); !avail {
		t.Fatal("upstream decoder failure poisoned GPU cooldown")
	}

	// Verify liveHardwareDecoder.Next does not reject the GPU route on upstream exit.
	closedDone := make(chan struct{})
	close(closedDone)
	d.continuousProcess = &continuousProcess{ctx: t.Context(), proc: p, done: closedDone, err: child.err, cancel: func() {}}
	d.frames = make(chan RawFrame)
	close(d.frames)
	d.readErr = child.err
	state := &LiveDecodeState{}
	lhd := &liveHardwareDecoder{
		hw:      &hardwareState{hw: core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128"}},
		accel:   core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128"},
		life:    t.Context(),
		request: DecoderRequest{LiveDecode: state},
	}
	lhd.current.Store(d)
	if _, err := lhd.Next(t.Context()); !errors.Is(err, child.err) {
		t.Fatalf("Next() err = %v, want %v", err, child.err)
	}
	if state.failover.failed[routeFor(lhd.accel)] {
		t.Fatal("upstream decoder failure wrongly rejected GPU route")
	}
}

func TestLiveDecoderHardwareFaultCoolsDownOnce(t *testing.T) {
	gate := &hardwareCapacity{}
	var buf syncBuffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	runner := hardwareRunner{gate: gate, log: log}
	d := &continuousDecoder{hardwareFault: make(chan struct{})}
	d.decodeHardwareFault.Store(true)
	d.faultReason = "The graphics hardware could not decode this video"
	close(d.hardwareFault)
	cmd := Command{
		Args:               []string{"-hwaccel", "vaapi", "-vaapi_device", "/dev/dri/renderD128"},
		hardwareDevice:     "/dev/dri/renderD128",
		hardwareBackend:    AccelVAAPI,
		hardwareDecodeOnly: true,
		hardwareTry:        true,
		hardwareOvercommit: true,
		hardwareRejectedParameters: func() bool {
			return d.unsupportedHardwareDecode() || !d.hasHardwareFault()
		},
	}
	child := &fakeProc{done: make(chan struct{}), err: errors.New("exit status 1")}
	p, err := runner.startUsing(t.Context(), cmd, func(Command) (Process, error) { return child, nil })
	if err != nil {
		t.Fatal(err)
	}
	close(child.done)
	<-p.Done()

	closedDone := make(chan struct{})
	close(closedDone)
	d.continuousProcess = &continuousProcess{ctx: t.Context(), proc: p, done: closedDone, err: child.err, cancel: func() {}}
	d.frames = make(chan RawFrame)
	close(d.frames)
	d.readErr = child.err
	lhd := &liveHardwareDecoder{
		manager:   &Manager{log: log, runner: runner},
		hw:        &hardwareState{hw: core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128"}},
		accel:     core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128"},
		life:      t.Context(),
		request:   DecoderRequest{LiveDecode: &LiveDecodeState{}},
		delivered: true,
	}
	lhd.current.Store(d)
	_, _ = lhd.Next(t.Context())
	if got := strings.Count(buf.String(), "Graphics processor paused after a conversion failed"); got != 1 {
		t.Fatalf("expected cooldown log once, got %d:\n%s", got, buf.String())
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSingleGPUNeverFallsBackToCPUOnCapacityOrCooldown(t *testing.T) {
	decode := fakeDecodeCapabilities{allow: func(core.HWAccel, *core.StreamInfo) bool { return true }}
	vaapi := &hardwareState{hw: core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128", Encoders: []string{"h264_vaapi"}}, feat: features{decode: decode}}
	gate := &hardwareCapacity{}
	log := slog.New(slog.DiscardHandler)
	runner := hardwareRunner{gate: gate, log: log}
	// Fill the entire 8-unit integrated budget and put the device in cooldown.
	blocker, err := gate.acquire(t.Context(), Command{
		Args:         []string{"-c:v", "h264_vaapi", "-vaapi_device", "/dev/dri/renderD128"},
		hardwareLoad: hardwareLoad{width: 3840, height: 2160, tenBit: true},
	}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.release()
	gate.mu.Lock()
	blocker.state.until = time.Now().Add(time.Minute)
	gate.mu.Unlock()

	m := &Manager{runner: runner, log: log}
	spec := runSpec{
		Info:     core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}},
		Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264"},
	}
	_, picked := m.selectRunHardware(vaapi, spec, nil, "live", func(*runSpec, *hardwareState) {})
	if picked.Accel.Name != AccelVAAPI || !picked.hardwareOvercommit {
		t.Fatalf("expected VAAPI with hardwareOvercommit=true, got accel=%q overcommit=%v", picked.Accel.Name, picked.hardwareOvercommit)
	}
	res, err := gate.acquire(t.Context(), Command{
		Args:               []string{"-c:v", "h264_vaapi", "-vaapi_device", "/dev/dri/renderD128"},
		hardwareDevice:     picked.Accel.Device,
		hardwareLoad:       picked.hardwareLoad(),
		hardwareTry:        true,
		hardwareOvercommit: picked.hardwareOvercommit,
	}, log)
	if err != nil {
		t.Fatalf("overcommit acquire failed: %v", err)
	}
	res.release()

	// Multi-GPU still spills over to an uncontended second GPU.
	nvenc := &hardwareState{hw: core.HWAccel{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}}, feat: features{decode: decode}}
	vaapiWithAlt := *vaapi
	vaapiWithAlt.alternatives = []*hardwareState{nvenc}
	_, spilled := m.selectRunHardware(&vaapiWithAlt, spec, nil, "live2", func(*runSpec, *hardwareState) {})
	if spilled.Accel.Name != AccelNVENC || spilled.hardwareOvercommit {
		t.Fatalf("expected multi-GPU spillover to NVENC, got accel=%q overcommit=%v", spilled.Accel.Name, spilled.hardwareOvercommit)
	}

	// AMD VCN UHD decode exclusivity must still be enforced even when overcommitting.
	uhdGate := &hardwareCapacity{}
	uhdArgs := []string{"-hwaccel", "vaapi", "-c:v", "hevc_vaapi", "-vaapi_device", "/dev/dri/renderD128"}
	uhdCmd := Command{Args: uhdArgs, hardwareDevice: "/dev/dri/renderD128", hardwareLoad: hardwareLoad{width: 1920, height: 1080, amdUHDDecode: true}}
	uhdActive, err := uhdGate.acquire(t.Context(), uhdCmd, log)
	if err != nil {
		t.Fatal(err)
	}
	defer uhdActive.release()
	uhdCmd.hardwareOvercommit = true
	if _, err := uhdGate.acquire(t.Context(), uhdCmd, log); !errors.Is(err, errVAAPIUHDDecodeBusy) {
		t.Fatalf("AMD UHD decode guard bypassed by overcommit: %v", err)
	}
}
