package collections

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// The beginning of a collection is the beginning of its whole list: for each kind of
// collection, for viewers with and without limits, and however few of the first members
// are theirs. What can't be told without the rest is left to the whole list. The work does
// not follow the size of the collection.
func TestBeginningsOfCollections(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	owner, kid := &core.User{ID: 1, IsOwner: true}, &core.User{ID: 2, MaxContentRating: "G"}
	films := &core.User{ID: 3, AllowedLibraries: []core.LibraryID{core.LibraryMovies}}
	rl := func(field, op string, v any) core.CollectionRule {
		b, _ := json.Marshal(v)
		return core.CollectionRule{Field: field, Op: op, Value: b}
	}
	spec := func(name, media string, sources []core.CollectionSource, rules ...core.CollectionRule) core.CollectionSpec {
		return core.CollectionSpec{Name: name, MediaType: media, Sources: sources, Match: "all", Rules: rules, Sort: "popularity", SortDesc: true, Refresh: "daily", BrowseInApps: true}
	}
	facet := func(genre string) core.CollectionSpec {
		s := spec("Genre "+genre, "movie", []core.CollectionSource{{Kind: "catalog"}}, rl("genre", "is", genre))
		s.LocalOnly = true
		return s
	}
	local := func(name, media string, rules ...core.CollectionRule) core.CollectionSpec {
		s := spec(name, media, []core.CollectionSource{{Kind: "catalog"}}, rules...)
		s.LocalOnly = true
		return s
	}
	studio := func(name, media string) core.CollectionSpec {
		s := spec("Studio "+name, media, []core.CollectionSource{{Kind: "catalog"}}, rl("studio", "is", name))
		s.LocalOnly = true
		return s
	}
	limited := local("Forty", "movie", rl("year", "gte", 1960))
	limited.Limit = 40
	few := local("Seven", "movie", rl("year", "gte", 1960))
	few.Limit = 7
	personal := local("For you", "movie", rl("year", "gte", 1960))
	personal.Sort = "personal"
	turning := local("Turning", "movie", rl("year", "gte", 1960))
	turning.Rotate = &core.CollectionRotate{Size: 20, Every: "daily"}
	unseen := local("Unseen", "movie", rl("year", "gte", 1960), rl("watched", "is", false))
	byHand := func() core.CollectionSpec {
		var keys []string
		for i := range 90 {
			if i%5 != 0 {
				keys = append(keys, core.MovieKey(int64(91-i)).String())
			}
		}
		return spec("By hand", "movie", []core.CollectionSource{{Kind: "titles", Keys: keys}})
	}()
	byHand.Sort, byHand.SortDesc = "source", false
	specs := []struct {
		spec core.CollectionSpec
		told bool // the beginning can be told
	}{
		{studio("A24", "movie"), true}, {studio("Warner Bros.", "movie"), true}, {studio("Nobody", "show"), true},
		{facet("Drama"), true}, {facet("Western"), true}, {facet("Nothing"), true}, {facet("Opera"), true}, {local("Old", "movie", rl("year", "lte", 1990)), true}, {local("Shows", "show", rl("year", "gte", 1950)), true},
		{local("Both", "mixed", rl("year", "gte", 1950)), true}, {limited, true}, {few, true}, {unseen, true}, {byHand, true}, {personal, false}, {turning, false},
	}
	// Both ways to read a row are compared here, however long the rebuild takes that each
	// of them waits for.
	defer func(d time.Duration) { homeRowWait = d }(homeRowWait)
	homeRowWait = time.Hour
	read, proven := map[int]int64{}, map[int]int64{}
	for _, size := range []int{1200, 5000} {
		ctx := context.Background()
		db := store.OpenTest(t)
		clock := now
		cat, err := catalog.New(db, nil, config.Catalog{Language: "en-US", Region: "US"}, slog.Default(), catalog.WithNow(func() time.Time { return clock }))
		if err != nil {
			t.Fatal(err)
		}
		seedParityCatalogue(t, ctx, cat, &clock, now, size)
		others := presenceMembers + 10
		if size == 5000 {
			others = commonGenre // only of a common genre the first titles are read alone
		}
		seedLastForKids(t, ctx, cat, now, others)
		svc, err := New(db, cat, slog.Default(), WithLiveTTL(0))
		if err != nil {
			t.Fatal(err)
		}
		told := map[core.RatingKey]bool{}
		names := map[core.RatingKey]string{}
		var keys []core.RatingKey
		for _, s := range specs {
			c, err := svc.CreateSpec(ctx, s.spec)
			if err != nil {
				t.Fatalf("%s: %v", s.spec.Name, err)
			}
			id, err := strconv.ParseInt(c.ID, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			key := core.SmartKey(id)
			keys, told[key], names[key] = append(keys, key), s.told, s.spec.Name
			if s.spec.MediaType == "mixed" {
				for _, half := range []core.MediaType{core.TypeMovie, core.TypeShow} {
					part := core.SectionCollectionKey(key, half)
					keys, told[part], names[part] = append(keys, part), true, s.spec.Name+" "+string(half)
				}
			}
		}
		for _, viewer := range []*core.User{owner, kid, films} {
			for _, limit := range []int{1, 13, 39, 500} {
				windows, err := svc.CollectionSelectionWindows(reqmemo.With(ctx), viewer, keys, limit)
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range keys {
					name := fmt.Sprintf("%d titles, viewer %d, the first %d of %s", size, viewer.ID, limit, names[key])
					window, ok := windows[key]
					if ok != told[key] {
						t.Errorf("%s: told %t", name, ok)
					}
					if !ok {
						continue
					}
					all, handled, err := svc.CollectionSelectionRows(ctx, viewer, key)
					if err != nil || !handled {
						t.Fatalf("%s: %v", name, err)
					}
					want := all[:min(limit, len(all))]
					if window.Whole && len(want) != len(all) || !window.Whole && len(all) < limit {
						t.Errorf("%s: whole %t of %d", name, window.Whole, len(all))
					}
					if len(window.Items) != len(want) {
						t.Errorf("%s: %d titles, want %d", name, len(window.Items), len(want))
						continue
					}
					for i := range want {
						if window.Items[i].Key != want[i].Key {
							t.Errorf("%s: title %d is %s, want %s", name, i, window.Items[i].Title, want[i].Title)
							break
						}
					}
				}
			}
		}
		opera, _ := localFacetSpec(facet("Opera"))
		first, whole, err := svc.firstFacetMembers(reqmemo.With(ctx), opera, presenceMembers)
		if err != nil || !whole && len(first) != presenceMembers || whole && size == 5000 {
			t.Fatalf("%d titles of Opera are looked at first, whole %t: %v", len(first), whole, err)
		}
		for _, viewer := range []*core.User{owner, kid, films} {
			checkMemberProofs(t, ctx, svc, viewer, keys, names)
			got := checkPresence(t, ctx, svc, viewer)
			// A child's only title of Opera stands behind the others of the genre, and there
			// is none of Western.
			if !slices.Contains(got, "Genre Drama") || !slices.Contains(got, "Genre Opera") || slices.Contains(got, "Genre Western") == (viewer == kid) {
				t.Errorf("viewer %d has %v", viewer.ID, got)
			}
			checkSharedRows(t, ctx, svc, viewer, keys)
		}
		// The rows of a Home are proven by their first titles, also those of stored collections,
		// which can have thousands.
		want := map[core.RatingKey][]core.RatingKey{}
		var shelves []core.RatingKey
		for _, key := range keys {
			if window, _, err := svc.CollectionSelectionRows(ctx, owner, key); err != nil {
				t.Fatal(err)
			} else if stored := !strings.HasPrefix(names[key], "Genre ") && !strings.HasPrefix(names[key], "Studio "); stored && told[key] && len(window) > 0 {
				shelves = append(shelves, key)
				for _, title := range window[:min(12, len(window))] {
					want[key] = append(want[key], title.Key)
				}
			}
		}
		proofs, proof := store.WithQueryStats(reqmemo.With(ctx))
		_, matched, err := svc.CheckMembersBatch(proofs, owner, shelves, want, 10000)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range shelves {
			if !matched[key] {
				t.Errorf("%d titles: the first of %s are not proven", size, names[key])
			}
		}
		proven[size] = proof.Rows()
		stats, seen := store.WithQueryStats(reqmemo.With(ctx))
		if _, err := svc.CollectionSelectionWindows(stats, owner, keys[:2], 13); err != nil {
			t.Fatal(err)
		}
		// A page with more genres asks no more questions.
		if size == 5000 {
			var questions [2]int64
			for i, genres := range []int{2, 6} {
				var asked []core.RatingKey
				for n := range genres {
					c, err := svc.CreateSpec(ctx, facet([]string{"Drama", "Comedy", "Action", "Western", "Horror", "Family"}[n]))
					if err != nil {
						t.Fatal(err)
					}
					id, _ := strconv.ParseInt(c.ID, 10, 64)
					asked = append(asked, core.SmartKey(id))
				}
				stats, seen := store.WithQueryStats(reqmemo.With(ctx))
				if _, err := svc.CollectionSelectionWindows(stats, owner, asked, 13); err != nil {
					t.Fatal(err)
				}
				questions[i] = seen.Queries()
			}
			t.Logf("questions for 2 and 6 genres: %v", questions)
			if questions[1] > questions[0]+4 {
				t.Errorf("6 genres ask %d questions, and 2 ask %d", questions[1], questions[0])
			}
		}
		read[size] = seen.Rows()
	}
	if read[5000] > read[1200]+read[1200]/2 {
		t.Errorf("the beginnings of two genres read %d rows of 1200 titles, and %d of 5000", read[1200], read[5000])
	}
	if proven[5000] > proven[1200]+proven[1200]/2 {
		t.Errorf("the rows of a Home are proven with %d rows of 1200 titles, and %d of 5000", proven[1200], proven[5000])
	}
	t.Logf("two genres: %v rows, a Home's proof: %v", read, proven)
}

// checkMemberProofs asks for each collection whether titles from its beginning, from deep
// inside and from outside are the viewer's, and compares with the whole list.
func checkMemberProofs(t *testing.T, ctx context.Context, svc *Service, viewer *core.User, keys []core.RatingKey, names map[core.RatingKey]string) {
	t.Helper()
	everybody := &core.User{ID: 1, IsOwner: true}
	for _, key := range keys {
		all, _, err := svc.CollectionSelectionRows(ctx, viewer, key)
		if err != nil {
			t.Fatal(err)
		}
		theirs := map[core.RatingKey]bool{}
		for _, title := range all {
			theirs[title.Key] = true
		}
		hidden, _, err := svc.CollectionSelectionRows(ctx, everybody, key)
		if err != nil {
			t.Fatal(err)
		}
		hidden = slices.DeleteFunc(hidden, func(title core.Title) bool { return theirs[title.Key] })
		for name, want := range map[string][]core.Title{
			"the first":             all[:min(12, len(all))],
			"some deep inside":      all[max(0, len(all)-12):],
			"first and last":        slices.Concat(all[:min(3, len(all))], all[max(0, len(all)-3):]),
			"some they may not see": slices.Concat(all[:min(3, len(all))], hidden[:min(3, len(hidden))]),
			"one outside":           slices.Concat(all[:min(3, len(all))], []core.Title{{Key: core.MovieKey(99999999)}}),
		} {
			ask := make([]core.RatingKey, len(want))
			yes := len(want) > 0
			for i, title := range want {
				ask[i] = title.Key
				yes = yes && theirs[title.Key]
			}
			cols, matched, err := svc.CheckMembersBatch(reqmemo.With(ctx), viewer, []core.RatingKey{key}, map[core.RatingKey][]core.RatingKey{key: ask}, 10000)
			if err != nil {
				t.Fatal(err)
			}
			if matched[key] != yes {
				t.Errorf("viewer %d, %s of %s: %t, want %t", viewer.ID, name, names[key], matched[key], yes)
			}
			if yes && cols[key] == nil {
				t.Errorf("viewer %d, %s of %s: no collection", viewer.ID, name, names[key])
			}
		}
	}
}

// commonGenre is more titles than a genre has that is read whole.
const commonGenre = 2100

// seedLastForKids adds a genre whose only title for a child comes after more others than are
// looked at first.
func seedLastForKids(t *testing.T, ctx context.Context, cat *catalog.Catalog, now time.Time, others int) {
	t.Helper()
	var opera []core.Title
	for i := range others + 1 {
		id, popularity := int64(700000+i), float64(5000-i)
		if i >= presenceMembers+10 {
			popularity = 0
		}
		opera = append(opera, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: fmt.Sprintf("Opera %d", i),
			Genres: []string{"Opera"}, ContentRating: "R", Popularity: popularity, Year: 1940, Released: now.AddDate(-86, 0, 0), PosterPath: "/o.jpg"})
	}
	opera[len(opera)-1].ContentRating = "G"
	if err := cat.UpsertDetailedTitles(ctx, opera); err != nil {
		t.Fatal(err)
	}
}

