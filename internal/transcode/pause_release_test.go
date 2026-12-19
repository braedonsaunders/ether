package transcode

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestPausedDASHOpenReleasesProducerAndServesLaterDemand(t *testing.T) {
	fr := newFakeRunner()
	fr.noPause = true
	m := newTestManager(t, fr, config.Transcode{})
	req := dashRequest(t, "paused-dash", time.Hour)
	req.FirstSegmentAt = 44 * time.Minute
	s := startDASHSession(t, m, req)
	first := s.startupSegment + 1
	for _, track := range []int{0, 1} {
		if rec := media(t, s, track, first); rec.Code != http.StatusOK {
			t.Fatalf("initial DASH track %d: %d %s", track, rec.Code, rec.Body)
		}
	}
	s.PlaybackState("paused")
	waitFor(t, "released DASH producer", func() bool {
		status := s.EncoderStatus()
		return status != nil && status.Phase == "released"
	})
	before := fr.startCount()
	s.ServeManifest(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/start.mpd", nil))
	if rec := media(t, s, 0, first); rec.Code != http.StatusOK || fr.startCount() != before {
		t.Fatalf("paused cache read: HTTP %d, runs %d (before %d)", rec.Code, fr.startCount(), before)
	}
	s.PlaybackState("playing")
	if rec := media(t, s, 0, first+20); rec.Code != http.StatusOK || fr.startCount() != before+1 {
		t.Fatalf("resumed DASH: HTTP %d, runs %d (before %d)", rec.Code, fr.startCount(), before)
	}
}

func TestPausedVideoReleasesSlotAndResumesHLS(t *testing.T) {
	for _, tc := range []struct {
		name, container string
		continuous      bool
	}{
		{name: "Plex Android TV", container: ContainerMatroska},
		{name: "Jellyfin", container: ContainerMPEGTS},
		{name: "Vela", container: ContainerFMP4, continuous: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var elapsed atomic.Int64
			base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
			now := func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
			fr := newFakeRunner()
			m := newTestManager(t, fr, config.Transcode{MaxTranscodes: 1}, withNow(now))
			req := transcodeRequest(t, "paused")
			req.Decision.Container = tc.container
			req.Continuous = tc.continuous
			s := startSession(t, m, req)
			if rec := get(t, s, 0); rec.Code != http.StatusOK {
				t.Fatalf("initial segment: %d %s", rec.Code, rec.Body)
			}
			s.PlaybackState("paused")
			for _, pause := range []time.Duration{5 * time.Minute, 14 * time.Minute, 15 * time.Minute} {
				elapsed.Store(int64(pause))
				s.PlaybackState("paused")
				m.reapIdle(now())
				if pause < 15*time.Minute && !m.VideoEncoderBusy("") {
					t.Fatal("encoder released before the timeout")
				}
			}
			waitFor(t, "released encoder and slot", func() bool {
				status := s.EncoderStatus()
				return status != nil && status.Phase == "released" && !m.VideoEncoderBusy("")
			})
			if _, ok := m.Session(s.ID()); !ok {
				t.Fatal("pause release removed the session")
			}
			before := fr.startCount()
			s.ServePlaylist(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/index.m3u8", nil))
			if fr.startCount() != before {
				t.Fatal("playlist polling reacquired the slot")
			}
			other := startSession(t, m, transcodeRequest(t, "other"))
			const segment = 45
			rec := get(t, s, segment)
			if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "video conversion slot") {
				t.Fatalf("capacity refusal: %d %s", rec.Code, rec.Body)
			}
			if err := other.Close(); err != nil {
				t.Fatal(err)
			}
			// Resume can request the first missing segment before its playing
			// report. That report may itself depend on data reaching the player.
			if rec = get(t, s, segment); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
				t.Fatalf("resumed segment: %d %s", rec.Code, rec.Body)
			}
			s.PlaybackState("playing")
			s.mu.Lock()
			run := s.cur
			want := s.segStart(segment)
			s.mu.Unlock()
			if run == nil || run.startSeg != segment || run.spec.Start != want {
				t.Fatalf("resume did not restart at segment %d (%v)", segment, want)
			}
			if _, err := m.StartHLS(t.Context(), transcodeRequest(t, "third")); !errors.Is(err, ErrTooManyTranscodes) {
				t.Fatalf("resumed encoder failed to reacquire the slot: %v", err)
			}
		})
	}
}
