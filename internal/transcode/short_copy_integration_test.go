package transcode

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The film goes on in a copy that is shorter, or its picture ends before the length that
// the file states. The converter reads nothing past that and, with E-AC-3 copied into
// fMP4, ends with an error. That is the end of the film and no fault of a card (#2041).
func TestIntegrationFilmEndsWhereAShorterCopyEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		dash bool
		swap bool // to a shorter copy; otherwise the picture is shorter than the file says
	}{{"DASH, a shorter copy", true, true}, {"DASH, a short picture", true, false}, {"HLS, a shorter copy", false, true}, {"HLS, a short picture", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRealEnv(t, WithoutHWDetection(), WithBuffering(2*time.Second, 0, 0))
			e.gen(t, "long.mkv", 40, "-c:v", "libx264", "-preset", "ultrafast", "-g", "24", "-c:a", "eac3", "-ac", "2")
			e.runGen(t, "short.mkv", []string{"-hide_banner", "-loglevel", "error", "-y", "-i", filepath.Join(e.dir, "long.mkv"), "-t", "21", "-c", "copy", filepath.Join(e.dir, "short.mkv")})
			if !tc.swap {
				e.runGen(t, "short.mkv", []string{"-hide_banner", "-loglevel", "error", "-y", "-i", filepath.Join(e.dir, "short.mkv"), "-i", filepath.Join(e.dir, "long.mkv"),
					"-map", "0:v", "-map", "1:a", "-c", "copy", filepath.Join(e.dir, "picture.mkv")})
			}
			probe := func(name string) (string, *core.MediaInfo) {
				path := filepath.Join(e.dir, name)
				info, err := e.m.Probe(t.Context(), path)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("%s: %v estimated=%v", name, info.Duration, info.Estimated)
				return path, info
			}
			first := "long.mkv"
			if !tc.swap {
				first = "picture.mkv"
			}
			input, info := probe(first)
			req := core.HLSRequest{SessionID: "short", InputURL: input, Info: *info, Decision: core.Decision{
				Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264", MaxHeight: 240, AudioCopy: true, AudioStream: 1, SubtitleStream: -1}}
			if tc.dash {
				req.Protocol = core.ProtocolDASH
			}
			hs, err := e.m.StartHLS(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			s := hs.(*Session)
			ask := func(n int) *httptest.ResponseRecorder {
				if tc.dash {
					return media(t, s, 0, n)
				}
				return get(t, s, n)
			}
			defer s.Close()
			if rec := ask(0); rec.Code != http.StatusOK {
				t.Fatalf("the first segment: %d %s", rec.Code, rec.Body.String())
			}
			if tc.swap {
				short, shortInfo := probe("short.mkv")
				if err := s.SwapInput(t.Context(), short, *shortInfo, 10*time.Second); err != nil {
					t.Fatal(err)
				}
			}
			ended := false
			for n := 1; n <= s.total; n++ {
				rec := ask(n)
				t.Logf("segment %d: %d with %d bytes", n, rec.Code, rec.Body.Len())
				if rec.Code == http.StatusNotFound {
					ended = true
					break
				}
				if rec.Code != http.StatusOK {
					t.Fatalf("segment %d: %d %s", n, rec.Code, rec.Body.String())
				}
			}
			if !ended {
				t.Error("the film doesn't end")
			}
		})
	}
}
