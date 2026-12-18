package catalog

import (
	"maps"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestResolveSearchIdentitiesPrefersExplicitTMDB(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	first := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "First", IDs: core.IDs{TMDB: 1, IMDB: "tt0000001"}}
	other := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Other", IDs: core.IDs{TMDB: 2, IMDB: "tt0000002"}}
	if err := c.upsertMany(ctx, []core.Title{first, other}, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	byTMDB, byIMDb, conflicting := core.PluginKey(1), core.PluginKey(2), core.PluginKey(3)
	got, err := c.ResolveSearchIdentities(ctx, []core.Title{
		first, other,
		{Key: byTMDB, Type: core.TypeMovie, IDs: core.IDs{TMDB: 1, IMDB: other.IDs.IMDB}},
		{Key: byIMDb, Type: core.TypeMovie, IDs: core.IDs{IMDB: other.IDs.IMDB}},
		{Key: conflicting, Type: core.TypeMovie, IDs: core.IDs{TMDB: 999, IMDB: other.IDs.IMDB}},
	})
	want := map[core.RatingKey]core.RatingKey{byTMDB: first.Key, byIMDb: other.Key}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("identities = %v, error = %v, want %v", got, err, want)
	}
}
