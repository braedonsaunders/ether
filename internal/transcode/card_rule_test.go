package transcode

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
)

// Only a format that no card can be given, or the driver's own word that it has no
// decoder for it, keeps a film or a channel off the card.
func TestTheCardDecodesWhatItsDriverCan(t *testing.T) {
	const busy = "[hevc @ 0x1] Failed setup for format vaapi: hwaccel initialisation returned error."
	video := func(codec, profile, pixel string, depth int) core.StreamInfo {
		return core.StreamInfo{Type: "video", Codec: codec, Profile: profile, PixelFormat: pixel, BitDepth: depth, Width: 1920, Height: 1080}
	}
	main10 := video("hevc", "Main 10", "yuv420p10le", 10)
	for name, tc := range map[string]struct {
		video core.StreamInfo
		no    string // what a check wrote
		card  bool
	}{
		"nobody has checked":             {video: main10, card: true},
		"the check found no decoder":     {video: main10, no: decodeFailurePrefix + "[hevc @ 0x1] No support for codec hevc profile 2."},
		"the check saw a refusal":        {video: main10, no: decodeFailurePrefix + noDecoder + busy},
		"stored by an earlier version":   {video: main10, no: "stored: " + decodeFailurePrefix + busy, card: true},
		"stored by this version":         {video: main10, no: "stored: " + decodeFailurePrefix + noDecoder + busy},
		"the check ran out of time":      {video: main10, no: decodeFailurePrefix + "timed out", card: true},
		"the picture was not the same":   {video: main10, no: "decoded picture differs", card: true},
		"4:2:2, which nothing can check": {video: video("h264", "High 4:2:2", "yuv422p", 8), card: true},
		"VC-1":                           {video: video("vc1", "Advanced", "yuv420p", 8), card: true},
		"H.264 without a profile":        {video: video("h264", "", "", 0), card: true},
		"H.264 with an odd profile":      {video: video("h264", "High@L4.1", "yuv420p", 8), card: true},
		"MPEG-4 Part 2":                  {video: video("mpeg4", "Advanced Simple Profile", "yuv420p", 8)},
		"Theora, which no card decodes":  {video: video("theora", "", "yuv420p", 8)},
	} {
		t.Run(name, func(t *testing.T) {
			c := newDecodeProbeCache(nil, "", "", "", nil)
			c.cancel() // no check runs
			t.Cleanup(c.close)
			hw := core.HWAccel{Name: AccelVAAPI}
			if tc.no != "" {
				key := sourceDecodeKey(hw, &tc.video)
				c.results[key], c.reasons[key] = false, tc.no
				c.retries[key] = capabilityRetry{at: time.Now().Add(time.Hour)}
			}
			f := features{decode: c}
			for _, live := range []bool{false, true} {
				if got := f.decodeAllowed(hw, &tc.video, 0, live); got != tc.card {
					t.Errorf("channel %v: the card decodes it %v, want %v", live, got, tc.card)
				}
			}
		})
	}
	for said, refused := range map[string]bool{
		busy: true,
		// What the check on that Intel said. The words don't matter.
		"Impossible to convert between the formats supported by the filter 'graph -1 input from stream 0:0' and the filter 'auto_scale_0'": true,
		"": false,
		busy + "\n[AVHWFramesContext @ 0x2] Failed to create surface: Resource temporarily unavailable": false,
		busy + "\nDevice creation failed: -5": false,
	} {
		if cardRefusedFormat(errors.New("exit status 1"), said) != refused {
			t.Errorf("a check that said %q: the card refused = %v", said, !refused)
		}
	}
}

