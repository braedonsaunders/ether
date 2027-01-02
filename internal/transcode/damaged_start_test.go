package transcode

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// What FFmpeg 8.1.3 says of a film whose pictures are all damaged. The encoder
// was never given one, so it was never opened.
const damagedFilm = `[dec:h264 @ 0x1] Decoding error: Invalid data found when processing input
[dec:h264 @ 0x1] Decode error rate 1 exceeds maximum 0.666667
[vf#0:0 @ 0x2] Cannot determine format of input 0:0 after EOF
[enc:h264_videotoolbox @ 0x3] Could not open encoder before EOF
[vost#0:0/h264_videotoolbox @ 0x4] Task finished with error code: -22 (Invalid argument)
[out#0/mpegts @ 0x5] Nothing was written into output file, because at least one of its streams received no packets.`

// What it says when the encoder refuses the picture. The line of the damaged
// film follows here as well.
const refusedPicture = `[enc:libx264 @ 0x3] Error while opening encoder - maybe incorrect parameters such as bit_rate, rate, width or height.
[vf#0:0 @ 0x2] Error sending frames to consumers: Invalid argument
[enc:libx264 @ 0x3] Could not open encoder before EOF`

// A damaged film is the film's fault: it is put aside and another file is
// looked for. A refused picture is not, and the file stays in use.
func TestADamagedFilmIsNoFailureOfTheEncoder(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		encoder      bool
	}{{"damaged film", damagedFilm, false}, {"refused picture", refusedPicture, true}} {
		t.Run(tc.name, func(t *testing.T) {
			fr := newFakeRunner()
			fr.failStart = func([]string) (string, bool) { return tc.stderr, true }
			failures := make(chan error, 4)
			m := newTestManager(t, fr, config.Transcode{HWAccel: "none"}, WithInputFailureHandler(func(_, _ string, _ time.Duration, err error) {
				failures <- err
			}))
			req := transcodeRequest(t, "damaged")
			s := startSession(t, m, req)
			if r := get(t, s, 0); r.Code != http.StatusBadGateway {
				t.Fatalf("segment 0: %d", r.Code)
			}
			if err := <-failures; errors.Is(err, ErrStartupOutput) != tc.encoder {
				t.Fatalf("the encoder is blamed = %v, want %v: %v", !tc.encoder, tc.encoder, err)
			}
			err := s.SwapInput(context.Background(), req.InputURL, req.Info, 0)
			if putAside := err != nil && strings.Contains(err.Error(), "rejected"); putAside == tc.encoder {
				t.Fatalf("the file is put aside = %v, want %v: %v", putAside, !tc.encoder, err)
			}
		})
	}
}

// The card is not to blame for a damaged film. The next file is converted on it.
func TestTheNextFileAfterADamagedOneIsConvertedOnTheCard(t *testing.T) {
	fr := newFakeRunner()
	const damaged = "http://127.0.0.1:1/source/damaged"
	fr.failStart = func(args []string) (string, bool) { return damagedFilm, argValue(args, "-i") == damaged }
	failures := make(chan error, 4)
	m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithInputFailureHandler(func(_, _ string, _ time.Duration, err error) {
		failures <- err
	}))
	req := transcodeRequest(t, "damaged-card")
	req.InputURL = damaged
	s := startSession(t, m, req)
	if r := get(t, s, 0); r.Code != http.StatusBadGateway {
		t.Fatalf("segment 0: %d", r.Code)
	}
	<-failures
	if err := s.SwapInput(context.Background(), "http://127.0.0.1:1/source/healthy", req.Info, 0); err != nil {
		t.Fatal(err)
	}
	if r := get(t, s, 0); r.Code != http.StatusOK {
		t.Fatalf("the healthy file: %d %s", r.Code, r.Body.String())
	}
	if enc := argValue(fr.lastStart(), "-c:v"); enc != "h264_videotoolbox" {
		t.Fatalf("the healthy file is converted by %s", enc)
	}
}
