package plex

import (
	"testing"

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
