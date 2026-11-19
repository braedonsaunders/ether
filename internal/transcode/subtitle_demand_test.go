package transcode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// withTextSubtitle adds an embedded text track served as an HLS WebVTT
// rendition (ServeTextSubtitleSegment).
func withTextSubtitle(req core.HLSRequest) (core.HLSRequest, int) {
	index := len(req.Info.Streams) + 10
	req.Info.Streams = append(req.Info.Streams, core.StreamInfo{Index: index, Type: "subtitle", Codec: "subrip", Language: "eng"})
	req.TextSubtitleStreams = []int{index}
	req.ReleaseID = "subtitle-demand-release"
	return req, index
}

// subtitleAnswered fetches subtitle segment n as AVPlayer does: it abandons
// the request after `within`.
func subtitleAnswered(s *Session, index, n int, within time.Duration) (int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	rec := httptest.NewRecorder()
	s.ServeTextSubtitleSegment(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), index, n)
	return rec.Code, ctx.Err() == nil
}

// AVPlayer buffers subtitle fragments ahead of its video and stalls playback
// when one is not answered within about four seconds. A fragment past the
// paused copy's lead used to wait for video requests to move the playhead,
// and the player stopped requesting video while it waited (Rings of Power,
// subtitles 761/810/860: 499s for minutes, then a reload).
func TestSubtitleRequestResumesThePausedRun(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = 5 * time.Millisecond
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute))
	req, index := withTextSubtitle(remuxRequest(t, "subtitle-demand-copy", time.Hour))
	s := startSession(t, m, req)
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("segment 0: %d", r.Code)
	}
	waitFor(t, "copy paused ahead of the player", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur != nil && s.cur.paused && s.cur.maxDone > s.aheadLimit()
	})
	s.mu.Lock()
	head, playhead := s.cur.maxDone, s.lastReq
	s.mu.Unlock()

	want := head + 5
	if code, ok := subtitleAnswered(s, index, want, 4*time.Second); !ok || code != 200 {
		t.Fatalf("subtitle %d past the paused head %d: answered=%v code=%d", want, head, ok, code)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastReq != playhead {
		t.Errorf("a subtitle request moved the playhead %d -> %d", playhead, s.lastReq)
	}
	if got := fr.startCount(); got != 1 {
		t.Errorf("ffmpeg starts = %d, want the paused run resumed, not restarted", got)
	}
}

// Where the throttle stops ffmpeg (no SIGSTOP), a subtitle request restarts
// it where it stopped, not at the subtitle's segment.
func TestSubtitleRequestRestartsAThrottleStoppedRun(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = time.Millisecond
	fr.noPause = true
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute))
	req, index := withTextSubtitle(remuxRequest(t, "subtitle-demand-stop", time.Hour))
	s := startSession(t, m, req)
	first := fr.lastProc()
	waitFor(t, "throttle stop", first.wasKilled)
	s.mu.Lock()
	resumeAt := s.resumeAt
	s.mu.Unlock()
	if resumeAt < 5 {
		t.Fatalf("resumeAt = %d", resumeAt)
	}
	if code, ok := subtitleAnswered(s, index, resumeAt+2, 4*time.Second); !ok || code != 200 {
		t.Fatalf("subtitle %d past the stopped head: answered=%v code=%d", resumeAt+2, ok, code)
	}
	if got := fr.startCount(); got != 2 {
		t.Fatalf("ffmpeg starts = %d, want one restart", got)
	}
	if got, want := argValue(fr.lastStart(), "-ss"), secs(time.Duration(resumeAt)*4*time.Second); got != want {
		t.Errorf("restarted at %s, want the stopped head %d at %s", got, resumeAt, want)
	}
}

// A transcode keeps only four segments ready. Players fetch subtitles more
// than that ahead of the video they hold, so the subtitle request has to
// carry the encoder past that window.
func TestSubtitleRequestCarriesATranscodePastItsWindow(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = 5 * time.Millisecond
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute))
	req, index := withTextSubtitle(transcodeRequest(t, "subtitle-demand-encode"))
	s := startSession(t, m, req)
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("segment 0: %d", r.Code)
	}
	waitFor(t, "transcode paused at its window", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur != nil && s.cur.paused
	})
	s.mu.Lock()
	want := s.lastReq + s.aheadLimit() + 8
	s.mu.Unlock()
	if code, ok := subtitleAnswered(s, index, want, 4*time.Second); !ok || code != 200 {
		t.Fatalf("subtitle %d: answered=%v code=%d", want, ok, code)
	}
	// Once that fragment exists the throttle holds the encoder again.
	waitFor(t, "paused after the subtitle window", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur != nil && s.cur.paused
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.maxDone > want+s.aheadLimit()+2 {
		t.Errorf("encoder ran to %d for a subtitle request at %d", s.cur.maxDone, want)
	}
}

// A request for a fragment far past the video (AVPlayer asking for the last
// subtitle of the title) must not remux or encode the rest of the title.
func TestSubtitleRequestPastTheLeadCapDoesNotPullTheEncoder(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = 5 * time.Millisecond
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute))
	req, index := withTextSubtitle(remuxRequest(t, "subtitle-demand-cap", time.Hour))
	s := startSession(t, m, req)
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("segment 0: %d", r.Code)
	}
	waitFor(t, "copy paused ahead of the player", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur != nil && s.cur.paused && s.cur.maxDone > s.aheadLimit()
	})
	// The collector can publish what ffmpeg wrote just before the pause.
	head := -1
	for settled := 0; settled < 4; time.Sleep(50 * time.Millisecond) {
		s.mu.Lock()
		if s.cur.maxDone == head {
			settled++
		} else {
			head, settled = s.cur.maxDone, 0
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	far := s.lastReq + s.subtitleLeadLimit() + 5
	s.mu.Unlock()
	if _, ok := subtitleAnswered(s, index, far, time.Second); ok {
		t.Fatalf("subtitle %d past the lead cap was answered", far)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil || !s.cur.paused || s.cur.maxDone != head {
		t.Errorf("encoder moved for a subtitle past the cap: head %d, run %v", head, s.cur != nil)
	}
}

// A transcode keeps only a short far-ahead window, but a subtitle request may
// pull it further (subtitleLeadLimit). The segments it pulled are the current
// run's lead: pruning them left the subtitle waiting on a segment that was
// published and deleted in the same poll, and the video fetched it again
// with a restart.
func TestSubtitlePulledTranscodeLeadIsNotPruned(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = 2 * time.Millisecond
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute))
	req, index := withTextSubtitle(transcodeRequest(t, "subtitle-demand-prune"))
	s := startSession(t, m, req)
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("segment 0: %d", r.Code)
	}
	waitFor(t, "transcode paused at its window", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur != nil && s.cur.paused
	})
	s.mu.Lock()
	far := 2*s.aheadLimit() + 8
	want := s.lastReq + s.subtitleLeadLimit() - 1
	s.mu.Unlock()
	if want <= far*2 {
		t.Fatalf("subtitle %d does not reach past the far-ahead ceiling %d", want, 2*far)
	}
	if code, ok := subtitleAnswered(s, index, want, 4*time.Second); !ok || code != 200 {
		t.Fatalf("subtitle %d: answered=%v code=%d", want, ok, code)
	}
	// Pruning runs as video is delivered.
	if r := get(t, s, 1); r.Code != 200 {
		t.Fatalf("segment 1: %d", r.Code)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.done[0][want] {
		t.Errorf("segment %d the subtitle pulled was pruned", want)
	}
}
