package livetv

import (
	"maps"
	"testing"
	"time"
)

// An encoder start may wait for the graphics card. A failed tune of the same
// channel must not hold up every other channel meanwhile.
func TestFailedTuneDoesNotWaitForAnEncoderStart(t *testing.T) {
	b, err := newBroadcast(t.Context(), &broadcastFakeRunner{}, broadcastFakePlanner{}, smallBroadcastFormat())
	if err != nil {
		t.Fatal(err)
	}
	key := broadcastKey{channelID: "c"}
	r := &broadcastRegistry{outputs: map[broadcastKey]*broadcast{key: b}}
	b.startMu.Lock()
	r.discardCold(b)
	if r.running(key) != b {
		t.Error("the channel was ended while someone was attaching")
	}
	b.startMu.Unlock()
	r.discardCold(b)
	if r.running(key) != nil {
		t.Error("an unused channel was kept")
	}
}

// Removing a source ends its own channels. The others go on: the server's own
// ones and those of another source.
func TestRemovingASourceLeavesTheOtherChannelsRunning(t *testing.T) {
	s := testService(t, Options{})
	playlist := "#EXTM3U\n#EXTINF:-1 tvg-id=\"news\",News\nhttp://127.0.0.1:1/news.ts\n"
	if _, err := s.ImportSource(t.Context(), Source{ID: "gone", Name: "Gone", Playlist: playlist}); err != nil {
		t.Fatal(err)
	}
	// Without any channel Live TV would go off as a whole.
	if _, err := s.SaveChannel(t.Context(), filmChannel("own", 2, time.Hour)); err != nil {
		t.Fatal(err)
	}
	outputs := map[broadcastKey]*broadcast{}
	for channel, source := range map[string]string{"theirs": "gone", "other": "stays", "own": ""} {
		b, err := newBroadcast(t.Context(), &broadcastFakeRunner{}, broadcastFakePlanner{}, smallBroadcastFormat())
		if err != nil {
			t.Fatal(err)
		}
		b.sourceID, b.viewers = source, 1 // an unwatched one may end at any time
		outputs[broadcastKey{channelID: channel}] = b
	}
	s.broadcasts.mu.Lock()
	s.broadcasts.outputs = maps.Clone(outputs)
	s.broadcasts.mu.Unlock()
	if err := s.DeleteSource(t.Context(), "gone"); err != nil {
		t.Fatal(err)
	}
	for channel, runs := range map[string]bool{"theirs": false, "other": true, "own": true} {
		b := outputs[broadcastKey{channelID: channel}]
		if got := b.ctx.Err() == nil; got != runs {
			t.Errorf("channel %q runs: %v, want %v", channel, got, runs)
		}
	}
}
