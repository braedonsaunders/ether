package playback

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPausedOpenAtResumeDoesNotFailOnClose(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reports    []string
		bytes      int64
		media      bool
		pausedOpen bool
		failure    string
	}{
		{name: "paused tab", bytes: 34 << 20, pausedOpen: true, reports: []string{"buffering", "paused", "paused", "stopped"}},
		{name: "buffering without picture", bytes: 1024, reports: []string{"buffering"}, failure: core.AppStoppedWaiting},
		{name: "stopped after delivery without a playing report", bytes: 30 << 20, media: true, reports: []string{"buffering", "stopped"}},
		{name: "stopped after a large header read", bytes: 5 << 20, reports: []string{"buffering", "stopped"}, failure: core.AppStoppedWaiting},
		{name: "resume then stall", reports: []string{"paused", "buffering", "stopped"}, failure: core.AppStoppedWaiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Hour)}, []string{"A"})
			ps := h.prepare(owner, movieKey, "plex-web")
			s := h.m.lookup(ps.ID)
			h.m.NotePlayRequest(ps.ID, h.clock.Now())
			s.mediaBytes.Store(tc.bytes)
			if tc.media {
				s.noteStartupMedia(s.current(), h.clock.Now())
			}
			for _, state := range tc.reports {
				h.clock.Advance(time.Second)
				h.m.PlaybackSessionProgress(ps.ID, 44*time.Minute, state)
			}
			h.m.Stop(ps.ID)
			exp := s.snapshot(h.clock.Now()).Experience
			if exp == nil || exp.Pictured || exp.PausedOpen != tc.pausedOpen || exp.StartFailure != tc.failure {
				t.Fatalf("experience %+v, want no picture and failure %q", exp, tc.failure)
			}
		})
	}
}

func TestStartupDeliveryUsesWrittenSourceOffsets(t *testing.T) {
	for _, tc := range []struct {
		name                string
		start, length       int64
		pictured, delivered bool
	}{
		{name: "large opening header", length: 128 << 10},
		{name: "tail index", start: 240 << 10, length: 16 << 10},
		{name: "first media byte", start: 128<<10 - 1, length: 2, delivered: true},
		{name: "short playback with a picture", length: 1024, pictured: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 256<<10, time.Hour)}, []string{"A"})
			ps := h.prepare(owner, movieKey, "plex-web")
			s := h.m.lookup(ps.ID)
			g := s.current()
			g.mu.Lock()
			g.info.StartupMedia = core.MediaByteSpan{Start: 128 << 10, End: 240 << 10}
			g.info.Estimated = false
			g.mu.Unlock()

			h.m.NotePlayRequest(ps.ID, h.clock.Now())
			if err := h.m.streamClientRange(t.Context(), io.Discard, s, g, tc.start, tc.length, false, false, nil); err != nil {
				t.Fatal(err)
			}
			if tc.pictured {
				h.m.PlaybackSessionProgress(ps.ID, time.Second, "playing")
			}
			h.m.NotePlayerFailure(ps.ID)
			snap := s.snapshot(h.clock.Now())
			if snap.StartupMediaDelivered() != tc.delivered || snap.Experience == nil ||
				snap.Experience.Pictured != tc.pictured ||
				(snap.Experience.StartFailure != "") != (!tc.delivered && !tc.pictured) {
				t.Fatalf("startup delivery %v, experience %+v", snap.StartupMediaDelivered(), snap.Experience)
			}
		})
	}
}

