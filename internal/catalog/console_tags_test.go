package catalog

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestOwnerTagsAndMetadataFlags(t *testing.T) {
	c := largeCatalogue(t, 3)
	ctx := context.Background()
	key := core.MovieKey(2)
	query := core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, Tags: []string{"Friday"}}, Limit: 10}
	page, err := c.Browse(ctx, query)
	if err != nil || page.Total != 0 {
		t.Fatalf("empty tags: %+v %v", page, err)
	}
	if err := c.SetTitleTags(ctx, key, []string{" Friday ", "friday", "Favourites"}); err != nil {
		t.Fatal(err)
	}
	page, err = c.Browse(ctx, query)
	if err != nil || page.Total != 1 || page.Items[0].Key != key {
		t.Fatalf("tag generation invalidation: %+v %v", page, err)
	}
	tags, err := c.TitleTags(ctx, key)
	if err != nil || len(tags) != 2 {
		t.Fatalf("tags %v %v", tags, err)
	}
	if err := c.SetTitleTags(ctx, core.MovieKey(999), []string{"tag"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown title: %v", err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_keywords(key,keyword) VALUES(?,'anime')`, int64(key)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_genres(key,genre) VALUES(?,'Kids')`, int64(key)); err != nil {
		t.Fatal(err)
	}
	// Kids must combine with the selected genre, rather than widening its OR list.
	for _, tt := range []struct {
		filter core.Filter
		total  int
	}{
		{core.Filter{Anime: true}, 1}, {core.Filter{Kids: true}, 1},
		{core.Filter{Kids: true, Genres: []string{"Thriller"}}, 0},
	} {
		tt.filter.Type = core.TypeMovie
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: tt.filter, Limit: 10})
		if err != nil || page.Total != tt.total {
			t.Fatalf("flag %+v: %+v %v", tt.filter, page, err)
		}
	}
}

func browseTotal(t *testing.T, c *Catalog, f core.Filter) []core.RatingKey {
	t.Helper()
	f.Type = core.TypeMovie
	page, err := c.Browse(context.Background(), core.BrowseQuery{Filter: f, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]core.RatingKey, 0, len(page.Items))
	for _, item := range page.Items {
		keys = append(keys, item.Key)
	}
	slices.Sort(keys)
	return keys
}

// Viewer tag lists and library tag rules reach the browse SQL: any listed
// tag allows a title, any excluded tag hides it.
func TestOwnerTagFiltersInBrowseSQL(t *testing.T) {
	c := largeCatalogue(t, 3)
	ctx := context.Background()
	one, two, three := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	if err := c.SetTitleTags(ctx, one, []string{"kids"}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetTitleTags(ctx, two, []string{"Kids", "scary"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		filter core.Filter
		want   []core.RatingKey
	}{
		{"allow kids", core.Filter{RequireAnyTags: []string{"kids"}}, []core.RatingKey{one, two}},
		{"allow any of", core.Filter{RequireAnyTags: []string{"scary", "missing"}}, []core.RatingKey{two}},
		{"exclude scary", core.Filter{ExcludeTags: []string{"scary"}}, []core.RatingKey{one, three}},
		{"allow and exclude", core.Filter{RequireAnyTags: []string{"kids"}, ExcludeTags: []string{"scary"}}, []core.RatingKey{one}},
		{"any tag", core.Filter{AnyOwnerTag: true}, []core.RatingKey{one, two}},
		{"unknown tag allows nothing", core.Filter{RequireAnyTags: []string{"nobody"}}, []core.RatingKey{}},
	} {
		if got := browseTotal(t, c, tc.filter); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
	// A plex.tv share label (IncludeCollectionNames) is also met by an
	// owner tag of that name, and is strict once it is a tag.
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET collection_name='Saga' WHERE key=?`, int64(three)); err != nil {
		t.Fatal(err)
	}
	c.writeGen.Add(1)
	got := browseTotal(t, c, core.Filter{IncludeCollectionNames: []string{"Saga", "kids"}, IncludeLabelTags: []string{"kids"}})
	if want := []core.RatingKey{one, two, three}; !slices.Equal(got, want) {
		t.Fatalf("label tags: got %v want %v", got, want)
	}
	got = browseTotal(t, c, core.Filter{IncludeCollectionNames: []string{"kids"}, IncludeLabelTags: []string{"kids"}})
	if want := []core.RatingKey{one, two}; !slices.Equal(got, want) {
		t.Fatalf("strict label tags: got %v want %v", got, want)
	}
}

func TestOwnerTagIndexAndBulkTags(t *testing.T) {
	c := largeCatalogue(t, 3)
	ctx := context.Background()
	one, two := core.MovieKey(1), core.MovieKey(2)
	if tags, ok := c.OwnerTagsOf(one, 0); !ok || len(tags) != 0 {
		t.Fatalf("empty index: %v %v", tags, ok)
	}
	res, err := c.BulkTags(ctx, []core.RatingKey{one, two, core.MovieKey(999)}, []string{" Kids "}, nil)
	if err != nil || res.Changed != 2 || !slices.Equal(res.Skipped, []core.RatingKey{core.MovieKey(999)}) {
		t.Fatalf("bulk add: %+v %v", res, err)
	}
	if tags, ok := c.OwnerTagsOf(one, 0); !ok || !slices.Equal(tags, []string{"kids"}) {
		t.Fatalf("index after bulk add: %v %v", tags, ok)
	}
	// An episode reads its show's tags.
	if tags, ok := c.OwnerTagsOf(core.EpisodeKey(7, 1, 1), one); !ok || !slices.Equal(tags, []string{"kids"}) {
		t.Fatalf("show tags for an episode: %v %v", tags, ok)
	}
	if !c.OwnerTagInUse("KIDS") || c.OwnerTagInUse("scary") {
		t.Fatal("OwnerTagInUse")
	}
	counts, err := c.OwnerTagCounts(ctx)
	if err != nil || len(counts) != 1 || counts[0] != (OwnerTagCount{Tag: "kids", Count: 2}) {
		t.Fatalf("counts %+v %v", counts, err)
	}
	res, err = c.BulkTags(ctx, []core.RatingKey{one}, nil, []string{"kids"})
	if err != nil || res.Changed != 1 {
		t.Fatalf("bulk remove: %+v %v", res, err)
	}
	if tags, _ := c.OwnerTagsOf(one, 0); len(tags) != 0 {
		t.Fatalf("index after remove: %v", tags)
	}
	// A title that would pass 16 tags keeps its tags and is skipped.
	many := make([]string, 16)
	for i := range many {
		many[i] = "t" + string(rune('a'+i))
	}
	if err := c.SetTitleTags(ctx, two, many); err != nil {
		t.Fatal(err)
	}
	res, err = c.BulkTags(ctx, []core.RatingKey{two}, []string{"extra"}, nil)
	if err != nil || res.Changed != 0 || !slices.Equal(res.Skipped, []core.RatingKey{two}) {
		t.Fatalf("over the limit: %+v %v", res, err)
	}
	// A reload from the database agrees with the local writes.
	if err := c.reloadOwnerTags(ctx); err != nil {
		t.Fatal(err)
	}
	if tags, _ := c.OwnerTagsOf(two, 0); len(tags) != 16 {
		t.Fatalf("reloaded tags: %v", tags)
	}
	if _, err := c.BulkTags(ctx, []core.RatingKey{one}, nil, nil); err == nil {
		t.Fatal("accepted a bulk edit without tags")
	}
}
