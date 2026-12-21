package transcode

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type channelQSVTestRunner struct {
	*fakeRunner
	mu     sync.Mutex
	starts []*channelQSVTestProcess
	active int
	peak   int
}

type channelQSVTestProcess struct {
	*fakeProc
	runner *channelQSVTestRunner
	cmd    Command
	once   sync.Once
}

func (r *channelQSVTestRunner) Start(cmd Command) (Process, error) {
	p := &channelQSVTestProcess{fakeProc: &fakeProc{done: make(chan struct{})}, runner: r, cmd: cmd}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.starts = append(r.starts, p)
	r.active++
	r.peak = max(r.peak, r.active)
	return p, nil
}

func (p *channelQSVTestProcess) exit(stderr string) {
	p.once.Do(func() {
		if stderr != "" {
			_, _ = io.WriteString(p.cmd.Stderr, stderr+"\n")
			p.err = errors.New("FFmpeg encoder stopped")
		}
		p.runner.mu.Lock()
		p.runner.active--
		p.runner.mu.Unlock()
		close(p.done)
	})
}

func (p *channelQSVTestProcess) Stop() { p.exit("") }

func TestContinuousQSVRateRecoveryKeepsCapAndSlot(t *testing.T) {
	const device = "/dev/dri/renderD129"
	const otherDevice = "/dev/dri/renderD130"
	const encodeError = "[h264_qsv] Error during encoding: device failed (-17)"
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprintf("provider=%t", live), func(t *testing.T) {
			runner := &channelQSVTestRunner{fakeRunner: newFakeRunner()}
			m := newTestManager(t, runner.fakeRunner, config.Transcode{MaxTranscodes: 1}, WithoutHWDetection(), WithRunner(runner))
			m.editTestState(func(st *hardwareState) {
				st.hw = core.HWAccel{Name: AccelQSV, Device: device, Encoders: []string{"h264_qsv", "hevc_qsv"},
					QSVBitrateModes: map[string][]string{"h264_qsv": {qsvVBR}, "hevc_qsv": {qsvVBR}}}
				other := *st
				other.hw.Device = otherDevice
				st.alternatives = []*hardwareState{&other}
			})
			req := EncoderRequest{
				Source:          RawFormat{Width: 1920, Height: 1080, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"},
				Decision:        core.Decision{VideoCodec: "h264", AudioCodec: "aac", BitrateKbps: 3000, MaxHeight: 720},
				SegmentDuration: 2 * time.Second, LiveSource: live,
			}
			ctx, slot, release, err := m.acquireChannelSlot(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			e := &continuousEncoder{m: m, hw: m.hardware(), slot: slot,
				continuousProcess: &continuousProcess{ctx: ctx}, dir: t.TempDir(), stream: newContinuousFanout(), req: req}
			e.index = newContinuousSegmentIndex(e)
			e.store, err = newContinuousStore(e.dir, 4, e.index.kick)
			if err != nil {
				t.Fatal(err)
			}
			defer e.store.close()
			child, err := e.startOrdinaryChild(0, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { child.retire() }()
			original := runner.starts[0]
			original.exit(encodeError)
			failure := child.failure()
			child.retire()
			resumed, err := e.tryContinuousQSVRecovery(child, failure, 1, 20, 7)
			if err != nil || resumed == nil {
				t.Fatalf("same-device recovery failed: %v", err)
			}
			child = resumed
			retry := runner.starts[1]
			a, b := original.cmd.Args, retry.cmd.Args
			if argValue(a, "-b:v") != argValue(a, "-maxrate") || argValue(b, "-b:v") == argValue(b, "-maxrate") || hasArg(b, "-global_quality") {
				t.Fatalf("expected CBR to capped VBR, original=%v retry=%v", a, b)
			}
			for _, arg := range []string{"-c:v", "-qsv_device", "-vf", "-maxrate", "-bufsize"} {
				if argValue(a, arg) == "" || argValue(a, arg) != argValue(b, arg) {
					t.Fatalf("%s changed from %q to %q", arg, argValue(a, arg), argValue(b, arg))
				}
			}
			m.mu.Lock()
			held := len(m.slotHolders) == 1 && m.slotHolders[0] == slot && !slot.released
			m.mu.Unlock()
			if !held || runner.peak != 1 || child.startSeq != 1 || child.startTick != 20 {
				t.Fatalf("slot held=%v, peak processes=%d, resume seq=%d tick=%d", held, runner.peak, child.startSeq, child.startTick)
			}
			t.Logf("same device %s, one process and slot, target %s -> %s, peak %s, buffer %s", device,
				argValue(a, "-b:v"), argValue(b, "-b:v"), argValue(b, "-maxrate"), argValue(b, "-bufsize"))
			// A new child uses the qualified rate directly. The sibling codec
			// and the other render node retain their original selection.
			child.retire()
			child, err = e.startOrdinaryChild(1, 20, 7)
			if err != nil || argValue(runner.starts[2].cmd.Args, "-b:v") != argValue(b, "-b:v") {
				t.Fatalf("the next start did not retain capped VBR: %v", err)
			}
			plan := child.qsvPlan
			other := e.hw.alternatives[0].hw
			variants := []struct {
				accel core.HWAccel
				plan  continuousQSVRoute
			}{
				{e.hw.hw, continuousQSVRoute{plan.route, "hevc_qsv", plan.height, plan.rate}},
				{other, continuousQSVRoute{routeFor(other), plan.encoder, plan.height, plan.rate}},
				{e.hw.hw, continuousQSVRoute{plan.route, plan.encoder, 480, plan.rate}},
				{e.hw.hw, continuousQSVRoute{plan.route, plan.encoder, plan.height, rateControl{MaxrateKbps: 2500}}},
			}
			for _, shape := range variants {
				if m.continuousQSVMode(shape.accel, shape.plan) != continuousQSVDefault {
					t.Fatalf("a different device, codec or cap inherited the failed mode: %+v", shape.plan)
				}
			}
			runner.starts[2].exit(encodeError)
			failure = child.failure()
			child.retire()
			if repeated, err := e.tryContinuousQSVRecovery(child, failure, 1, 21, 7); repeated != nil || err != nil {
				t.Fatalf("unexpected second same-device retry: %v", err)
			}
			fallback, err := e.startOrdinaryChild(1, 21, 7)
			if err != nil {
				t.Fatal(err)
			}
			child = fallback
			if len(runner.starts) != 4 || argValue(runner.starts[3].cmd.Args, "-qsv_device") != otherDevice {
				t.Fatal("VBR failure did not fall back exactly once to the next device")
			}
		})
	}
}

func TestContinuousQSVRetryNeedsQualifiedModeAndEncodeFailure(t *testing.T) {
	const encoder = "h264_qsv"
	m := &Manager{}
	accel := core.HWAccel{Name: AccelQSV, Device: "/dev/dri/renderD129", QSVBitrateModes: map[string][]string{encoder: {qsvVBR}}}
	plan := continuousQSVRoute{route: routeFor(accel), encoder: encoder}
	for _, stderr := range []string{"Error during encoding: device lost (-13)", "Device setup failed", "Error decoding stream", "Broken pipe"} {
		if m.noteContinuousQSVFailure(accel, plan, false, stderr) || m.continuousQSVMode(accel, plan) != continuousQSVDefault {
			t.Fatalf("unrelated failure %q changed the QSV mode", stderr)
		}
	}
	accel.QSVBitrateModes[encoder] = []string{qsvICQ, qsvLA}
	if m.noteContinuousQSVFailure(accel, plan, false, "Invalid FrameType:0") {
		t.Fatal("an unprobed mode was eligible for a capped retry")
	}
	accel.QSVBitrateModes[encoder] = []string{qsvVBR}
	if !m.noteContinuousQSVFailure(accel, plan, false, "Invalid FrameType:0") {
		t.Fatal("an Intel rate-control failure did not qualify for retry")
	}
}
