package loudness

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// What earlier versions measured is still answered, per page with the album's gain and
// for the exact source, and nothing is opened for it.
func TestStoredMeasurementsAreAnswered(t *testing.T) {
	db := store.OpenTest(t)
	ctx := context.Background()
	album := core.PluginKey(900)
	tracks := []core.RatingKey{core.PluginKey(901), core.PluginKey(902)}
	svc := New(Options{DB: db, AlbumOf: func(context.Context, core.RatingKey) (core.RatingKey, []core.RatingKey, bool) {
		return album, tracks, true
	}})
	const size = 1000
	source := func(key core.RatingKey) string {
		return frontend.AudioSource{Size: size, ReleaseID: "kind:" + key.String()}.ID()
	}
	for _, k := range tracks {
		svc.ObserveSource(ctx, k, &frontend.KindMedia{Size: size, MIME: "audio/flac"})
		if _, err := db.ExecContext(ctx, `INSERT INTO loudness_sources(rating_key, source, lufs, peak_dbfs, start_ms, end_ms, fade_in_end_ms, fade_out_start_ms, duration_ms, measured_at)
			VALUES(?, ?, -12, -0.5, 1000, 12000, 3000, 9000, 13000, 1)`, int64(k), source(k)); err != nil {
			t.Fatal(err)
		}
	}
	members, err := svc.albumMeasurements(ctx, tracks[0])
	if err != nil || members.set == "" {
		t.Fatalf("album: %+v %v", members, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO loudness_albums(parent_key, lufs, peak_dbfs, tracks, measured_at, measurement_set) VALUES(?, -12, -0.5, 2, 1, ?)`, int64(album), members.set); err != nil {
		t.Fatal(err)
	}
	page := svc.PageLoudness(ctx, []frontend.LoudnessRef{{Key: tracks[0], Parent: album}, {Key: core.PluginKey(999)}})
	l, ok := page[tracks[0]]
	if !ok || len(page) != 1 || l.Source != core.LoudnessMeasured || l.LUFS != -12 || l.TrackGainDB != -6 {
		t.Fatalf("page: %+v", page)
	}
	if l.AlbumGainDB == nil || *l.AlbumGainDB != -6 || l.Trim == nil || l.Trim.StartMs != 1000 || l.Trim.FadeOutStartMs != 9000 {
		t.Fatalf("album gain and fades: %+v", l)
	}
	if _, ok := svc.ForSource(ctx, tracks[0], source(tracks[0])); !ok {
		t.Fatal("the exact source isn't answered")
	}
	if _, ok := svc.ForSource(ctx, tracks[0], "other-source"); ok {
		t.Fatal("another source is answered")
	}
}
