package plex

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A stream id this server does not know lists the title once: apps send stale
// ids often, and those must not cost a probe each.
func TestUnknownStreamIDListsATitleOnce(t *testing.T) {
	info := core.MediaInfo{Container: "mkv", BitrateKbps: 8000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, Default: true},
		{Index: 1, Type: "audio", Codec: "eac3", Language: "en", Channels: 6, Default: true},
		{Index: 2, Type: "subtitle", Codec: "subrip", Language: "en"},
	}}
	start := func(t *testing.T) (*fixture, *plezyColdPlayback) {
		f, _, _ := newIssue459Fixture(t, info, "en")
		cold := &plezyColdPlayback{fakePlayback: f.playback, probed: info}
		f.srv.setPlayback(cold)
		f.playback.info = estimateInfo
		return f, cold
	}
	hdr := []string{"X-Plex-Product", "Plex Web", "X-Plex-Client-Identifier", "web-choice", "X-Plex-Session-Identifier", "web-choice-play"}
	key := fightClub.Key.String()
	const stale = "999999999"

	t.Run("unknown title", func(t *testing.T) {
		f, cold := start(t)
		for _, path := range []string{"decision", "start.m3u8"} {
			f.get(t, "/video/:/transcode/universal/"+path+"?path=/library/metadata/"+key+"&session=web&mediaIndex=0&partIndex=0&protocol=hls&subtitleStreamID="+stale, hdr...)
		}
		if got := cold.calls.Load(); got != 1 {
			t.Fatalf("%d probes over decision and start, want 1", got)
		}
	})
	t.Run("listed title", func(t *testing.T) {
		f, cold := start(t)
		cold.ready.Store(true)
		if got := f.get(t, "/library/metadata/"+key, hdr...); got.Code != http.StatusOK {
			t.Fatal(got.Code, got.Body.String())
		}
		cold.ready.Store(false)
		before := cold.calls.Load()
		req := httptest.NewRequest(http.MethodPut, "/library/parts/"+key+"?subtitleStreamID="+stale, nil)
		req.Header.Set("X-Plex-Token", ownerToken)
		for i := 0; i < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		w := httptest.NewRecorder()
		f.srv.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatal(w.Code, w.Body.String())
		}
		if got := cold.calls.Load() - before; got != 0 {
			t.Fatalf("a stale id cost %d probes", got)
		}
	})
}
