package transcode

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
			e.setChild(child)
			e.index.setStart(time.Unix(1000, 0))
			init := testInit("vide", 90000, 0, avc1Entry(1280, 720, 0x64, 0, 0x28))
			publish := func(n int64) {
				e.store.put(InitSegmentName, init)
				e.store.put(e.index.ts(n), []byte("ts"))
				e.store.put(e.index.mp4(n), []byte("m4s"))
			}
			publish(0)
			oldRun := e.store.run
			queued := e.Retune(RetuneStep{BitrateKbps: 2000}, RetuneStep{BitrateKbps: 3000})
			original := runner.starts[0]
			original.exit(encodeError)
			offset0, _ := continuousSegmentFrames(req.Source, req.SegmentDuration, req.LiveSource, 0)
			offset1, _ := continuousSegmentFrames(req.Source, req.SegmentDuration, req.LiveSource, 1)
			tick := offset1 - offset0 + 17
			if err := e.recoverFromEncoderFailure(&child, tick); err != nil {
				t.Fatalf("same-device recovery failed: %v", err)
			}
			if e.currentChild() != child || e.skipped != 17 || e.retunes.pending == nil || e.retunes.pending.done != queued {
				t.Fatal("recovery lost the encoder clock or a queued bitrate change")
			}
			latePut := httptest.NewRequest(http.MethodPut, "/"+oldRun+"/"+e.index.ts(1), strings.NewReader("old media"))
			refused := httptest.NewRecorder()
			e.store.serveHTTP(refused, latePut)
			if refused.Code != http.StatusGone {
				t.Fatalf("retired encoder can still write: HTTP %d", refused.Code)
			}
			publish(1)
			e.index.refresh()
			published := e.index.Since(-1, 8)
			if len(published) != 2 || published[0].Generation == published[1].Generation ||
				!published[0].Start.Add(published[0].Duration).Equal(published[1].Start) {
				t.Fatalf("replacement cut the published clock or reused the old generation: %+v", published)
			}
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
			if !held || runner.peak != 1 || child.startSeq != 1 || child.startTick != tick {
				t.Fatalf("slot held=%v, peak processes=%d, resume seq=%d tick=%d", held, runner.peak, child.startSeq, child.startTick)
			}
			t.Logf("same device %s, one process and slot, target %s -> %s, peak %s, buffer %s", device,
				argValue(a, "-b:v"), argValue(b, "-b:v"), argValue(b, "-maxrate"), argValue(b, "-bufsize"))
			// A planned bitrate change starts in its ordinary mode. Returning
			// to the original rate uses its cached VBR plan directly.
			child.retire()
			offset2, _ := continuousSegmentFrames(req.Source, req.SegmentDuration, req.LiveSource, 2)
			e.req.Decision.BitrateKbps = 2000
			child, err = e.startOrdinaryChild(2, offset2-offset0+17, offset2-offset0)
			if err != nil || child.qsvCappedVBR || argValue(runner.starts[2].cmd.Args, "-qsv_device") != device {
				t.Fatalf("a planned bitrate change inherited VBR or switched device: %v", err)
			}
			child.retire()
			e.req.Decision.BitrateKbps = req.Decision.BitrateKbps
			child, err = e.startOrdinaryChild(2, offset2-offset0+17, offset2-offset0)
			if err != nil || argValue(runner.starts[3].cmd.Args, "-b:v") != argValue(b, "-b:v") {
				t.Fatalf("the next start did not retain capped VBR: %v", err)
			}
			e.setChild(child)
			plan := child.qsvPlan
			other := e.hw.alternatives[0].hw
			variants := []struct {
				accel core.HWAccel
				plan  continuousQSVRoute
			}{
				{e.hw.hw, continuousQSVPlan(e.hw.hw, "hevc_qsv", plan.height, req)},
				{other, continuousQSVPlan(other, plan.encoder, plan.height, req)},
				{e.hw.hw, continuousQSVPlan(e.hw.hw, plan.encoder, 480, req)},
			}
			for _, shape := range variants {
				if m.continuousQSVMode(shape.accel, shape.plan) != continuousQSVDefault {
					t.Fatalf("a different device, codec or cap inherited the failed mode: %+v", shape.plan)
				}
			}
			runner.starts[3].exit(encodeError)
			if err := e.recoverFromEncoderFailure(&child, offset2-offset0+20); err != nil {
				t.Fatal(err)
			}
			if len(runner.starts) != 5 || runner.peak != 1 || argValue(runner.starts[4].cmd.Args, "-qsv_device") != otherDevice {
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
