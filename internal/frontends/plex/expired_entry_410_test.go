package plex

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Issue #410: a Plex client that went silent (app backgrounded) kept its
// encoder and source sessions because now-playing expiry only dropped the
// display entry. Expiring a playing entry must end playback like a stopped
// timeline; a paused entry is left to its retention clocks.
func TestExpiredPlayingEntryEndsPlayback(t *testing.T) {
	for _, state := range []string{"playing", "paused"} {
		t.Run(state, func(t *testing.T) {
			f, m := issue94Fixture(t, true, "open")
			tr := f.srv.transcoder().(*issue94Transcoder)
			h := []string{"X-Plex-Client-Identifier", "phone", "X-Plex-Session-Identifier", "play-410", "Accept", "application/json"}
			for _, path := range []string{"decision?", "start.m3u8?"} {
				if r := f.get(t, "/video/:/transcode/universal/"+path+issue94Query("trans-410", 3000), h...); r.Code != 200 {
					t.Fatalf("%s %d", path, r.Code)
				}
			}
			if r := f.get(t, "/:/timeline?ratingKey=1000000000000550&state="+state+"&time=1000", h...); r.Code != 200 {
				t.Fatalf("timeline %d", r.Code)
			}
			entries := f.srv.sessions.list()
			if len(entries) != 1 {
				t.Fatalf("entries = %d, want 1", len(entries))
			}
			e := entries[0]
			f.srv.sessions.remove(e.id) // as the janitor's expire did
			f.srv.endExpiredEntry(e)
			_, encoderAlive := tr.Session("trans-410")
			_, sourceAlive := m.SessionFor(ownerUser.ID, "phone", fightClub.Key)
			if state == "paused" {
				if !encoderAlive || !sourceAlive {
					t.Fatal("paused entry expiry ended a retained session")
				}
				return
			}
			if encoderAlive {
				t.Fatal("expired playing entry left the encoder running")
			}
			if sourceAlive {
				t.Fatal("expired playing entry left the source session running")
			}
		})
	}
}

// TestSegmentFetchRetainsSilentTimeline also proves expiry after fetching stops.
func TestSegmentFetchRetainsSilentTimeline(t *testing.T) {
	f, _ := issue94Fixture(t, true, "open")
	h := []string{"X-Plex-Client-Identifier", "phone", "X-Plex-Session-Identifier", "play-456"}
	for _, path := range []string{"decision?", "start.m3u8?"} {
		if r := f.get(t, "/video/:/transcode/universal/"+path+issue94Query("trans-456", 3000), h...); r.Code != 200 {
			t.Fatalf("%s %d", path, r.Code)
		}
	}
	if r := f.get(t, "/:/timeline?ratingKey=1000000000000550&state=playing&time=1000", h...); r.Code != 200 {
		t.Fatal(r.Code)
	}
	encoder, ok := f.srv.plexHLSSession("trans-456")
	if !ok {
		t.Fatal("missing encoder")
	}
	fake := encoder.(*fakeHLS)
	for i := 1; i <= 6; i++ {
		now := fixedNow.Add(time.Duration(i) * time.Minute)
		fake.ServeSegment(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), i)
		fake.lastAccess = now
		if expired := f.srv.expirePlaybackActivities(now, 3*time.Minute); len(expired) != 0 {
			t.Fatal("active media fetch expired silent timeline")
		}
	}
	expired := f.srv.expirePlaybackActivities(fake.lastAccess.Add(3*time.Minute+time.Second), 3*time.Minute)
	if len(expired) != 1 {
		t.Fatalf("idle entries = %d", len(expired))
	}
}

// The broker owns a remote encoder that is stopping or not yet running without
// having a session to show for it. The janitor has no recover: reading that
// missing session's last access took the whole server down.
func TestExpiryToleratesOwnedEncoderWithoutSession(t *testing.T) {
	remote := &recordedPlexEncoder{sessions: map[string]core.HLSSession{}}
	f := newFixture(withTestEncoder(remote))
	defer f.srv.Close()
	h := []string{"X-Plex-Client-Identifier", "phone", "X-Plex-Session-Identifier", "play-remote"}
	for _, path := range []string{"decision?", "start.m3u8?"} {
		if r := f.get(t, "/video/:/transcode/universal/"+path+issue94Query("trans-remote", 3000), h...); r.Code != 200 {
			t.Fatalf("%s %d", path, r.Code)
		}
	}
	if r := f.get(t, "/:/timeline?ratingKey=1000000000000550&state=playing&time=1000", h...); r.Code != 200 {
		t.Fatalf("timeline %d", r.Code)
	}
	if _, ok := remote.sessions["trans-remote"]; !ok {
		t.Fatal("play did not start on the remote encoder")
	}
	remote.sessions["trans-remote"] = nil
	if hs, owned := f.srv.plexHLSSession("trans-remote"); !owned || hs != nil {
		t.Fatal("want an owned encoder without a session")
	}

	expired := f.srv.expirePlaybackActivities(fixedNow.Add(3*time.Minute+time.Second), 3*time.Minute)
	if len(expired) != 1 {
		t.Fatalf("expired entries = %d, want 1", len(expired))
	}
	f.srv.endExpiredEntry(expired[0])
	if remote.stops != 1 {
		t.Fatalf("remote encoder stops = %d, want 1", remote.stops)
	}
}

// A tab closed without a stop leaves its play to expire beside the one the same
// app opened after it. The expiry ends nothing of the new one.
func TestExpiredOldPlayKeepsTheNewOne(t *testing.T) {
	f, m := issue94Fixture(t, true, "open")
	tr := f.srv.transcoder().(*issue94Transcoder)
	h := []string{"X-Plex-Client-Identifier", "tabs", "X-Plex-Session-Identifier", "play-new", "Accept", "application/json"}
	for _, path := range []string{"decision?", "start.m3u8?"} {
		if r := f.get(t, "/video/:/transcode/universal/"+path+issue94Query("trans-new", 3000), h...); r.Code != 200 {
			t.Fatalf("%s %d", path, r.Code)
		}
	}
	if r := f.get(t, "/:/timeline?ratingKey=1000000000000550&state=playing&time=1000", h...); r.Code != 200 {
		t.Fatalf("timeline %d", r.Code)
	}
	entries := f.srv.sessions.list()
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	// The old play's entry, as the janitor hands it over.
	old := entries[0]
	old.client.SessionID, old.transcodeID = "play-old", "trans-old"
	old.id = trackID(ownerUser.ID, "tabs", "play-old")
	// It started here and goes on counting as a play, as a confirmed one does.
	f.srv.playbackOwners.Bind(ownerUser.ID, "tabs", fightClub.Key, "play-old", "source", true, fixedNow)
	f.srv.endExpiredEntry(old)
	if _, ok := tr.Session("trans-new"); !ok {
		t.Fatal("the new play's encoder ended with the old one")
	}
	if _, ok := m.SessionFor(ownerUser.ID, "tabs", fightClub.Key); !ok {
		t.Fatal("the new play's source ended with the old one")
	}
}
