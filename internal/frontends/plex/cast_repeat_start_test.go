package plex

import (
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A Chromecast reopens the same direct-stream start while the first response
// is still wanted. The second start must reuse the running session.
func TestStartHTTPRepeatStartReusesSession(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: false, Container: "mkv"}
	q := "/video/:/transcode/universal/start?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=cast-http&protocol=http&directPlay=0&directStream=1&offset=889&X-Plex-Product=Plex+Cast&X-Plex-Platform=Chromecast"
	hdr := []string{"X-Plex-Product", "Plex Cast", "X-Plex-Platform", "Chromecast", "X-Plex-Client-Identifier", "cast-1"}
	f.get(t, decisionPath(q), hdr...)
	for i := 0; i < 3; i++ {
		rec := f.get(t, q, hdr...)
		if rec.Code != http.StatusOK {
			t.Fatalf("start %d: %d", i, rec.Code)
		}
		if len(f.trans.stopped) != 0 {
			t.Fatalf("start %d rebuilt the session: %v", i, f.trans.stopped)
		}
	}
}

// The usenet source finishes probing after the first start: its play session
// then reports a complete stream list. That is no reason to tear down the
// running encoder when the client repeats the same start.
func TestStartHTTPRepeatStartAfterProbeCompletes(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.playback.info.StreamListIncomplete = true
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: false, Container: "mkv"}
	q := "/video/:/transcode/universal/start?path=%2Flibrary%2Fmetadata%2F1000000000000550&session=cast-http&protocol=http&directPlay=0&directStream=1&offset=889"
	hdr := []string{"X-Plex-Product", "Plex Cast", "X-Plex-Platform", "Chromecast", "X-Plex-Client-Identifier", "cast-1"}
	f.get(t, decisionPath(q), hdr...)
	if rec := f.get(t, q, hdr...); rec.Code != http.StatusOK {
		t.Fatalf("first start: %d", rec.Code)
	}
	f.playback.mu.Lock()
	for _, ps := range f.playback.sessions {
		ps.Info.StreamListIncomplete = false
	}
	f.playback.mu.Unlock()
	if rec := f.get(t, q, hdr...); rec.Code != http.StatusOK {
		t.Fatalf("second start: %d", rec.Code)
	}
	if len(f.trans.stopped) != 0 {
		t.Fatalf("repeat start rebuilt the session: %v", f.trans.stopped)
	}
}
