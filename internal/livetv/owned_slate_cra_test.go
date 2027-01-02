package livetv

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// Use several open GOPs from one encoder so the second cut really starts
// with a CRA rather than a closed IDR.
func TestUnreadableCRAKeepsTheExistingList(t *testing.T) {
	_, ff := steadyBridgeTestManager(t)
	for _, format := range []string{"mpegts", "fmp4"} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			ext := "ts"
			if format == "fmp4" {
				ext = "m4s"
			}
			cmd := mediaproc.CommandContext(t.Context(), time.Minute, ff, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=128x96:rate=25", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo", "-t", "8", "-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1", "-x265-params", "pools=1:log-level=error:keyint=50:min-keyint=50:scenecut=0:open-gop=1:bframes=3:repeat-headers=1", "-c:a", "aac", "-f", "hls", "-hls_time", "2", "-hls_segment_type", format, "-hls_segment_filename", "cut%d."+ext, "out.m3u8")
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s %v", out, err)
			}
			read := func(file string) []byte {
				b, err := os.ReadFile(filepath.Join(dir, file))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			now := time.Unix(1_000_000, 0)
			data := read("cut1." + ext)
			// Lose first_slice_segment_in_pic_flag. The picture can no
			// longer be verified and must keep the previous trim/end path.
			k := bytes.Index(data, []byte{42, 1})
			if k < 0 || k+3 >= len(data) {
				t.Fatal("no CRA")
			}
			data[k+2] &= 127
			key := ""
			if ext == "m4s" {
				key = "init"
			}
			for _, cuts := range []int{2, 12} {
				var pair []*ownedTimeline
				for range 2 {
					tl := newOwnedTimeline("cra", slog.New(slog.DiscardHandler), func() time.Time { return now }, 0, func(slateProfile) *slateClip { t.Fatal("card"); return nil })
					tl.stopRecovery = func() {}
					tl.setRelayOutputDeadline(false, true, false)
					tl.expectStart(1, 2*time.Second)
					if key != "" {
						tl.addResource(key, read("init.mp4"), "video/mp4")
					}
					pair = append(pair, tl)
				}
				list := func(tl *ownedTimeline) []byte {
					return tl.render(func(seq int64, _ string) string { return fmt.Sprint(seq) }, func(name string) string { return name })
				}
				for i := range cuts {
					for _, tl := range pair {
						tl.ingest(&ownedSegment{dur: 2 * time.Second, data: data, format: inspectTS(data), ext: ext, mapRes: key})
					}
					if i+1 < cuts {
						now = now.Add(1100 * time.Millisecond)
						for _, tl := range pair {
							list(tl)
						}
						if _, _, err := pair[0].segment(t.Context(), int64(i)); err != nil {
							t.Fatal(err)
						}
						now = now.Add(900 * time.Millisecond)
					}
				}
				start := now
				for _, tl := range pair {
					if !tl.listsHEVCLocked() {
						t.Fatal("missing HEVC description")
					}
					tl.inputHealth = func() (UpstreamHealth, bool) {
						return UpstreamHealth{Kind: "ts", Failed: true, DataAge: now.Sub(start)}, true
					}
					tl.noteInputFailure()
				}
				// Only the first timeline sees segment requests. The control
				// follows the existing trim and end path without early publication.
				end := 51 * time.Second
				if cuts == 2 {
					end = 14 * time.Second
				}
				for elapsed := time.Duration(0); elapsed <= end; elapsed += 50 * time.Millisecond {
					now = start.Add(elapsed)
					for _, tl := range pair {
						tl.tickLocked(now)
						if tl.slating != 0 || (tl.recoveryFailed != nil) != (elapsed == end) {
							t.Fatalf("%d cuts at %v, hold %d, error %v", cuts, elapsed, tl.slating, tl.recoveryFailed)
						}
					}
					if elapsed%(2*time.Second) == 1100*time.Millisecond && !bytes.Equal(list(pair[0]), list(pair[1])) {
						t.Fatalf("different CRA list after %v", elapsed)
					}
				}
			}
		})
	}
}
