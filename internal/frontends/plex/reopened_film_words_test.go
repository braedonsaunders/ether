package plex

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A film left without a stop and opened again keeps its play, whose position is
// still where the viewer left. The words of the new session begin where that
// session does, and follow the viewer once the new player has reported.
func TestWordsOfAReopenedFilmBeginWithIt(t *testing.T) {
	f, _ := newSubtitleFixture(t)
	words := &assStreamer{fakeTranscoder: f.trans, release: closedChan()}
	f.srv.setTranscoder(words)
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mpegts"}
	f.playback.info = core.MediaInfo{Container: "mkv", Duration: 14 * time.Minute, BitrateKbps: 4000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 800, Default: true},
		{Index: 1, Type: "audio", Codec: "aac", Language: "en", Channels: 2, Default: true},
		{Index: 2, Type: "subtitle", Codec: "subrip", Language: "en"},
	}}
	key := fightClub.Key.String()
	web := []string{"X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome", "X-Plex-Client-Identifier", "browser"}
	putSubtitle(t, f, key, subtitleChoice(subtitleTags(f.get(t, "/library/metadata/"+key, web...).Body.String()), "eng", false))
	from := func(session string) time.Duration {
		t.Helper()
		if rec := f.get(t, fmt.Sprintf("/video/:/transcode/universal/subtitles?path=/library/metadata/%s&session=%s&offset=0", key, session), web...); rec.Code != 200 {
			t.Fatalf("words of %s: %d %s", session, rec.Code, rec.Body.String())
		}
		return words.lastFrom()
	}
	open := func(session string) *core.PlaySession {
		t.Helper()
		if rec := f.get(t, fmt.Sprintf("/video/:/transcode/universal/start.m3u8?path=/library/metadata/%s&protocol=hls&directPlay=0&directStream=1&offset=0&session=%s", key, session), web...); rec.Code != 200 {
			t.Fatalf("start %s: %d %s", session, rec.Code, rec.Body.String())
		}
		entry, ok := f.srv.transcodes.get(session)
		if !ok {
			t.Fatal("no session", session)
		}
		return f.playback.sessions[entry.playID]
	}
	position := func(ps *core.PlaySession, at time.Duration, reported time.Time) {
		ms := at.Milliseconds()
		ps.ViewOffset, ps.ViewOffsetAt = &ms, reported
	}

	position(open("left"), 5*time.Minute, fixedNow.Add(-time.Minute))
	ps := open("again")
	if got := from("again"); got != 0 {
		t.Fatalf("the words begin at %v of the film", got)
	}
	position(ps, 7*time.Minute, fixedNow.Add(time.Second))
	if got, want := from("again"), 7*time.Minute-softSubtitleLead; got != want {
		t.Fatalf("a track picked while it plays begins at %v, want %v", got, want)
	}
}
