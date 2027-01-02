package personalize

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// genreCatalog counts how often the popular titles of the genres are asked for.
type genreCatalog struct {
	*fakeCatalog
	asked []string // with which rating
}

func (c *genreCatalog) PopularGenreCandidates(ctx context.Context, genres []string, rating string, limit int, accept func(core.Title) bool) (map[string][]core.Title, bool, error) {
	c.asked = append(c.asked, rating)
	out := map[string][]core.Title{}
	for _, genre := range genres {
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Genres: []string{genre}, MaxContentRating: rating}, Sort: core.SortPopularity, Desc: true, Limit: limit})
		if err != nil {
			return nil, true, err
		}
		out[genre] = slices.DeleteFunc(page.Items, func(t core.Title) bool { return !accept(t) })
	}
	return out, true, nil
}

// Each save of somebody's suggestions asked for the popular titles of every genre again: the
// question that reads the most. All viewers with the same limits share one answer.
func TestTheGenresAreReadOnceForAll(t *testing.T) {
	cat := &genreCatalog{}
	rules := map[int64]int64{}
	h := newHarness(t, func(o *Options) {
		cat.fakeCatalog = o.Catalog.(*fakeCatalog)
		o.Catalog = cat
		o.CatalogRulesRevision = func(u *core.User) int64 { return rules[u.ID] }
	})
	rows := func(user core.User) (got [][]core.RatingKey) {
		t.Helper()
		m, err := h.e.buildModel(t.Context(), user, user.ID == genericID)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range m.rows {
			if row.kind == KindShowcase {
				var keys []core.RatingKey
				for _, item := range row.items {
					keys = append(keys, item.t.Key)
				}
				got = append(got, keys)
			}
		}
		if len(got) == 0 {
			t.Fatal("no row of a genre")
		}
		return got
	}
	first := rows(core.User{ID: genericID})
	for range 10 {
		if again := rows(core.User{ID: 1}); !reflect.DeepEqual(again, first) {
			t.Fatalf("rows %v, want %v", again, first)
		}
	}
	child := core.User{ID: 2, MaxContentRating: "PG-13"}
	rows(child)
	rows(core.User{ID: 3, MaxContentRating: "PG-13"})
	if want := []string{"", "PG-13"}; !slices.Equal(cat.asked, want) {
		t.Errorf("asked %q, want %q", cat.asked, want)
	}
	// Whoever differs in anything that takes titles away has an answer of their own.
	rows(core.User{ID: 4, MaxContentRating: "PG-13", AllowedLibraries: []core.LibraryID{core.LibraryMovies}})
	rules[5] = 7
	rows(core.User{ID: 5, MaxContentRating: "PG-13"})
	if len(cat.asked) != 4 {
		t.Errorf("asked %q for four kinds of limits", cat.asked)
	}
	h.clock.Set(testNow.Add(showcaseKept + time.Second))
	if rows(child); len(cat.asked) != 5 {
		t.Errorf("asked %q after the time of an answer", cat.asked)
	}
}

// Whoever stands behind a question can leave, and one with other limits doesn't stand there.
func TestNobodyIsHeldBehindAQuestionForTheGenres(t *testing.T) {
	var s showcaseWindows
	asked, answer := make(chan struct{}), make(chan struct{})
	films := map[string][]core.Title{"Drama": {{Title: "Film"}}}
	first := make(chan error)
	go func() {
		_, _, err := s.read(t.Context(), "", testNow, func() (map[string][]core.Title, bool, error) {
			close(asked)
			<-answer
			return films, true, nil
		})
		first <- err
	}()
	<-asked
	ended, end := context.WithCancel(t.Context())
	end()
	never := func() (map[string][]core.Title, bool, error) {
		t.Error("asked beside the same question")
		return nil, true, nil
	}
	if _, _, err := s.read(ended, "", testNow, never); err == nil {
		t.Error("a build that has ended waited to the end")
	}
	if _, _, err := s.read(t.Context(), "PG", testNow, func() (map[string][]core.Title, bool, error) { return films, true, nil }); err != nil {
		t.Error(err)
	}
	close(answer)
	if err := <-first; err != nil {
		t.Error(err)
	}
	if got, _, err := s.read(t.Context(), "", testNow, never); err != nil || len(got) != 1 {
		t.Errorf("%v, %v", got, err)
	}
}
