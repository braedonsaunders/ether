package app

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A hand pick goes with the viewer to resume a title. Once the title is
// finished or marked, it starts at Auto again; the show's preference stays.
func TestHandPickEndsWithTheViewing(t *testing.T) {
	m := rankedEpisodeCopies{episodeCopies{startMedia{newLocalClientsRemoteMedia()}}}
	w := startWorldWithMedia(t, Options{FixtureMedia: m, FixtureTranscoder: rankedEpisodeProbe{&operabilityTranscoder{max: 64}}})
	w.title(core.ShowKey(9201), "Show Drama", "Drama")
	rows, err := m.Search(t.Context(), core.SearchRequest{Title: "Show Drama", IDs: core.IDs{TMDB: 9201}, Season: 1, Episode: 1})
	if err != nil {
		t.Fatal(err)
	}
	const runtime = 40 * time.Minute
	for i, c := range []struct {
		name string
		do   func(ctx context.Context, key core.RatingKey) error
	}{
		{"marked watched", func(ctx context.Context, key core.RatingKey) error { return w.state.Scrobble(ctx, w.viewer.ID, key) }},
		{"marked unwatched", func(ctx context.Context, key core.RatingKey) error { return w.state.Unscrobble(ctx, w.viewer.ID, key) }},
		{"finished", func(ctx context.Context, key core.RatingKey) error {
			return w.state.Progress(ctx, w.viewer.ID, key, runtime*95/100, runtime, "playing")
		}},
	} {
		key := w.listedEpisode(i + 1)
		title, err := w.catalog.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.resolver.RecordViewerChoice(t.Context(), w.viewer.ID, title, rows[0].ID, rows[0], nil); err != nil {
			t.Fatal(err)
		}
		if err := w.state.Progress(t.Context(), w.viewer.ID, key, runtime/3, runtime, "stopped"); err != nil {
			t.Fatal(err)
		}
		if _, ok := w.resolver.ViewerChoiceFor(w.viewer.ID, key); !ok {
			t.Fatalf("%s: a half-watched title lost its pick", c.name)
		}
		if err := c.do(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(30 * time.Second); ; {
			if _, ok := w.resolver.ViewerChoiceFor(w.viewer.ID, key); !ok {
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("%s: the pick outlived the viewing", c.name)
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, ok := w.resolver.ViewerChoiceFor(w.viewer.ID, core.ShowKey(9201)); !ok {
			t.Errorf("%s: the show's preference went with it", c.name)
		}
	}
}