// A card that hangs has not failed yet when the next jump comes. That it is in use
// says nothing; only a piece that it made since then does.
func TestOnlyAPieceEndsARowOfMisses(t *testing.T) {
	for name, piece := range map[string]bool{"it hangs": false, "it makes a piece": true} {
		s := &Session{forceCPU: true, runSeq: 1}
		old := &run{hw: true, seq: 1}
		s.takeCardAgainLocked()
		if !s.allOnCardLocked() {
			t.Fatalf("%s: the first jump does not take the card", name)
		}
		s.cardMadePieceLocked(old) // the last piece of the run before the jump
		if s.runSeq = 2; piece {
			s.cardMadePieceLocked(&run{hw: true, seq: 2})
		}
		s.takeCardAgainLocked() // a second jump, before anything has failed
		s.forceCPU = true       // now the card has failed
		s.takeCardAgainLocked()
		if s.allOnCardLocked() != piece {
			t.Errorf("%s: the third jump takes the card = %v", name, !piece)
		}
	}
}

// Only an error at the end of a run says that the card could not take the HDR out.
func TestAWarningIsNoFailureOfTheTone(t *testing.T) {
	const warning = "WARNING: radv is not a conformant Vulkan implementation, testing use only.\n"
	args := []string{"-filter_complex", "[0:0]tonemap_vaapi=format=nv12[vout]"}
	for said, failed := range map[string]bool{
		warning + "[in#0 @ 0x1] Error during demuxing: Connection reset by peer":                          false,
		"[vulkan @ 0x1] Unable to open a queue\n" + strings.Repeat("frame dropped\n", 40) + "End of file": false,
		warning + "[tonemap_vaapi @ 0x1] VAAPI driver doesn't support HDR\nConversion failed!":            true,
	} {
		if (toneStepFailed(args, said) != "") != failed {
			t.Errorf("%q counts as a failure of the tone mapping: %v", said, !failed)
		}
	}
}

// "Automatic" has no limit for a card. Downloads and previews still keep to the number
// that a processor would get, and the next viewer takes the place of one of them.
func TestBackgroundWorkGivesWayOnACard(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{HWAccel: "auto", MaxTranscodes: config.AutomaticTranscodes})
	number := automaticEncoderLimit(false, hoststat.CPUAllowance().Cores)
	var jobs []context.Context
	for {
		job, release, err := m.acquirePrioritySlot(t.Context(), SlotBackground, false)
		if err != nil {
			break
		}
		defer release()
		if jobs = append(jobs, job); len(jobs) > number {
			t.Fatalf("%d jobs run beside each other, want %d", len(jobs), number)
		}
	}
	if len(jobs) != number || m.VideoEncoderLimit() != 0 {
		t.Fatalf("%d jobs, want %d; the limit is %d", len(jobs), number, m.VideoEncoderLimit())
	}
	// Somebody sits behind a film of another server: it keeps its place, too.
	release, err := m.AcquireRemoteSlot(t.Context(), "", nil)
	if err != nil {
		t.Fatalf("another server's film has no place: %v", err)
	}
	defer release()
	jobs = jobs[:len(jobs)-1] // it took the place of the newest job
	for i := range number + 2 {
		_, release, err := m.acquirePrioritySlot(t.Context(), SlotViewer, false)
		if err != nil {
			t.Fatalf("viewer %d has no place: %v", i+1, err)
		}
		defer release()
		running := 0
		for _, job := range jobs {
			if job.Err() == nil {
				running++
			}
		}
		if want := max(0, number-2-i); running != want {
			t.Fatalf("beside %d viewers %d jobs run, want %d", i+1, running, want)
		}
	}
	if m.RemoteEncodingCount() != 1 {
		t.Error("a viewer here threw out another server's film")
	}
}

