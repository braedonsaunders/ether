package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

// What a channel's converter says when it ends decides where this channel goes on. The
// channel itself goes on in each case; after a kill it stays on the card.
func TestWhatEndsAChannelsConverter(t *testing.T) {
	const refused = "[h264_videotoolbox @ 0x1] Error: cannot create compression session: -12902"
	killed := diedOf(t, "KILL", false)
	for name, tc := range map[string]struct {
		err            error
		stderr         string
		silent, checks bool
		stays          bool
	}{
		"the card refused":           {err: errors.New("exit status 1"), stderr: refused},
		"killed":                     {err: killed, stays: true},
		"killed on Windows":          {err: errors.New("exit status 1")},
		"no piece for ten seconds":   {err: killed, silent: true, stderr: refused},
		"it ended by itself":         {err: io.EOF},
		"the disk is full":           {err: errors.New("exit status 1"), stderr: "Error writing trailer: No space left on device"},
		"a check of Ether's own":     {err: errors.New("exit status 1"), stderr: refused, checks: true},
		"the source has broken data": {err: errors.New("exit status 1"), stderr: "[rawvideo @ 0x1] Invalid data found when processing input"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newTestManager(t, newFakeRunner(), config.Transcode{HWAccel: "auto"})
			ctx := t.Context()
			if tc.checks {
				ctx = context.WithValue(ctx, measuringKey{}, true)
			}
			e := &continuousEncoder{m: m, continuousProcess: &continuousProcess{ctx: ctx}, req: EncoderRequest{Decision: core.Decision{VideoCodec: "h264"}}}
			stderr := newTailBuffer(4)
			if tc.stderr != "" {
				stderr.add(tc.stderr)
			}
			card := m.HWAccel()
			e.judgeHardware(&continuousChild{hardware: true, accel: card, proc: &continuousProcess{stderr: stderr}}, fmt.Errorf("continuous ffmpeg: %w", tc.err), tc.silent)
			if stays := !e.gpuFailover.failed[routeFor(card)]; stays != tc.stays {
				t.Errorf("the channel stays on the card: %v", stays)
			}
			if !m.WorkingHardwareEncoder() {
				t.Error("the card is gone for everybody")
			}
		})
	}
}

// A command that failed takes the card from nobody, whether it was a test or a film.
func TestNoFailureRestsTheCard(t *testing.T) {
	for name, cmd := range map[string]Command{
		"a test":        {hardwareProbe: true},
		"a measurement": {measuring: true},
		"in background": {Background: true},
		"a viewer":      {},
	} {
		t.Run(name, func(t *testing.T) {
			fr := newFakeRunner()
			m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithoutHWDetection())
			fr.runFunc = func(context.Context, Command) error { return errors.New("exit status 1") }
			cmd.Args = []string{"-c:v", "h264_nvenc"}
			if err := m.runner.Run(t.Context(), cmd); err == nil {
				t.Fatal("the command passed")
			}
			next := Command{Args: cmd.Args, hardwareTry: true}
			if denial := m.hwGate.denial(next, nil); denial != nil {
				t.Errorf("the next film doesn't get the card: %v", denial)
			}
		})
	}
}

// Two different channels that the card refuses leave it to the film that comes next.
func TestRefusedChannelsLeaveTheCardToTheNextFilm(t *testing.T) {
	fr := newFakeRunner()
	bus, rec := events.NewTestBus(t)
	m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithEvents(bus))
	card := cudaState(m)
	card.feat.filters["zscale"], card.feat.filters["tonemap"] = true, true
	m.state.Store(card)
	refuses := talkingRunner{fr, "[h264] Device setup failed for decoder on input stream #0:0: Cannot allocate memory"}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	// The fallback event precedes the actual software decoder start.
	// Force that start to land after the film command.
	second := cudaChannel().InputURL + "/two"
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	m.runner = hardwareRunner{Runner: retirementRunner{Runner: fr, start: func(c Command) (Process, error) {
		if c.hardwareDecodeOnly {
			return refuses.Start(c)
		}
		if argValue(c.Args, "-c:v") == "rawvideo" && slices.Contains(c.Args, second) {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			proc, err := fr.Start(c)
			started <- struct{}{}
			return proc, err
		}
		return fr.Start(c)
	}}, gate: m.hwGate, log: m.log}
	for _, name := range []string{"one", "two"} {
		channel := cudaChannel()
		channel.SessionID, channel.Channel = name, name
		if name == "two" {
			channel.InputURL = second
		}
		dec, err := m.StartDecoder(ctx, channel)
		if err != nil {
			t.Fatal(err)
		}
		defer dec.Close()
		if name == "two" {
			defer cancel()
		}
		go func() { _, _ = dec.Next(ctx) }()
		rec.WaitFor(t, events.EventPlaybackTranscodeFallback, time.Minute)
		rec.Reset()
	}
	s := startSession(t, m, transcodeRequest(t, "film"))
	if code := get(t, s, 0).Code; code != http.StatusOK {
		t.Fatalf("the film: %d", code)
	}
	close(release)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	fr.mu.Lock()
	defer fr.mu.Unlock()
	found := false
	for _, cmd := range fr.starts {
		encoder := argValue(cmd, "-c:v")
		if len(cmd) == 0 || encoder == "rawvideo" || filepath.Dir(cmd[len(cmd)-1]) != s.dir {
			continue
		}
		found = true
		if encoder != card.hw.Encoders[0] {
			t.Errorf("the film is made by %s", encoder)
		}
	}
	if !found {
		t.Fatal("no film output command")
	}
}

