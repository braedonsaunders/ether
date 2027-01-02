package transcode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

type recordedReservation struct {
	refuse map[int]bool
	log    *[]string
}

func (r recordedReservation) Replace(w ChannelWork) error {
	*r.log = append(*r.log, "reserve "+stepName(w.Height))
	if r.refuse[w.Height] {
		return ErrNoChannelCapacity
	}
	return nil
}

func stepName(height int) string {
	if height == 1080 {
		return "high"
	}
	return "low"
}

// Every failure of a picture change leaves the encoder on a step it holds a
// reservation for, or ends it.
func TestPictureChangeNeverRunsWithoutItsReservation(t *testing.T) {
	high := RetuneStep{BitrateKbps: 8000, Work: ChannelWork{Height: 1080, Kind: ChannelWorkOptional}}
	low := RetuneStep{BitrateKbps: 5000, Work: ChannelWork{Height: 720}}
	broken := errors.New("ffmpeg did not start")
	for _, tc := range []struct {
		name          string
		to, from      RetuneStep
		refuse, broke map[int]bool
		log           []string
		result        error
		ended         bool
	}{
		{"down", low, high, nil, nil, []string{"reserve low", "start low"}, nil, false},
		{"up refused", high, low, map[int]bool{1080: true}, nil, []string{"reserve high", "start low"}, ErrNoChannelCapacity, false},
		{"up does not start", high, low, nil, map[int]bool{1080: true}, []string{"reserve high", "start high", "reserve low", "start low"}, broken, false},
		{"down does not start and the old room is gone", low, high, map[int]bool{1080: true}, map[int]bool{720: true}, []string{"reserve low", "start low", "reserve high"}, broken, true},
		{"nothing starts", low, high, nil, map[int]bool{720: true, 1080: true}, []string{"reserve low", "start low", "reserve high", "start high"}, broken, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log []string
			r := &continuousRetune{to: tc.to, from: tc.from, done: make(chan RetuneResult, 1)}
			_, err := exchangeStep(r, 9, recordedReservation{tc.refuse, &log}, func(s RetuneStep) (int, error) {
				log = append(log, "start "+stepName(s.Work.Height))
				if tc.broke[s.Work.Height] {
					return 0, broken
				}
				return s.BitrateKbps, nil
			})
			got := <-r.done
			if !slices.Equal(log, tc.log) || !errors.Is(got.Err, tc.result) || (err != nil) != tc.ended || got.Err == nil && got.Seq != 9 {
				t.Fatalf("log=%q result=%+v err=%v", log, got, err)
			}
		})
	}
}

func TestRetuneRequestsAreAlwaysAnswered(t *testing.T) {
	e := &continuousEncoder{}
	first, second := e.Retune(RetuneStep{}, RetuneStep{}), e.Retune(RetuneStep{}, RetuneStep{})
	if got := <-first; !errors.Is(got.Err, ErrRetuneSuperseded) {
		t.Fatalf("replaced request: %+v", got)
	}
	e.retunes.end()
	if got := <-second; got.Err == nil {
		t.Fatal("a request outlived its encoder without an answer")
	}
	if got := <-e.Retune(RetuneStep{}, RetuneStep{}); got.Err == nil {
		t.Fatal("an ended encoder accepted a request")
	}
}

// A real encoder lowers its bitrate, and raises it again, without losing a
// segment, a picture or its slot. Each run decodes alone with its own init section.
func TestContinuousRetuneRealFFmpeg(t *testing.T) {
	t.Run("finishes in time", func(t *testing.T) { retuneRealFFmpeg(t, 30, false, 360) })
	t.Run("half of 50 pictures", func(t *testing.T) { retuneRealFFmpeg(t, 50, false, 360) })
	t.Run("smaller picture", func(t *testing.T) { retuneRealFFmpeg(t, 50, false, 240) })
	t.Run("too busy to finish", func(t *testing.T) {
		defer func(d time.Duration) { continuousDrain = d }(continuousDrain)
		continuousDrain = time.Nanosecond
		retuneRealFFmpeg(t, 30, true, 360)
	})
}

