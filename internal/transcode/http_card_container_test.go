package transcode

import (
	"bytes"
	"context"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// One long converted file goes out as it is written, whatever its container, also when
// a graphics card encodes it.
func TestAConvertedFileOfAGraphicsCardIsSentInEveryContainer(t *testing.T) {
	matroska := append([]byte{0x1a, 0x45, 0xdf, 0xa3, 0x80, 0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xec, 0x47, 0xd0}, bytes.Repeat([]byte("f"), 2000)...)
	for container, film := range map[string][]byte{
		ContainerMPEGTS: bytes.Repeat([]byte("G23456789"), 400), ContainerFMP4: bytes.Repeat([]byte("moof56789"), 400), ContainerMatroska: matroska,
	} {
		t.Run(container, func(t *testing.T) {
			fr := newFakeRunner()
			fr.encoders += " V....D h264_nvenc\n"
			fr.hwaccels += "cuda\n"
			m := newTestManager(t, fr, config.Transcode{HWAccel: AccelNVENC})
			starts := 0
			m.runner = retirementRunner{Runner: fr, start: func(c Command) (Process, error) {
				starts++
				p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
				go func() {
					defer close(p.done)
					_, p.err = c.Stdout.Write(film)
				}()
				return p, nil
			}}
			hs, err := m.StartHLS(context.Background(), core.HLSRequest{SessionID: "card", InputURL: "http://127.0.0.1/film", Info: httpInfo(), Protocol: core.ProtocolHTTP,
				Decision: core.Decision{Kind: core.DecisionTranscode, Container: container, VideoCodec: "h264", AudioCodec: "aac", SubtitleStream: -1}})
			if err != nil {
				t.Fatal(err)
			}
			if hw := m.HWAccel(); hw.Name != AccelNVENC {
				t.Fatalf("no card in the test: %+v", hw)
			}
			rec := httptest.NewRecorder()
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("the response was cut after %d of %d bytes", rec.Body.Len(), len(film))
					}
				}()
				hs.(core.HTTPSession).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
			}()
			if starts != 1 || !bytes.Equal(rec.Body.Bytes(), film) {
				t.Errorf("%d of %d bytes after %d starts", rec.Body.Len(), len(film), starts)
			}
		})
	}
}