// A card that can't take the HDR out still makes the picture smaller for the processor.
// When that fails as well, the processor does both, and the card still decodes and encodes.
func TestEachStepOfTheHDRLeavesTheCardAlone(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	for _, tc := range []struct {
		name, protocol string
		lost           bool // the whole card, not one step
		want           []string
	}{
		{"steps in HLS", core.ProtocolHLS, false, []string{"all", "scaling", "none"}},
		{"steps in one stream", core.ProtocolHTTP, false, []string{"all", "scaling", "none"}},
		// The next start already finds no card, and then nothing is tried on it any more.
		{"card lost in HLS", core.ProtocolHLS, true, []string{"all", "scaling", "left the card"}},
		{"card lost in one stream", core.ProtocolHTTP, true, []string{"all", "scaling", "left the card"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protocol := tc.protocol
			fr := newFakeRunner()
			m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithoutHWDetection())
			m.state.Store(toneCard(AccelVAAPI, func(st *hardwareState) {
				st.feat.filters["tonemapx"], st.feat.filters["scale_vaapi"] = true, true
			}))
			var starts [][]string
			m.runner = retirementRunner{Runner: fr, start: func(c Command) (Process, error) {
				starts = append(starts, c.Args)
				said := ""
				switch graph := filterGraph(c.Args); {
				case tc.lost && len(starts) == 1:
					said = "[tonemap_vaapi @ 0x1] Failed to end picture: device lost\nConversion failed!"
				case tc.lost && argValue(c.Args, "-c:v") == "h264_vaapi":
					said = "Device creation failed: -5.\nFailed to set value '/dev/dri/renderD128' for option 'vaapi_device': Input/output error"
				case strings.Contains(graph, "tonemap_vaapi="):
					said = "[tonemap_vaapi @ 0x1] VAAPI driver doesn't support HDR\nConversion failed!"
				case strings.Contains(graph, "scale_vaapi="):
					said = "[Parsed_scale_vaapi_0 @ 0x1] Failed to create processing pipeline config: 12" // and no line end
				default:
					return fr.Start(c)
				}
				_, _ = io.WriteString(c.Stderr, said)
				p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{}), err: errors.New("exit status 1")}
				close(p.done)
				return p, nil
			}}
			req := transcodeRequest(t, "hdr")
			req.Info, req.Decision, req.Protocol = info, Decide(info, plexWeb, allow(), Policy{}), protocol
			if !req.Decision.ToneMap {
				t.Fatalf("the film keeps its HDR: %+v", req.Decision)
			}
			if protocol == core.ProtocolHTTP {
				req.Decision.Container = ContainerMatroska
				// The header and one block, so that the film is whole for a card's cut.
				fr.httpPayload = append([]byte{0x1a, 0x45, 0xdf, 0xa3, 0x80, 0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xec, 0x47, 0xd0}, bytes.Repeat([]byte("f"), 2000)...)
			}
			film, err := m.StartHLS(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			if direct, ok := film.(core.HTTPSession); ok {
				direct.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			} else {
				rec = get(t, film, 0)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("the film: %d", rec.Code)
			}
			var steps []string
			for _, args := range starts {
				graph, step := filterGraph(args), "none"
				switch {
				case strings.Contains(graph, "tonemap_vaapi="):
					step = "all"
				case strings.Contains(graph, "scale_vaapi=") && strings.Contains(graph, "tonemapx="):
					step = "scaling"
				}
				if argValue(args, "-c:v") != "h264_vaapi" || !hasHardwareDecode(args) {
					step = "left the card"
				}
				steps = append(steps, step)
			}
			if !slices.Equal(steps, tc.want) {
				t.Errorf("what the card did for the HDR: %v, want %v", steps, tc.want)
			}
		})
	}
}

// The last line of a channel's converter says why it ended, also without a line end.
func TestAChannelKeepsTheLastLineOfItsConverter(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{HWAccel: "none"})
	m.runner = retirementRunner{Runner: m.runner, start: func(c Command) (Process, error) {
		_, _ = io.WriteString(c.Stderr, "[h264_nvenc @ 0x1] OpenEncodeSessionEx failed")
		p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{}), err: errors.New("exit status 1")}
		close(p.done)
		return p, nil
	}}
	for _, drain := range []bool{true, false} {
		p, err := m.startContinuousCommand(t.Context(), Command{Path: "ffmpeg"}, drain, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		<-p.done
		if said := p.stderr.String(); !strings.Contains(said, "OpenEncodeSessionEx failed") {
			t.Errorf("drain %v: %q", drain, said)
		}
	}
}