// The card fails a film. The same start goes on on the processor, with one card just as
// with several, and a jump gives the film to the card again. The card that fails that,
// too, is not asked for this film any more, so that no jump waits for a third time.
func TestAJumpTakesTheCardAgain(t *testing.T) {
	const card, cpu = "h264_videotoolbox", "libx264"
	for name, tc := range map[string]struct {
		fails int
		want  []string // the encoders in turn: the start, then three jumps
	}{
		"once":   {fails: 1, want: []string{card, cpu, card, card, card}},
		"always": {fails: 9, want: []string{card, cpu, card, cpu, cpu, cpu}},
	} {
		t.Run(name, func(t *testing.T) {
			fr := newFakeRunner()
			failed := 0
			fr.failStart = func(args []string) (string, bool) {
				if argValue(args, "-c:v") != card || failed == tc.fails {
					return "", false
				}
				failed++
				return "[h264_videotoolbox @ 0x1] Error: cannot create compression session: -12902", true
			}
			m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithBuffering(4*time.Second, 0, 0))
			s := startSession(t, m, transcodeRequest(t, "jumps"))
			for i, n := range []int{0, s.total / 4, s.total / 2, s.total * 3 / 4} {
				if r := get(t, s, n); r.Code != http.StatusOK {
					t.Fatalf("jump %d: %d", i, r.Code)
				}
			}
			fr.mu.Lock()
			var used []string
			for _, args := range fr.starts {
				used = append(used, argValue(args, "-c:v"))
			}
			fr.mu.Unlock()
			if strings.Join(used, " ") != strings.Join(tc.want, " ") {
				t.Errorf("converted by %v, want %v", used, tc.want)
			}
			if next := startSession(t, m, transcodeRequest(t, "next")); get(t, next, 0).Code != http.StatusOK {
				t.Error("the next film does not play")
			}
			fr.mu.Lock()
			defer fr.mu.Unlock()
			if first := argValue(fr.starts[len(tc.want)], "-c:v"); first != card {
				t.Errorf("the next film starts on %s", first)
			}
		})
	}
}

// The card can't read the film. FFmpeg names the filter behind the decoder, or nothing.
// The processor reads and the card still writes, also after a jump, and only the first
// start pays for the failed try. A card that can't write leaves everything.
func TestTheCardWritesWhatItCannotRead(t *testing.T) {
	const card, cpu = "h264_videotoolbox", "libx264"
	const filter = "[h264 @ 0x1] Failed setup for format videotoolbox_vld: hwaccel initialisation returned error.\n[Parsed_scale_vt_0 @ 0x2] A hardware frames reference is required.\n[vf#0:0 @ 0x3] Error reinitializing filters!\n[vf#0:0 @ 0x3] Task finished with error code: -22 (Invalid argument)\n[vost#0:0/h264_videotoolbox @ 0x4] Could not open encoder before EOF"
	for name, tc := range map[string]struct {
		codec, profile, pixel string
		said                  string
		known, writer         bool     // a check has said it; the encoder fails, too
		want                  []string // reader and writer in turn
	}{
		"H.264 with 10 bits":  {codec: "h264", profile: "High 10", pixel: "yuv420p10le", said: filter, want: []string{"card " + card, "processor " + card, "processor " + card}},
		"no more than that":   {codec: "h264", profile: "High 10", pixel: "yuv420p10le", said: "Error while filtering: Invalid argument", want: []string{"card " + card, "processor " + card, "processor " + card}},
		"words nobody knows":  {codec: "hevc", profile: "Rext", pixel: "yuv422p10le", said: "something nobody has seen before", want: []string{"card " + card, "processor " + card, "processor " + card}},
		"AV1 on an old card":  {codec: "av1", profile: "Main", pixel: "yuv420p10le", said: filter, want: []string{"card " + card, "processor " + card, "processor " + card}},
		"a check has said it": {codec: "h264", profile: "High 10", pixel: "yuv420p10le", known: true, want: []string{"processor " + card, "processor " + card}},
		"it can't write either": {codec: "h264", profile: "High 10", pixel: "yuv420p10le", said: filter, writer: true,
			want: []string{"card " + card, "processor " + card, "processor " + cpu, "processor " + card, "processor " + cpu}},
		"it can't write": {codec: "h264", profile: "High", pixel: "yuv420p", said: "[h264_videotoolbox @ 0x1] Error: cannot create compression session: -12902", writer: true,
			want: []string{"card " + card, "processor " + cpu, "card " + card, "processor " + cpu}},
	} {
		t.Run(name, func(t *testing.T) {
			fr := newFakeRunner()
			fr.failStart = func(args []string) (string, bool) {
				if hasHardwareDecode(args) {
					return tc.said, true
				}
				return "[h264_videotoolbox @ 0x1] Error: cannot create compression session: -12902", tc.writer && argValue(args, "-c:v") == card
			}
			m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithBuffering(4*time.Second, 0, 0))
			req := transcodeRequest(t, "reader")
			video := req.Info.Video()
			video.Codec, video.Profile, video.PixelFormat, video.BitDepth = tc.codec, tc.profile, tc.pixel, 8
			if strings.HasSuffix(tc.pixel, "10le") {
				video.BitDepth = 10
			}
			c := newDecodeProbeCache(nil, "", "", "", nil)
			c.cancel() // no check runs
			t.Cleanup(c.close)
			if tc.known {
				key := sourceDecodeKey(m.HWAccel(), video)
				c.results[key], c.reasons[key] = false, decodeFailurePrefix+noDecoder+"Invalid argument"
				c.retries[key] = capabilityRetry{at: time.Now().Add(time.Hour)}
			}
			m.editTestState(func(st *hardwareState) { st.feat.decode = c })
			s := startSession(t, m, req)
			for _, n := range []int{0, s.total / 2} {
				if r := get(t, s, n); r.Code != http.StatusOK {
					t.Fatalf("segment %d: %d", n, r.Code)
				}
			}
			fr.mu.Lock()
			defer fr.mu.Unlock()
			var used []string
			for _, args := range fr.starts {
				reader := "processor "
				if hasHardwareDecode(args) {
					reader = "card "
				}
				used = append(used, reader+argValue(args, "-c:v"))
			}
			if strings.Join(used, ", ") != strings.Join(tc.want, ", ") {
				t.Errorf("done by\n%v, want\n%v", used, tc.want)
			}
		})
	}
}