// TestExperienceAccountsStartAndBufferingFromTimelines pins the start-time
// and buffering accounting Activity › Experience reports: Plex from its
// explicit states, Jellyfin/Emby/Silo inferred from positions, startup
// excluded, seeks and pauses never read as stalls.
func TestExperienceAccountsStartAndBufferingFromTimelines(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Hour)}, []string{"A"})
	exp := func(id string) core.PlayExperience {
		t.Helper()
		ps, ok := h.m.Session(id)
		if !ok || ps.Experience == nil {
			t.Fatalf("session %s has no experience", id)
		}
		return *ps.Experience
	}

	// Plex: the decision is the play request; buffering before the first
	// "playing" is startup.
	plex := h.prepare(owner, movieKey, "plex-tv")
	step := func(client string, key core.RatingKey, d time.Duration, pos time.Duration, state string) {
		h.clock.Advance(d)
		h.m.PlaybackProgress(owner.ID, client, key, pos, state)
	}
	step("plex-tv", movieKey, time.Second, 0, "buffering")
	step("plex-tv", movieKey, 2*time.Second, 0, "playing")
	if e := exp(plex.ID); !e.Pictured || e.StartTime != 3*time.Second || e.BufferEvents != 0 || e.Buffering != 0 {
		t.Fatalf("plex start %+v", e)
	}
	step("plex-tv", movieKey, 10*time.Second, 10*time.Second, "playing")
	step("plex-tv", movieKey, 2*time.Second, 12*time.Second, "buffering")
	step("plex-tv", movieKey, 4*time.Second, 12*time.Second, "playing") // 4 s stall
	step("plex-tv", movieKey, time.Second, 13*time.Second, "buffering") // a 1 s blip
	step("plex-tv", movieKey, time.Second, 13*time.Second, "paused")    // under the floor: not a stall
	step("plex-tv", movieKey, time.Second, 13*time.Second, "buffering") // still open, only 2 s so far
	h.clock.Advance(2 * time.Second)
	if e := exp(plex.ID); e.StartTime != 3*time.Second || e.BufferEvents != 1 || e.Buffering != 4*time.Second {
		t.Fatalf("plex buffering %+v", e)
	}
	step("plex-tv", movieKey, 0, 13*time.Second, "playing")
	// A seek: the player rebuffers at the new position. Not a stall.
	step("plex-tv", movieKey, time.Second, 600*time.Second, "buffering")
	step("plex-tv", movieKey, 6*time.Second, 600*time.Second, "playing")
	if e := exp(plex.ID); e.BufferEvents != 1 || e.Buffering != 4*time.Second {
		t.Fatalf("plex seek counted as a stall %+v", e)
	}
	step("plex-tv", movieKey, time.Hour, 600*time.Second, "buffering") // a vanished client is capped
	step("plex-tv", movieKey, time.Hour, 600*time.Second, "stopped")
	if e := exp(plex.ID); e.BufferEvents != 2 || e.Buffering != 4*time.Second+bufferingCap {
		t.Fatalf("plex capped stall %+v", e)
	}

	// Jellyfin: the plan arrived before the source opened; the earliest
	// play request wins. Positions prove the picture and the stalls.
	caps := defaultCaps("jf")
	caps.Protocol = "jellyfin"
	caps.InferBuffering = true
	jf, err := h.m.Prepare(context.Background(), owner, movie2, caps)
	if err != nil {
		t.Fatal(err)
	}
	h.m.NotePlayRequest(jf.ID, h.clock.Now().Add(-2*time.Second))
	step("jf", movie2, time.Second, 0, "playing")                // start report: baseline
	step("jf", movie2, 10*time.Second, 8*time.Second, "playing") // picture 8 s before this report
	if e := exp(jf.ID); !e.Pictured || e.StartTime != 5*time.Second {
		t.Fatalf("jellyfin start %+v", e)
	}
	step("jf", movie2, 10*time.Second, 18*time.Second, "playing") // smooth
	step("jf", movie2, 10*time.Second, 22*time.Second, "playing") // 6 s stall, recovered
	step("jf", movie2, 10*time.Second, 22*time.Second, "playing") // 10 s stall, ongoing
	step("jf", movie2, 10*time.Second, 22*time.Second, "playing") // same stall continues
	step("jf", movie2, 10*time.Second, 30*time.Second, "playing") // 2 s tail: below the minimum
	step("jf", movie2, 10*time.Second, 5*time.Second, "playing")  // seek back
	step("jf", movie2, 5*time.Second, 300*time.Second, "playing") // seek forward
	step("jf", movie2, 10*time.Second, 300*time.Second, "paused")
	step("jf", movie2, time.Minute, 300*time.Second, "playing") // resumed: new baseline
	step("jf", movie2, 10*time.Second, 310*time.Second, "playing")
	if e := exp(jf.ID); e.BufferEvents != 2 || e.Buffering != 26*time.Second || e.StartTime != 5*time.Second {
		t.Fatalf("jellyfin buffering %+v", e)
	}

	// Startup failure reports arriving after a confirmed picture preserve the start.
	h.m.NoteFailedStart(plex.ID, "stalled")
	if e := exp(plex.ID); !e.Pictured || e.StartTime != 3*time.Second || e.StartFailure != "" {
		t.Fatalf("confirmed start %+v", e)
	}

	failed := h.prepare(owner, movieKey, "failed-start-client")
	h.m.NoteFailedStart(failed.ID, "stalled")
	if e := exp(failed.ID); e.Pictured || e.StartTime >= 0 || e.StartFailure != "stalled" {
		t.Fatalf("failed start %+v", e)
	}
}

func TestPlexStartTimeExcludesPrePicturePauses(t *testing.T) {
	request := time.Unix(100, 0)
	var e experienceState
	e.noteRequest(request)
	e.observe(request.Add(2*time.Second), true, 0, "paused")
	e.observe(request.Add(time.Minute), true, 0, "paused")
	e.observe(request.Add(20*time.Minute), true, 0, "buffering")
	picture := request.Add(20*time.Minute + 3*time.Second)
	e.observe(picture, true, 0, "playing")
	got := e.snapshot(picture)
	if !got.Pictured || got.PicturedAt != picture || got.StartTime != 5*time.Second || got.BufferEvents != 0 {
		t.Fatalf("start experience = %+v", got)
	}
}

func TestStartupStallRequiresPlayingReportsAtTheStartingPosition(t *testing.T) {
	at := time.Unix(1000, 0)
	var e experienceState
	e.observe(at, true, 0, "playing")
	if e.snapshot(at.Add(time.Second)).StartupStalled || e.snapshot(at.Add(10*time.Second)).StartupStalled {
		t.Fatal("elapsed wall time without playing reports marked a stall")
	}
	for i := 1; i <= 3; i++ {
		e.observe(at.Add(time.Duration(i)*time.Second), true, 0, "playing")
	}
	if !e.snapshot(at.Add(3 * time.Second)).StartupStalled {
		t.Fatal("three seconds of playing reports at the start did not mark a stall")
	}
	var advancing experienceState
	advancing.observe(at, true, 10*time.Minute, "playing")
	advancing.observe(at.Add(time.Second), true, 10*time.Minute+time.Second, "playing")
	advancing.observe(at.Add(5*time.Second), true, 10*time.Minute+time.Second, "playing")
	if advancing.snapshot(at.Add(5 * time.Second)).StartupStalled {
		t.Fatal("a play that had advanced was marked as a startup stall")
	}
}
