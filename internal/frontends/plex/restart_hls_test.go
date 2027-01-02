package plex

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

type restartableHLS struct{ *fakeHLS }

func (restartableHLS) HLSMediaGeneration() string { return "generation" }

// A converted film starts while an index that is built holds the database's only writer. What
// lets it go on after a restart of the server is stored behind the start.
func TestConvertedFilmStartsWithoutWaitingForItsRestartRecord(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir()) // others read beside the writer
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	playback := newFakePlayback(core.MediaInfo{})
	source := &playedSource{id: "release", size: 1}
	playback.sessions["play"] = &core.PlaySession{ID: "play", Key: core.MovieKey(1), Source: source}
	s := newTestServer(testServerDeps{Playback: playback, DB: db})
	defer s.Close()
	writer, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(t.Context(), `CREATE TABLE built(x)`); err != nil {
		t.Fatal(err)
	}
	save := func(id string) {
		s.saveRestartHLS(&transcodeEntry{id: id, playID: "play", clientID: "tv", userID: 1, key: core.MovieKey(1)}, restartableHLS{&fakeHLS{id: id}}, frontend.HLSRequest{ReleaseID: "release"})
	}
	save("stopped")
	save("playing")
	s.deleteRestartHLS("stopped")
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if idle := s.restartHLS.writes.Idle(); idle != nil {
		<-idle
	}
	var ids string
	if err := db.QueryRowContext(t.Context(), `SELECT group_concat(id) FROM plex_restart_hls`).Scan(&ids); err != nil || ids != "playing" {
		t.Errorf("stored %q, %v, want the film that plays", ids, err)
	}
}

type generationTranscoder struct{ *fakeTranscoder }

func (t generationTranscoder) StartHLS(ctx context.Context, req core.HLSRequest) (core.HLSSession, error) {
	hs, err := t.fakeTranscoder.StartHLS(ctx, req)
	return restartableHLS{hs.(*fakeHLS)}, err
}

// reopenedPlayback opens the file a play has read once more.
type reopenedPlayback struct{ *fakePlayback }

func (p reopenedPlayback) PrepareExactVariant(ctx context.Context, u *core.User, k core.RatingKey, caps core.ClientCaps, _ string) (*core.PlaySession, error) {
	return p.Prepare(ctx, u, k, caps)
}

// A film that goes on after a restart of the server is encoded again, maybe by
// another encoder than before: the player still has the first one's init.
func TestFilmRestartedAfterARestartRepeatsItsHeaders(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	trans := newFakeTranscoder(core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", AudioCodec: "aac", Container: "mpegts"})
	playback := newFakePlayback(sampleInfo)
	f := newFixture(func(d *testServerDeps) {
		d.DB, d.Playback, d.Transcoder = db, reopenedPlayback{playback}, generationTranscoder{trans}
	})
	defer f.srv.Close()
	headers := []string{"X-Plex-Client-Identifier", "tv", "X-Plex-Token", ownerToken}
	// The play names the file it reads, which a restart has to find unchanged.
	id := fmt.Sprintf("ps-%d-tv-%d", ownerUser.ID, fightClub.Key)
	playback.sessions[id] = &core.PlaySession{ID: id, UserID: ownerUser.ID, ClientID: "tv", Key: fightClub.Key, Info: sampleInfo, StartedAt: fixedNow,
		Source: &playedSource{id: "release", size: 1}, Resolution: &core.Resolution{Release: core.Release{ID: "release"}}}
	start := "/video/:/transcode/universal/start.m3u8?session=again&directPlay=0&directStream=1&path=/library/metadata/" + fightClub.Key.String()
	rec := f.get(t, start, headers...)
	if rec.Code != http.StatusOK {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	master := rec.Body.String()
	if idle := f.srv.restartHLS.writes.Idle(); idle != nil {
		<-idle
	}
	// The server starts again: it has no play, only what it stored of this one.
	f.srv.transcodes.remove("again")
	trans.Stop("again")
	f.srv.restartHLS.started = fixedNow.Add(time.Second)
	// The player asks for its next piece with what its playlist gave it.
	_, query, ok := strings.Cut(strings.TrimSpace(master), "index.m3u8?")
	if !ok {
		t.Fatalf("playlist: %s", master)
	}
	f.get(t, "/video/:/transcode/universal/session/again/base/g-generation-00003.ts?"+query, "X-Plex-Client-Identifier", "tv", "X-Plex-Token", "")
	f.srv.restartHLS.wg.Wait()
	again, ok := trans.sessions["again"]
	if !ok {
		t.Fatal("the film was not started again")
	}
	if !again.req.InitElsewhere {
		t.Error("the new encoder's pieces don't carry their own parameter sets")
	}
}