// An encoder cut off early goes on from its first missing segment. When the lower
// step has not finished one yet, the next change takes its place: both name the
// same segment, and viewers never see the lower step.
func retuneRealFFmpeg(t *testing.T, fps int, cutOff bool, lower int) {
	e := newRealEnv(t, WithoutHWDetection())
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	format := RawFormat{Width: 640, Height: 360, FPSNum: fps, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	high := RetuneStep{BitrateKbps: 1200, Work: ChannelWork{Height: 360}}
	low := RetuneStep{BitrateKbps: 500, Faster: true, Work: ChannelWork{Height: lower}}
	encoder, err := e.m.StartEncoder(ctx, EncoderRequest{Source: format, SegmentDuration: time.Second, DVRWindow: time.Minute, Decision: core.Decision{VideoCodec: "h264", AudioCodec: "aac", MaxHeight: 360, BitrateKbps: high.BitrateKbps}})
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	enc := encoder.(*continuousEncoder)
	release, ok := enc.index.Retain()
	if !ok {
		t.Fatal("not retained")
	}
	defer release()
	frame := RawFrame{Video: make([]byte, format.Width*format.Height*3/2), PCM: make([]byte, 4*48000/fps)}
	for i := range frame.Video {
		frame.Video[i] = 128
	}
	origin := time.Unix(1000, 0)
	tick := 0
	feed := func(ticks int) {
		t.Helper()
		for range ticks {
			for i := 0; i < format.Width*format.Height; i++ {
				frame.Video[i] = byte(16 + (i+tick)%200)
			}
			frame.OutputTime = origin.Add(format.FrameTime(int64(tick)))
			if err := encoder.Write(ctx, frame); err != nil {
				t.Fatalf("tick %d: %v", tick, err)
			}
			tick++
		}
	}
	feed(65 * fps / 30)
	down := enc.Retune(low, high)
	feed(2 * fps)
	first := <-down
	up := enc.Retune(high, low)
	feed(2 * fps)
	second := <-up
	feed(70 * fps / 30)
	if first.Err != nil || second.Err != nil || second.Seq < first.Seq || second.Seq == first.Seq && !cutOff {
		t.Fatalf("down=%+v up=%+v", first, second)
	}
	for last := int64(-1); last < second.Seq+1; {
		segment, err := enc.index.Wait(ctx, last)
		if err != nil {
			t.Fatalf("after %d: %v", last, err)
		}
		last = segment.Seq
	}
	segments := enc.index.Since(-1, 100)
	runs := map[uint64][]Segment{}
	var order []uint64
	for i, segment := range segments {
		if i > 0 && (segment.Seq != segments[i-1].Seq+1 || segment.Start.Sub(segments[i-1].Start.Add(segments[i-1].Duration)).Abs() > time.Microsecond) {
			t.Fatalf("a picture change broke the clock: %+v", segments)
		}
		if runs[segment.Generation] == nil {
			order = append(order, segment.Generation)
		}
		runs[segment.Generation] = append(runs[segment.Generation], segment)
	}
	starts, bandwidths := []int64{first.Seq, second.Seq}, []int{1_200_000, 500_000, 1_200_000}
	if second.Seq == first.Seq {
		starts, bandwidths = []int64{second.Seq}, []int{1_200_000, 1_200_000}
	}
	if len(order) != 1+len(starts) || runs[order[1]][0].Seq != starts[0] || runs[order[len(starts)]][0].Seq != second.Seq {
		t.Fatalf("runs: %+v, changes at %d and %d", segments, first.Seq, second.Seq)
	}
	for n, id := range order {
		f, ok := enc.index.Generation(id)
		height := 360
		if n == 1 && len(order) == 3 {
			height = lower
		}
		if !ok || f.Height != height || f.Bandwidth != bandwidths[n] || !f.Start.Equal(runs[id][0].Start) {
			t.Fatalf("run %d: %+v", n, f)
		}
		w := httptest.NewRecorder()
		enc.index.ServeGenerationInit(w, httptest.NewRequest(http.MethodGet, "/", nil), id)
		media := w.Body.Bytes()
		tracks, err := ParseDASHInit(media)
		if err != nil {
			t.Fatal(err)
		}
		for i, segment := range runs[id] {
			body, ok := enc.store.read(enc.index.mp4(segment.Seq))
			if !ok {
				t.Fatal("missing fragment")
			}
			for _, track := range tracks {
				if start, _, ok := FMP4TrackSpan(body, track.ID, track.DefaultDuration, track.EditShift); ok && track.Kind == "video" {
					at := time.Duration(start) * time.Second / time.Duration(track.Timescale)
					nominal := f.MediaStart + segment.Start.Sub(f.Start)
					slack := 2 * time.Millisecond
					if n == 0 {
						slack = 25 * time.Millisecond // the opening run declares zero; AAC priming moves it one frame
					}
					if (at - nominal).Abs() > slack {
						t.Fatalf("run %d segment %d starts at %s, the manifest says %s", n, i, at, nominal)
					}
				}
			}
			media = append(media, body...)
		}
		path := filepath.Join(t.TempDir(), "run.mp4")
		if err := os.WriteFile(path, media, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := mediaproc.CommandContext(ctx, time.Minute, e.ffmpeg, "-v", "error", "-xerror", "-i", path, "-f", "null", "-").CombinedOutput(); err != nil {
			t.Fatalf("run %d does not decode: %v %s", n, err, out)
		}
		out, err := mediaproc.CommandContext(ctx, time.Minute, e.ffmpeg, "-v", "error", "-i", path, "-an", "-fps_mode", "passthrough", "-f", "framecrc", "-").Output()
		if err != nil {
			t.Fatal(err)
		}
		pictures, length := strings.Count(string(out), "\n0,"), time.Duration(0)
		for _, segment := range runs[id] {
			length += segment.Duration
		}
		want := int(length * time.Duration(fps) / time.Second)
		if n == 1 && !cutOff && fps > 30 {
			want /= 2
		}
		if pictures < want-1 || pictures > want+1 {
			t.Fatalf("run %d has %d pictures in %s, want %d", n, pictures, length, want)
		}
	}
	e.m.mu.Lock()
	slots := e.m.downloadEncodes
	e.m.mu.Unlock()
	if slots != 1 {
		t.Fatalf("one encoder held %d slots", slots)
	}
}

// A card that is too slow gets every second picture as well, and nothing else changes.
func TestALighterStepHalvesThePicturesOnACardToo(t *testing.T) {
	s0, err := newRawSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer s0.close()
	s1, err := newRawSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer s1.close()
	socks := []*rawSocket{s0, s1}
	for _, accel := range []core.HWAccel{
		{Name: AccelNone},
		{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}},
		{Name: AccelQSV, Encoders: []string{"h264_qsv"}},
		{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}},
		{Name: AccelVideoToolbox, Encoders: []string{"h264_videotoolbox"}},
	} {
		for fps, want := range map[int]string{25: "fps=25/1", 30: "fps=30/1", 50: "fps=50/2", 60: "fps=60/2"} {
			m := (&Manager{}).setTestState(hardwareState{hw: accel})
			r := EncoderRequest{Source: RawFormat{Width: 1920, Height: 1080, FPSNum: fps, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"},
				Decision: core.Decision{VideoCodec: "h264", AudioCodec: "aac", MaxHeight: 1080, BitrateKbps: 6000}, SegmentDuration: 2 * time.Second, LiveSource: true}
			filters := func() []string {
				args := m.continuousEncodeArgsAt(r, socks, "http://127.0.0.1:9999/seg", 0, 0, accel)
				rate := fps
				if r.faster && fps > 30 {
					rate /= 2
				}
				if argValue(args, "-g") != strconv.Itoa(rate*2) || argValue(args, "-ar") != "48000" || argValue(args, "-force_key_frames") == "" {
					t.Fatalf("cut or audio clock changed for %d fps: %v", rate, args)
				}
				return strings.Split(args[slices.Index(args, "-vf")+1], ",")
			}
			full := filters()
			r.faster = true
			if got := filters(); !slices.Contains(got, want) || fps > 30 && got[0] != want {
				t.Errorf("%s at %d a second: %v, before %v", accel.Name, fps, got, full)
			}
		}
	}
}

// finishEveryPiece lets a converter take as long as it needs for its last segment. A slow
// machine would otherwise lose that piece, and the rows that count pieces wait for one too many.
func finishEveryPiece(t *testing.T) {
	before := continuousDrain
	continuousDrain = time.Hour
	t.Cleanup(func() { continuousDrain = before })
}

// A restart moves the cuts. Whatever is left out after it, at a cut or beside one, is
// missing from the numbers and from the time once, and the next cut is still found.
func TestLeavingOutGoesOnAfterARestart(t *testing.T) {
	finishEveryPiece(t)
	e := newRealEnv(t, WithoutHWDetection())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	format := RawFormat{Width: 320, Height: 180, FPSNum: 30000, FPSDen: 1001, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	encoder, err := e.m.StartEncoder(ctx, EncoderRequest{Source: format, SegmentDuration: time.Second, LiveSource: true, StartSeq: 9, DVRWindow: time.Minute, Decision: core.Decision{VideoCodec: "h264", AudioCodec: "aac", MaxHeight: 180, BitrateKbps: 500}})
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	enc := encoder.(*continuousEncoder)
	origin, tick := time.Unix(1000, 0), int64(0)
	feed := func(until, leftOut int64) {
		t.Helper()
		tick += leftOut
		for ; tick < until; tick++ {
			frame := RawFrame{Video: make([]byte, 320*180*3/2), PCM: make([]byte, tickPCM(format, tick)), OutputTime: origin.Add(format.FrameTime(tick)), LeftOut: leftOut}
			leftOut = 0
			if err := encoder.Write(ctx, frame); err != nil {
				t.Fatalf("tick %d: %v", tick, err)
			}
		}
	}
	feed(70, 0)
	if _, err := enc.index.Wait(ctx, 8); err != nil {
		t.Fatal(err)
	}
	enc.currentChild().hardware = true // only a graphics encoder is replaced
	enc.currentChild().forceClose()
	feed(100, 0)
	for enc.skipped.Load() == 0 {
		if ctx.Err() != nil {
			t.Fatal("the encoder didn't start again")
		}
		time.Sleep(10 * time.Millisecond)
	}
	skipped, missing := enc.skipped.Load(), int64(0)
	for i := range int64(6) {
		at, every := enc.PieceAt(tick + 5)
		at += i % 2 * 7 // every second one beside a cut
		feed(at, 0)
		feed(at+3*every+2*every, 3*every)
		missing += 3
	}
	at, every := enc.PieceAt(tick)
	feed(at+every, 0)
	last := 9 + (at-skipped)/every - 1
	for seq := int64(8); seq < last; {
		got, err := enc.index.Wait(ctx, seq)
		if err != nil {
			var came []int64
			for _, segment := range enc.index.Since(-1, 0) {
				came = append(came, segment.Seq)
			}
			child := enc.currentChild()
			ended := "runs"
			select {
			case <-child.proc.done:
				ended = "has ended"
			default:
			}
			t.Fatalf("%v: segment %d of %d did not come; there are %v. The clock was %d ticks behind after the restart and is %d now, a segment has %d. The converter started at tick %d %s: %s",
				err, seq+1, last, came, skipped, enc.skipped.Load(), every, child.startTick, ended, child.proc.stderr.String())
		}
		if want := origin.Add(format.FrameTime((got.Seq - 9) * every)); got.Start.Sub(want).Abs() > time.Microsecond {
			t.Fatalf("segment %d begins at %s, want %s", got.Seq, got.Start.Sub(origin), want.Sub(origin))
		}
		missing -= got.Seq - seq - 1
		seq = got.Seq
	}
	if missing != 0 || enc.skipped.Load() != skipped {
		t.Fatalf("%d numbers too few are missing, and the clock is %d ticks behind, %d after the restart", missing, enc.skipped.Load(), skipped)
	}
}

// A caller that is far behind leaves out whole segments. Their numbers and their time go
// with them: what follows has the number, the time and the time stamps it would have had,
// and every sound the length the encoder expects. Where a restart has moved the cuts in
// between, the segment under way ends first.
func TestLeftOutSegmentsKeepTheClock(t *testing.T) {
	finishEveryPiece(t)
	for _, tc := range []struct {
		name     string
		num, den int
		moved    bool
	}{{"25", 25, 1, false}, {"29.97", 30000, 1001, false}, {"59.94", 60000, 1001, false}, {"29.97, the cuts have moved", 30000, 1001, true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRealEnv(t, WithoutHWDetection())
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
			defer cancel()
			format := RawFormat{Width: 320, Height: 180, FPSNum: tc.num, FPSDen: tc.den, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
			encoder, err := e.m.StartEncoder(ctx, EncoderRequest{Source: format, SegmentDuration: time.Second, LiveSource: true, StartSeq: 9, DVRWindow: time.Minute, Decision: core.Decision{VideoCodec: "h264", AudioCodec: "aac", MaxHeight: 180, BitrateKbps: 500}})
			if err != nil {
				t.Fatal(err)
			}
			defer encoder.Close()
			enc := encoder.(*continuousEncoder)
			origin, tick := time.Unix(1000, 0), int64(0)
			feed := func(until, leftOut int64) {
				t.Helper()
				tick += leftOut
				for ; tick < until; tick++ {
					frame := RawFrame{Video: make([]byte, 320*180*3/2), PCM: make([]byte, tickPCM(format, tick)), OutputTime: origin.Add(format.FrameTime(tick)), LeftOut: leftOut}
					leftOut = 0
					for i := range 320 * 180 {
						frame.Video[i] = byte(16 + (int64(i)+tick)%200)
					}
					if err := encoder.Write(ctx, frame); err != nil {
						t.Fatalf("tick %d: %v", tick, err)
					}
				}
			}
			at, every := enc.PieceAt(70)
			if at < 70 || at >= 70+every {
				t.Fatalf("segments of %d begin at %d", every, at)
			}
			if tc.moved {
				at += 5
			}
			feed(at, 0)
			feed(at+3*every+3*every+3, 3*every) // three left out, three and a little more
			before := at/every - 1              // the last whole one before the gap, counted from the first
			if tc.moved {
				before++ // the one under way ends first
			}
			next := 9 + before + 4
			got, err := enc.index.Wait(ctx, 9+before)
			if err != nil {
				t.Fatal(err)
			}
			if got.Seq != next || got.Start.Sub(origin.Add(format.FrameTime((next-9)*every))).Abs() > time.Microsecond {
				t.Fatalf("after segment %d comes %d at %s, want %d", 9+before, got.Seq, got.Start.Sub(origin), next)
			}
			if again, err := enc.index.Wait(ctx, 9+before+2); err != nil || again.Seq != next {
				t.Fatalf("whoever asks for one that was left out gets %d, %v", again.Seq, err)
			}
			first := enc.index.Since(8, 1)[0]
			stamp := func(seq int64) time.Duration {
				body, ok := enc.store.read(enc.index.ts(seq))
				if !ok {
					t.Fatalf("segment %d is missing", seq)
				}
				path := filepath.Join(t.TempDir(), "a.ts")
				if err := os.WriteFile(path, body, 0o600); err != nil {
					t.Fatal(err)
				}
				out, err := mediaproc.CommandContext(ctx, time.Minute, e.ffmpeg, "-v", "error", "-copyts", "-i", path, "-an", "-c", "copy", "-f", "framecrc", "-").Output()
				if err != nil {
					t.Fatal(err)
				}
				for _, line := range strings.Split(string(out), "\n") {
					if field := strings.Split(line, ","); strings.HasPrefix(line, "0,") {
						pts, _ := strconv.ParseInt(strings.TrimSpace(field[2]), 10, 64)
						return time.Duration(pts) * time.Second / 90000
					}
				}
				t.Fatalf("no picture in %d: %s", seq, out)
				return 0
			}
			if moved, want := stamp(got.Seq)-stamp(first.Seq), got.Start.Sub(first.Start); (moved - want).Abs() > 25*time.Millisecond { // AAC priming moves the opening run by one frame
				t.Fatalf("the time stamps go on by %s, the clock by %s", moved, want)
			}
		})
	}
}
