package collections_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func savedKeys(t *testing.T, ctx context.Context, svc interface {
	SavedBuild(context.Context, string) ([]core.Title, time.Time, error)
}, id string) []core.RatingKey {
	t.Helper()
	items, _, err := svc.SavedBuild(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]core.RatingKey, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}
	slices.Sort(keys)
	return keys
}

// Removing a title from a smart collection lists it as removed, which every
// rebuild honours; adding it back restores it.
func TestEditMembersRemovesFromSmartCollection(t *testing.T) {
	ctx := context.Background()
	svc, _ := setup(t)
	created, err := svc.CreateSpec(ctx, core.CollectionSpec{
		Name: "Sci-fi", MediaType: "movie", Sources: []core.CollectionSource{{Kind: "catalog"}}, Match: "all",
		Rules: []core.CollectionRule{{Field: "genre", Op: "in", Value: json.RawMessage(`["Science Fiction"]`)}},
		Sort:  "popularity", SortDesc: true, Refresh: "daily", BrowseInApps: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	one, two, three := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	if got := savedKeys(t, ctx, svc, created.ID); !slices.Equal(got, []core.RatingKey{one, two, three}) {
		t.Fatalf("initial members %v", got)
	}
	edit, err := svc.EditMembers(ctx, created.ID, nil, []core.RatingKey{two})
	if err != nil {
		t.Fatal(err)
	}
	if edit.Removed != 1 || !slices.Equal(edit.Collection.ExcludeKeys, []string{two.String()}) {
		t.Fatalf("removal %+v excluded keys %v", edit, edit.Collection.ExcludeKeys)
	}
	if got := savedKeys(t, ctx, svc, created.ID); !slices.Equal(got, []core.RatingKey{one, three}) {
		t.Fatalf("members after removal %v", got)
	}
	if _, err := svc.Rebuild(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	if got := savedKeys(t, ctx, svc, created.ID); !slices.Equal(got, []core.RatingKey{one, three}) {
		t.Fatalf("a rebuild brought back a removed title: %v", got)
	}
	// A show does not fit a movie collection and is ignored.
	edit, err = svc.EditMembers(ctx, created.ID, []core.RatingKey{two, core.ShowKey(50)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if edit.Added != 1 || edit.Skipped != 1 {
		t.Fatalf("restore counts %+v", edit)
	}
	restored := edit.Collection
	if len(restored.ExcludeKeys) != 0 {
		t.Fatalf("restore kept %v", restored.ExcludeKeys)
	}
	var picked []string
	for _, src := range restored.Sources {
		if src.Kind == "titles" {
			picked = append(picked, src.Keys...)
		}
	}
	if !slices.Equal(picked, []string{two.String()}) {
		t.Fatalf("hand-picked titles %v", picked)
	}
	if got := savedKeys(t, ctx, svc, created.ID); !slices.Equal(got, []core.RatingKey{one, two, three}) {
		t.Fatalf("members after restore %v", got)
	}
}

// A hand-picked collection drops a removed title from its list; the last
// one stays listed and is excluded instead.
func TestEditMembersHandPickedCollection(t *testing.T) {
	ctx := context.Background()
	svc, _ := setup(t)
	one, two := core.MovieKey(1), core.MovieKey(4)
	created, err := svc.CreateSpec(ctx, core.CollectionSpec{
		Name: "Picks", MediaType: "movie", Match: "all", Sort: "source", Refresh: "daily", BrowseInApps: true,
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{one.String(), two.String()}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	edit, err := svc.EditMembers(ctx, created.ID, nil, []core.RatingKey{one})
	if err != nil {
		t.Fatal(err)
	}
	edited := edit.Collection
	if len(edited.ExcludeKeys) != 0 || len(edited.Sources) != 1 || !slices.Equal(edited.Sources[0].Keys, []string{two.String()}) {
		t.Fatalf("after removal: sources %+v excluded %v", edited.Sources, edited.ExcludeKeys)
	}
	if got := savedKeys(t, ctx, svc, created.ID); !slices.Equal(got, []core.RatingKey{two}) {
		t.Fatalf("members %v", got)
	}
	edit, err = svc.EditMembers(ctx, created.ID, nil, []core.RatingKey{two})
	if err != nil {
		t.Fatal(err)
	}
	edited = edit.Collection
	if !slices.Equal(edited.ExcludeKeys, []string{two.String()}) || !slices.Equal(edited.Sources[0].Keys, []string{two.String()}) {
		t.Fatalf("last title: sources %+v excluded %v", edited.Sources, edited.ExcludeKeys)
	}
	if got := savedKeys(t, ctx, svc, created.ID); len(got) != 0 {
		t.Fatalf("members %v", got)
	}
}
