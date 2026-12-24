package collections_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

// Through the real edit and build: no list between the two, then the new one of
// the same origin, in the order and up to the limit the collection shows.
func TestStoredListAfterAnEdit(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	e := newEnv(t, withOpts(collections.WithNow(func() time.Time { return now })))
	hand := func(keys ...core.RatingKey) []core.CollectionSource {
		src := core.CollectionSource{Kind: "titles"}
		for _, k := range keys {
			src.Keys = append(src.Keys, k.String())
		}
		return []core.CollectionSource{src}
	}
	a, b, c := core.MovieKey(101), core.MovieKey(102), core.MovieKey(103)
	sp := spec("Picked", "movie", hand(a, b, c))
	sp.Sort, sp.SortDesc, sp.Limit = "source", false, 2
	made, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	id := int64(mustInt(t, made.ID))
	if _, err := e.svc.Rebuild(e.ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	first, err := e.svc.ReadStoredList(e.ctx, id)
	if err != nil || first.Built == 0 || !first.ByHand || !slices.Equal(first.Titles, []core.RatingKey{a, b}) {
		t.Fatalf("%+v, %v", first, err)
	}
	if _, err := e.svc.EditMembers(e.ctx, made.ID, nil, []core.RatingKey{a}, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := e.svc.ReadStoredList(e.ctx, id); !errors.Is(err, collections.ErrListNotBuilt) {
		t.Fatalf("between the edit and the build: %+v, %v", got, err)
	}
	now = now.Add(time.Second) // what a build's time tells apart
	if _, err := e.svc.Rebuild(e.ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.ReadStoredList(e.ctx, id)
	if err != nil || got.Origin != first.Origin || got.Built <= first.Built || !slices.Equal(got.Titles, []core.RatingKey{b, c}) {
		t.Fatalf("after the build: %+v, %v", got, err)
	}
}

// A list that cannot be read after an edit has its old titles still, and nobody is told
// of them until a build stores those of the new collection.
func TestStoredListAfterARefusedBuild(t *testing.T) {
	var down atomic.Bool
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down.Load():
			http.Error(w, "down", http.StatusInternalServerError)
		case r.URL.Query().Get("offset") == "0":
			fmt.Fprint(w, `[{"id":101,"mediatype":"movie","title":"One"},{"id":102,"mediatype":"movie","title":"Two"}]`)
		case r.URL.Query().Has("offset"):
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(site.Close)
	now := time.Now().Truncate(time.Second)
	e := newEnv(t, withOpts(collections.WithExternalBases(collections.ExternalBases{MDBList: site.URL}), collections.WithNow(func() time.Time { return now })))
	sp := spec("Listed", "movie", []core.CollectionSource{{Kind: "mdblist", URL: "https://mdblist.com/lists/somebody/one"}})
	sp.Sort = "source"
	made, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Rebuild(e.ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	id := int64(mustInt(t, made.ID))
	first, err := e.svc.ReadStoredList(e.ctx, id)
	if err != nil || len(first.Titles) != 2 || first.ByHand {
		t.Fatalf("%+v, %v", first, err)
	}
	down.Store(true)
	now = now.Add(24 * time.Hour)
	sp.Sources[0].URL = "https://mdblist.com/lists/somebody/other"
	if _, err := e.svc.UpdateSpec(e.ctx, made.ID, sp); err != nil {
		t.Fatal(err)
	}
	_, _ = e.svc.Rebuild(e.ctx, made.ID) // refused, however it says so
	if got, err := e.svc.ReadStoredList(e.ctx, id); !errors.Is(err, collections.ErrListNotBuilt) {
		t.Fatalf("while the list is down: %+v, %v", got, err)
	}
	down.Store(false)
	now = now.Add(24 * time.Hour)
	if _, err := e.svc.Rebuild(e.ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := e.svc.ReadStoredList(e.ctx, id); err != nil || len(got.Titles) != 2 || got.Built <= first.Built || got.Origin == first.Origin {
		t.Fatalf("once it is back: %+v, %v", got, err)
	}
}
