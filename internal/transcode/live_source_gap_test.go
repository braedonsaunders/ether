package transcode

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// The timestamp filter sees decoded source pictures, before bwdif can
// turn each one into two fields. Give sound and picture the same loss.
func TestLiveGapAtTheSourcePictureRate(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg missing")
	}
	run := func(input, flag, filter, format string) int {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), ff, "-v", "error", "-f", "lavfi", "-i", input, flag, filter, "-f", format, "pipe:1")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %s", err, err.(*exec.ExitError).Stderr)
		}
		return len(out)
	}
	for _, ms := range []int{9950, 9980, 9990, 10000, 10010, 10050} {
		audio := run("sine=sample_rate=48000:duration=2", "-af", fmt.Sprintf("asetpts='PTS+gte(N,48000)*%d',", ms*48)+liveAudioJumps(10)+"aresample=48000:async=1", "s16le")
		sound := time.Duration(audio/2) * time.Second / 48000
		for _, tc := range []struct {
			name, rate string
			num, den   int
			fields     bool
		}{
			{"25i", "25", 50, 1, true}, {"25p", "25", 25, 1, false}, {"29.97i", "30000/1001", 60000, 1001, true}, {"50p", "50", 50, 1, false},
		} {
			t.Run(fmt.Sprintf("%s/%dms", tc.name, ms), func(t *testing.T) {
				vf := fmt.Sprintf("settb=1/120000,setpts='PTS+gte(T,1)*%d',", ms*120)
				if tc.fields {
					vf += "setfield=tff,"
				}
				vf += liveVideoJumps(RawFormat{FPSNum: tc.num, FPSDen: tc.den}, 10)
				if tc.fields {
					vf += "bwdif=mode=send_field:deint=interlaced,"
				}
				vf += fmt.Sprintf("fps=%d/%d", tc.num, tc.den)
				v := run("color=black:s=32x32:rate="+tc.rate+":d=2", "-vf", vf, "rawvideo")
				picture := time.Duration(v/1536) * time.Second * time.Duration(tc.den) / time.Duration(tc.num)
				if (picture-sound).Abs() > 50*time.Millisecond || (sound > 10*time.Second) != (ms <= 10000) {
					t.Errorf("picture %v, sound %v", picture, sound)
				}
			})
		}
	}
}

// Run the live decoder without probe metadata. After the gap a white
// picture and a tone must return together, regardless of the amount of
// filler retained by the live assembler.
func TestLiveGapThroughInterlacedDecoder(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection())
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	file := filepath.Join(e.dir, "interlaced.mkv")
	cmd := exec.CommandContext(ctx, e.ffmpeg, "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=160x96:rate=25:d=6",
		"-f", "lavfi", "-i", "sine=sample_rate=48000:d=6",
		"-vf", "drawbox=w=32:h=32:color=black:t=fill,drawbox=w=32:h=32:color=white:t=fill:enable='gte(t,2)',setfield=tff,settb=1/1000,setpts='PTS+gte(N,50)*9990'",
		"-af", "volume=0:enable='lt(t,2)',asetpts='PTS+gte(N,96000)*479520'",
		"-fps_mode", "passthrough", "-enc_time_base:v", "1/1000", "-c:v", "ffv1", "-level", "3", "-c:a", "pcm_s16le", file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	f := RawFormat{Width: 160, Height: 96, FPSNum: 50, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	d, err := e.m.StartDecoder(ctx, DecoderRequest{InputURL: file, Format: f, Live: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	picture, sound := -1, -1
	for i := range 15 * 50 {
		frame, err := d.Next(ctx)
		if err != nil {
			t.Fatalf("picture tick %d, sound tick %d: %v", picture, sound, err)
		}
		if picture < 0 && len(frame.Video) > 0 && frame.Video[0] > 180 {
			picture = i
		}
		if sound < 0 && !silentPCM(frame.PCM) {
			sound = i
		}
		frame.ReleaseVideo()
		if picture >= 0 && sound >= 0 {
			break
		}
	}
	t.Logf("picture tick %d, sound tick %d", picture, sound)
	if picture < 90 || sound < 90 || picture-sound > 3 || sound-picture > 3 {
		t.Fatal("picture and sound returned separately")
	}
}