// What FFmpeg wrote on an Intel HD 530 for a film in H.264 with 10 bits.
const intelRefusesHi10P = "[h264_qsv @ 0x1] video_get_buffer: image parameters invalid\n[h264_qsv @ 0x1] get_buffer() failed\n" +
	"[vist#0:0/h264 @ 0x2] [dec:h264_qsv @ 0x3] Decoding error: Invalid argument\n" +
	"[h264_qsv @ 0x1] Too many errors when draining, this is a bug. Stop draining and force EOF.\n" +
	"[vist#0:0/h264 @ 0x2] [dec:h264_qsv @ 0x3] Decode error rate 1 exceeds maximum 0.666667\n" +
	"[vist#0:0/h264 @ 0x2] [dec:h264_qsv @ 0x3] Task finished with error code: -1145393733 (Error number -1145393733 occurred)\n" +
	"[fc#0 @ 0x4] [vo0->#0:0 @ 0x5] No filtered frames for output stream, trying to initialize anyway."

// FFmpeg's words for a card that can't write, and for one where nothing reached the
// encoder. Intel's decoder and encoder have the same name.
func TestWhoFailedOnTheCard(t *testing.T) {
	for said, reader := range map[string]bool{
		"[h264_qsv @ 0x1] Error initializing the MFX video decoder: unsupported (-3)\n[vf#0:0 @ 0x2] Error reinitializing filters!": true,
		"[vf#0:0 @ 0x2] Error reinitializing filters!\n[vost#0:0/h264_qsv @ 0x3] Could not open encoder before EOF":                 true,
		intelRefusesHi10P: true,
		"[h264_qsv @ 0x1] Error initializing the encoder: invalid video parameters (-15)":                                        false,
		"[enc:h264_qsv @ 0x1] Error while opening encoder - maybe incorrect parameters such as bit_rate, rate, width or height.": false,
		"[h264_qsv @ 0x1] Error during encoding: device failed (-17)":                                                            false,
		"[AVFilterGraph @ 0x1] No such filter: 'vpp_qsv'":                                                                        false,
		"[in#0 @ 0x1] Error opening input: Server returned 404 Not Found":                                                        false,
		"[vist#0:0/hevc @ 0x1] [dec:hevc @ 0x2] Error submitting packet to decoder: Input/output error":                          true,
		"[hevc @ 0x1] Failed to end picture decode issue: 23 (internal decoding error).":                                         true,
		"something nobody has seen before":                                                                                       true,
		"[in#0/matroska,webm @ 0x1] Error during demuxing: Input/output error":                                                   false,
		"[http @ 0x1] Stream ends prematurely at 1000, should be 5000":                                                           false,
		"[in#0 @ 0x1] Error opening input: Invalid data found when processing input":                                             false,
		"[hls @ 0x1] Failed to open segment 'v0.m4s'\nav_interleaved_write_frame(): No space left on device":                     false,
	} {
		spec := runSpec{Accel: core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}},
			Info:     core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Profile: "High 10", PixelFormat: "yuv420p10le", BitDepth: 10, Width: 1920, Height: 1080}}},
			Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264"}}
		if got := readerFirst(spec, []string{"-hwaccel", "qsv"}, said); got != reader {
			t.Errorf("%q: the processor reads first = %v", said, got)
		}
	}
}

