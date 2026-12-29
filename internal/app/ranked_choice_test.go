package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type rankedEpisodeCopies struct{ episodeCopies }

func (m rankedEpisodeCopies) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	rows, err := m.episodeCopies.Search(ctx, q)
	for i, height := range []int{1080, 2160} {
		r := &rows[i]
		r.Name = strings.Replace(r.Name, fmt.Sprintf("%dp", r.Info.Height), fmt.Sprintf("%dp", height), 1)
		r.Info.Height = height
	}
	return rows, err
}

type rankedEpisodeProbe struct{ *operabilityTranscoder }

func (p rankedEpisodeProbe) Probe(ctx context.Context, input string) (*core.MediaInfo, error) {
	info, err := p.operabilityTranscoder.Probe(ctx, input)
	info.Streams[0].Width, info.Streams[0].Height = 3840, 2160
	return info, err
}

func TestSiloReplaceRememberedShowChoice(t *testing.T) {
	m := rankedEpisodeCopies{episodeCopies{startMedia{newLocalClientsRemoteMedia()}}}
	w := startWorldWithMedia(t, Options{FixtureMedia: m, FixtureTranscoder: rankedEpisodeProbe{&operabilityTranscoder{max: 64}}})
	w.title(core.ShowKey(9201), "Show Drama", "Drama")
	first := w.listedEpisode(1)
	title, err := w.catalog.Get(t.Context(), first)
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := m.Search(t.Context(), core.SearchRequest{Title: "Show Drama", IDs: core.IDs{TMDB: 9201}, Season: 1, Episode: 1})
	if err := w.resolver.RecordViewerChoice(t.Context(), w.viewer.ID, title, rows[0].ID, rows[0], nil); err != nil {
		t.Fatal(err)
	}
	check := func(height int) {
		t.Helper()
		choice, ok := w.resolver.ViewerChoiceFor(w.viewer.ID, core.ShowKey(9201))
		if !ok || choice.Profile.Height != height {
			t.Fatalf("saved show choice %+v, want %dp", choice, height)
		}
	}
	check(1080)
	key := w.listedEpisode(2)
	w.siloPage(key)
	code, body := w.call("GET", "/silo/api/v2/watch/"+ids.RatingKeyGUID(key), "", w.siloHeaders())
	var list struct {
		Versions []struct {
			FileID string `json:"file_id"`
		}
	}
	if code != 200 || json.Unmarshal([]byte(body), &list) != nil || len(list.Versions) != 2 {
		t.Fatalf("want remembered 1080p and ranked 2160p, got %d rows, status %d", len(list.Versions), code)
	}
	w.silo[key] = list.Versions[1].FileID
	got := w.watchSiloEpisode(key, nil, true)
	if !strings.HasSuffix(got, "-two") {
		t.Fatalf("picked %q, want 2160p", got)
	}
	check(2160)
}
