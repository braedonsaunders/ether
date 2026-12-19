package transcode

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// A Plex Android encode without an offset publishes the full timeline and
// the player asks for its resume segment first. The only encoder run starts
// at that segment, and serving it does not restart the encoder.
func TestHLSEncodeStartsAtFirstSegmentAt(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{})
	req := transcodeRequest(t, "resume-encode")
	if !req.Decision.EncodesVideo(req.Info) {
		t.Fatalf("fixture does not encode video: %+v", req.Decision)
	}
	req.Decision.Container = ContainerMatroska
	req.FirstSegmentAt = 5*time.Minute + 12*time.Second
	s := startSession(t, m, req)
	s.mu.Lock()
	at := s.plan.IndexAt(req.FirstSegmentAt)
	run, start := s.cur, s.segStart(at)
	s.mu.Unlock()
	if at <= 0 || run == nil || run.startSeg != at || run.spec.Start != start {
		t.Fatalf("first run starts at segment %v, want %d (%v)", run, at, start)
	}
	if got := strings.Join(fr.lastStart(), " "); strings.Contains(got, "-ss 0.000") || !strings.Contains(got, "-ss ") {
		t.Fatalf("encoder did not seek to the resume segment: %s", got)
	}
	if rec := get(t, s, at); rec.Code != http.StatusOK {
		t.Fatalf("resume segment: %d %s", rec.Code, rec.Body)
	}
	if got := fr.startCount(); got != 1 {
		t.Fatalf("encoder runs = %d, want one", got)
	}
}