// The decoder complains and goes on. That is a bad picture in the film, no reason to
// leave the card.
func TestAComplaintAloneLeavesTheFilmOnTheCard(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"})
	m.runner = talkingRunner{fr, strings.Repeat("[h264 @ 0x1] hardware accelerator failed to decode picture\n", 20)}
	s := startSession(t, m, transcodeRequest(t, "complains"))
	for n := range 3 {
		if r := get(t, s, n); r.Code != http.StatusOK {
			t.Fatalf("segment %d: %d", n, r.Code)
		}
	}
	if args := fr.lastStart(); fr.startCount() != 1 || !hasHardwareDecode(args) || argValue(args, "-c:v") != "h264_videotoolbox" {
		t.Fatalf("after %d starts it is converted by %v", fr.startCount(), args)
	}
}

// A card that is known is there at once. Only when none is known, or the settings name
// another one, does a stream wait for the first look, for at most five seconds. A
// question, as Home and the settings page ask it, never waits.
func TestOnlyAnUnknownCardIsWaitedFor(t *testing.T) {
	known := t.TempDir()
	makeSavedHardware(t, known)
	for name, tc := range map[string]struct {
		dir, chosen string
		wait        time.Duration
	}{
		"known from the last run":  {dir: known},
		"known and chosen by name": {dir: known, chosen: AccelVideoToolbox},
		"another card is chosen":   {dir: known, chosen: AccelNVENC, wait: firstLook},
		"never seen":               {dir: t.TempDir(), wait: firstLook},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fr := newFakeRunner()
				fr.runFunc = func(ctx context.Context, _ Command) error { // the look never ends
					<-ctx.Done()
					return ctx.Err()
				}
				m := newDeferredManagerConfigured(t, fr, tc.dir, config.Transcode{HWAccel: tc.chosen},
					WithHardwareCapabilityCache(CapabilityCachePath(tc.dir, "hardware.json")), testHardwareIdentity("GPU:driver2"))
				m.StartHardwareDetection()
				for i, step := range []struct {
					ask  func()
					want time.Duration
				}{
					{func() { m.HWAccel(); m.EncoderLimitStatus() }, 0},
					{func() { m.awaitFirstLook(t.Context()) }, tc.wait},
					{func() { m.awaitFirstLook(t.Context()) }, 0},
				} {
					began := time.Now()
					step.ask()
					if took := time.Since(began); took != step.want {
						t.Errorf("step %d took %v, want %v", i+1, took, step.want)
					}
				}
				if hw := m.HWAccel().Name; (hw == AccelVideoToolbox) != (tc.wait == 0) {
					t.Errorf("it starts on %s", hw)
				}
			})
		})
	}
}

