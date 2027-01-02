package transcode

import (
	"os/exec"
	"testing"
	"time"
)

// Lose the same 9.97 s in each stream. The next video timestamp is
// 10.01 s away, the next PCM packet is less than 10 s away.
func TestLiveGapKeepsAudioAndPictureTogether(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg missing")
	}
	run := func(input, flag, filter, format string) int {
		cmd := exec.CommandContext(t.Context(), ff, "-v", "error", "-f", "lavfi", "-i", input, flag, filter, "-f", format, "pipe:1")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %s", err, err.(*exec.ExitError).Stderr)
		}
		return len(out)
	}
	v := run("color=black:s=16x16:rate=25:d=2", "-vf", "settb=1/48000,setpts='PTS+gte(N,25)*478560',"+liveVideoJumps(RawFormat{FPSDen: 1, FPSNum: 25}, 10)+"fps=25", "rawvideo")
	a := run("sine=sample_rate=48000:duration=2", "-af", "asetpts='PTS+gte(N,48000)*478560',"+liveAudioJumps(10)+"aresample=48000:async=1", "s16le")
	video, audio := time.Duration(v/384)*time.Second/25, time.Duration(a/2)*time.Second/48000
	if (video - audio).Abs() > 50*time.Millisecond {
		t.Fatalf("after a common gap, video %v, sound %v", video, audio)
	}
}