// checkPresence asks which collections have anything for the viewer, compares with those
// that are counted, and returns their names.
func checkPresence(t *testing.T, ctx context.Context, svc *Service, viewer *core.User) (all []string) {
	t.Helper()
	ctx = core.WithPublishedCollectionReads(ctx)
	for _, typ := range []core.MediaType{"", core.TypeMovie, core.TypeShow} {
		there := func(options core.CollectionListOptions) (names []string) {
			t.Helper()
			_, err := svc.VisitOwned(core.WithCollectionListOptions(reqmemo.With(ctx), options), viewer, typ, "", 5, 0, func(cols []core.Collection) (bool, error) {
				for _, c := range cols {
					names = append(names, c.Title)
				}
				return false, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return names
		}
		want := there(core.CollectionListOptions{CountOnly: true})
		if typ == "" {
			all = want
		}
		for name, options := range map[string]core.CollectionListOptions{
			"any":   {CountOnly: true, ExistsOnly: true},
			"names": {CountOnly: true, MemberPresenceOnly: true},
		} {
			if got := there(options); !slices.Equal(got, want) {
				t.Errorf("viewer %d, %q, %s: %v, want %v", viewer.ID, typ, name, got, want)
			}
		}
	}
	return all
}

// checkSharedRows compares each row of a page that reads together what they have in common
// with the row by itself.
func checkSharedRows(t *testing.T, ctx context.Context, svc *Service, viewer *core.User, keys []core.RatingKey) {
	t.Helper()
	var ids []string
	for _, key := range keys {
		if id := strconv.FormatInt(key.TMDB(), 10); !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	shared := svc.ShareLayoutRows(reqmemo.With(ctx), time.Hour, viewer, ids)
	shown := 0
	for _, id := range ids {
		alone, aloneErr := svc.LayoutRow(reqmemo.With(ctx), viewer, core.HubContext{}, id)
		row, err := svc.LayoutRow(shared, viewer, core.HubContext{}, id)
		if (err == nil) != (aloneErr == nil) || (row == nil) != (alone == nil) {
			t.Fatalf("viewer %d, row %s: %v and %v, %v and %v", viewer.ID, id, row, alone, err, aloneErr)
		}
		if row == nil {
			continue
		}
		shown++
		if row.Hub.More != alone.Hub.More || !slices.EqualFunc(row.Hub.Items, alone.Hub.Items, func(a, b core.Title) bool {
			return a.Key == b.Key && a.Title == b.Title && a.PosterPath == b.PosterPath
		}) {
			t.Errorf("viewer %d, row %s has %d titles and more %t, and by itself %d and %t", viewer.ID, id, len(row.Hub.Items), row.Hub.More, len(alone.Hub.Items), alone.Hub.More)
		}
	}
	if shown < 5 {
		t.Errorf("viewer %d has only %d rows to compare", viewer.ID, shown)
	}
}
