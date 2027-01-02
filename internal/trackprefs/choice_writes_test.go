package trackprefs_test

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// Whoever changes the language of a film goes on watching at once, also while an index that
// is built holds the database's only writer. The choice counts from then on, the one given
// last, and it is stored in the end.
func TestATrackChoiceDoesNotWaitForTheWriter(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir()) // others read beside the writer
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	marks := state.New(db, state.Options{PendingSQLite: true})
	defer marks.Close(context.Background())
	s := trackprefs.New(db)
	s.KeepWaiting(marks)
	film, other := core.MovieKey(1), core.MovieKey(2)
	french, german := &core.StreamInfo{Type: "audio", Language: "fra"}, &core.StreamInfo{Type: "audio", Language: "deu"}
	remember := func(film core.RatingKey, kind string, track *core.StreamInfo) {
		t.Helper()
		if err := s.Remember(ctx, 1, film, kind, track); err != nil {
			t.Fatal(err)
		}
	}
	remember(film, "audio", german)
	remember(other, "subtitle", nil)
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `CREATE TABLE built(x)`); err != nil {
		t.Fatal(err)
	}
	remember(film, "audio", french)
	remember(film, "audio", german)
	remember(film, "audio", french)
	remember(film, "subtitle", nil)
	if err := s.ForgetChoice(ctx, 1, other, "subtitle"); err != nil {
		t.Fatal(err)
	}
	chosen := func(what string) {
		t.Helper()
		saved, err := s.Memory(ctx, 1)
		if err != nil || len(saved) != 2 || saved[0].Kind != "audio" || saved[0].Choice.Language != "fr" || !saved[1].Choice.Off || saved[1].ShowID != int64(film) {
			t.Errorf("%s: %+v, %v, want French and no subtitles for the first film", what, saved, err)
		}
		for key, want := range map[core.RatingKey]bool{film: true, other: false} {
			if off, err := s.SubtitleOff(ctx, 1, key); err != nil || off != want {
				t.Errorf("%s: subtitles of %d are off %t, %v, want %t", what, key, off, err, want)
			}
		}
	}
	chosen("while it waits")
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if idle := marks.WatchWritesIdle(); idle != nil {
		<-idle
	}
	chosen("stored")
}
