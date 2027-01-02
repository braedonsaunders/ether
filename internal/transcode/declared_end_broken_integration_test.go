package transcode

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The film of lateSubtitle comes from a source that breaks off after 24 of its
// 50 seconds, which ffmpeg takes for the end and leaves without an error. The
// rest must not be filled with copies of the last piece: a new run asks the
// source for it, until the session gives the source up.
func TestIntegrationSourceBreaksOffBeforeItsLastFrames(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0))
	info := e.lateSubtitle(t)
	whole, err := os.ReadFile(filepath.Join(e.dir, "late.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	const breaks = 24.0
	var cut int64
	for _, k := range info.Keyframes {
		if k.Time.Seconds() <= breaks+0.5 {
			cut = k.Offset
		}
	}
	for _, container := range []string{ContainerMatroska, ContainerFMP4, ContainerMPEGTS} {
		t.Run(container, func(t *testing.T) {
			name := container + "-broken.mkv"
			e.writeTemp(t, name, whole[:cut])
			hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{SessionID: container + "-broken", InputURL: e.url(name), Info: info,
				Decision: core.Decision{Kind: core.DecisionRemux, Container: container, VideoCopy: true, AudioCopy: true, AudioStream: 1}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { hs.Close() })
			s := hs.(*Session)
			starts := planStarts(t, hs, 0)
			missing := 0
			for n := range len(starts) - 1 {
				if starts[n+1] < breaks-0.5 {
					fetch(t, hs, n)
				}
				if starts[n] < breaks+0.5 {
					missing = n + 1
				}
			}
			for gaveUp := false; !gaveUp; {
				if err := t.Context().Err(); err != nil {
					t.Fatal(err)
				}
				s.mu.Lock()
				gaveUp = s.endSeg >= 0
				s.mu.Unlock()
				time.Sleep(10 * time.Millisecond)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if last := s.lastMediaSegLocked(); last <= missing {
				t.Fatalf("the film ends in segment %d of %v; this test needs it to end after segment %d", last, starts, missing)
			}
			for n := missing; n < len(starts)-1; n++ {
				if s.done[0][n] {
					t.Errorf("segment %d at %.0f s is ready, but the source broke off at %.0f s", n, starts[n], breaks)
				}
			}
			if s.cur == nil || s.cur.startSeg == 0 {
				t.Error("no new run asked the source for the rest")
			}
		})
	}
}