// Nobody has checked how this card takes the HDR out, or an earlier version noted a
// check that failed for whatever reason: the likely way is tried. Only this version's
// "every way was refused" leaves the step to the processor.
func TestTheCardTakesTheHDROutUntilItsDriverRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		vendor, no string
		want       vaapiToneMethod
	}{
		"not checked, Intel":    {vendor: "intel", want: vaapiToneVPP},
		"not checked, AMD":      {vendor: "amd", want: vaapiToneVulkanVPP},
		"an earlier version":    {vendor: "intel", no: "synthetic HDR to SDR encode or BT.709 output validation failed", want: vaapiToneVPP},
		"the driver refused":    {vendor: "intel", no: noToneMethod + ": synthetic HDR to SDR encode or BT.709 output validation failed"},
		"the card was in use":   {vendor: "intel", no: "the check did not come to an end", want: vaapiToneVPP},
		"stored by this server": {vendor: "intel", no: "stored: " + noToneMethod + ": failed"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newDecodeProbeCache(nil, "", "", "", nil)
			c.cancel()
			t.Cleanup(c.close)
			hw := core.HWAccel{Name: AccelVAAPI, Device: "/nonexistent", Encoders: []string{"h264_vaapi"}}
			f := features{decode: c, drm: &drmGraphicsFacts{Vendor: tc.vendor, VCNMajor: 4}, encoders: map[string]bool{"libx265": true},
				hwaccels: map[string]bool{"vaapi": true, "vulkan": true},
				filters:  map[string]bool{"tonemap_vaapi": true, "scale_vaapi": true, "libplacebo": true, "hwdownload": true, "hwupload": true}}
			method := newVAAPIToneMapper(c, hwDetector{}, f, hw, "ffprobe", t.TempDir())
			key := vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"}
			if tc.no != "" {
				store := decodeKey{operation: "hdr-to-sdr", accel: AccelVAAPI, device: vaapiDevice(hw), codec: key.encoder, profile: key.source,
					variant: vaapiToneVariant(f, hw, key, vaapiToneCandidates(f, hw, key))}
				c.results[store], c.reasons[store] = false, tc.no
				c.retries[store] = capabilityRetry{at: time.Now().Add(time.Hour)}
			}
			if got := method(key); got != tc.want {
				t.Errorf("the HDR is taken out by %q, want %q", got, tc.want)
			}
		})
	}
}

// A channel whose input the card failed goes on on the processor. The next opening of the
// input takes the card again; after two failures in a row this input stays where it is,
// and a card that keeps up starts the count anew.
func TestAChannelsNextOpeningTakesTheCardAgain(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"})
	m.state.Store(cudaState(m))
	failing := true
	fr.failStart = func(args []string) (string, bool) {
		return "[h264 @ 0x1] Device setup failed for decoder on input stream #0:0", failing && hasHardwareDecode(args)
	}
	r := cudaChannel()
	open := func() (onCard bool) {
		t.Helper()
		dec, err := m.StartDecoder(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		defer dec.Close()
		if d, ok := dec.(*liveHardwareDecoder); ok && !failing {
			d.ConfirmLiveVideoRate()
		}
		return hasHardwareDecode(fr.lastStart())
	}
	fail := func() {
		// What the watcher of a decoder on the card does when it ends with an error.
		m.liveDecodeFallback(r, m.HWAccel(), "the card failed", "")
	}
	fail()
	if open() {
		t.Fatal("the opening after a failure is on the card")
	}
	if !open() {
		t.Fatal("the opening after that is not on the card")
	}
	fail()
	for i := range 3 {
		if open() {
			t.Fatalf("opening %d after two failures in a row is on the card", i+1)
		}
	}
	failing = false
	r.LiveDecode = &LiveDecodeState{}
	fail()
	for i, want := range []bool{false, true, true} { // the last ones keep up
		if open() != want {
			t.Fatalf("opening %d: on the card = %v", i+1, !want)
		}
	}
	fail()
	if open() || !open() {
		t.Fatal("a failure long after the first one counts as the second in a row")
	}
}
