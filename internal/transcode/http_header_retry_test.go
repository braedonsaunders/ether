package transcode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// A converter that dies right after the file's header has sent nothing to the app yet:
// the next try answers the same request, and the third decodes on the processor.
func TestAConvertedFileSurvivesADeathAfterItsHeader(t *testing.T) {
	header, film := bytes.Repeat([]byte("h"), 564), bytes.Repeat([]byte("f"), 4000)
	for _, tc := range []struct {
		name   string
		accel  string
		deaths int
		said   string
	}{
		{"once, processor", "none", 1, "something nobody has seen before\n"},
		{"twice, graphics card", "nvenc", 2, "something nobody has seen before\n"},
		{"once, the card can't read it", "nvenc", 1, "[vf#0:0 @ 0x1] Error reinitializing filters!\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := newFakeRunner()
			fr.encoders += " V....D h264_nvenc\n"
			fr.hwaccels += "cuda\n"
			m := newTestManager(t, fr, config.Transcode{HWAccel: tc.accel})
			var starts [][]string
			m.runner = retirementRunner{Runner: fr, start: func(c Command) (Process, error) {
				starts = append(starts, c.Args)
				dies := len(starts) <= tc.deaths
				p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
				go func() {
					defer close(p.done)
					_, _ = c.Stdout.Write(header)
					if dies {
						_, _ = io.WriteString(c.Stderr, tc.said)
						p.err = errors.New("exit status 1")
						return
					}
					_, _ = c.Stdout.Write(film)
				}()
				return p, nil
			}}
			hs, err := m.StartHLS(context.Background(), core.HLSRequest{SessionID: "header", InputURL: "http://127.0.0.1/film", Info: httpInfo(), Protocol: core.ProtocolHTTP,
				Decision: core.Decision{Kind: core.DecisionTranscode, Container: "mpegts", VideoCodec: "h264", AudioCodec: "aac", SubtitleStream: -1}})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			hs.(core.HTTPSession).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
			if want := append(slices.Clone(header), film...); rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), want) {
				t.Fatalf("status %d, %d bytes after %d starts, want one whole file of %d", rec.Code, rec.Body.Len(), len(starts), len(want))
			}
			if last := starts[len(starts)-1]; tc.accel != "none" && (slices.Contains(last, "-hwaccel") || !slices.Contains(starts[0], "-hwaccel") || argValue(last, "-c:v") != "h264_nvenc") {
				t.Errorf("not read by the processor and written by the card: %v", last)
			}
		})
	}
}
