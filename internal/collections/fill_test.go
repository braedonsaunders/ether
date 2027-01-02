package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// fillCatalog stores what lists bring, and counts how many of them do so at once.
type fillCatalog struct {
	*catalog.Catalog
	now, most atomic.Int32
	store     func(ctx context.Context) error // before the titles are stored
}

func (c *fillCatalog) UpsertCollectionTitlesAt(ctx context.Context, titles []core.Title, now time.Time) error {
	n := c.now.Add(1)
	defer c.now.Add(-1)
	for was := c.most.Load(); n > was && !c.most.CompareAndSwap(was, n); was = c.most.Load() {
	}
	if err := c.store(ctx); err != nil {
		return err
	}
	return c.Catalog.UpsertCollectionTitlesAt(ctx, titles, now)
}

type fillTold struct {
	sync.Mutex
	events []FillEvent
}

func newFillService(t *testing.T, cat *fillCatalog, now func() time.Time) (*Service, *sql.DB, *fillTold) {
	t.Helper()
	db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if cat.Catalog, err = catalog.New(db, nil, config.Catalog{Language: "en-US", Region: "US"}, slog.Default()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Catalog.Close)
	one := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1}, Title: "One", Released: time.Date(2001, 2, 3, 0, 0, 0, 0, time.UTC)}
	if err := cat.UpsertTitle(t.Context(), one, true); err != nil {
		t.Fatal(err)
	}
	told := &fillTold{}
	s, err := New(db, cat, slog.Default(), WithNow(now), WithOnFill(func(ev FillEvent) {
		told.Lock()
		defer told.Unlock()
		if ev.Failing || len(told.events) > 0 {
			told.events = append(told.events, ev)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	return s, db, told
}

// fillList is a saved list whose build brings n new films, from first on.
func fillList(t *testing.T, s *Service, first, n int) (*specRow, func(context.Context) (*memberSet, error)) {
	t.Helper()
	row, err := s.insertRow(t.Context(), core.CollectionSpec{Name: fmt.Sprintf("List %d", first), MediaType: MediaMovie, Match: "all", Refresh: RefreshDaily, Sort: "source",
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{core.MovieKey(1).String()}}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	titles := make([]core.Title, n)
	for i := range titles {
		id := int64(first + i)
		titles[i] = core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: fmt.Sprintf("Film %d", id), Released: time.Date(2001, 2, 3, 0, 0, 0, 0, time.UTC)}
	}
	return row, func(ctx context.Context) (*memberSet, error) {
		if _, err := s.storeJoined(ctx, titles, s.now()); err != nil {
			return nil, err
		}
		return &memberSet{}, nil
	}
}

// Large lists that begin together are stored one after the other, and waiting for its
// turn ends none, however long the ones before it take.
func TestLargeListsAreStoredOneAfterTheOther(t *testing.T) {
	gate := make(chan struct{})
	cat := &fillCatalog{store: func(ctx context.Context) error {
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}}
	s, db, _ := newFillService(t, cat, time.Now)
	const lists, n = 3, largeList + 20
	done := make(chan error, lists)
	var rows []*specRow
	for i := range lists {
		row, build := fillList(t, s, 1000*(i+1), n)
		rows = append(rows, row)
		go func() {
			_, err := s.withinLimit(t.Context(), row, build)
			done <- err
		}()
	}
	small, buildSmall := fillList(t, s, 9000, 5)
	for waiting := 0; waiting < lists; {
		waiting = 0
		for _, row := range rows {
			if f := s.withFill(row, row.view()).Fill; f != nil && f.Running && f.Total == n {
				waiting++
			}
		}
		time.Sleep(time.Millisecond)
	}
	for range lists {
		gate <- struct{}{}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if most := cat.most.Load(); most != 1 {
		t.Errorf("%d large lists stored at once", most)
	}
	close(gate)
	if _, err := s.withinLimit(t.Context(), small, buildSmall); err != nil {
		t.Fatal(err)
	}
	var stored int
	if err := db.QueryRow(`SELECT COUNT(*) FROM catalog_titles WHERE title LIKE 'Film %'`).Scan(&stored); err != nil || stored != lists*n+5 {
		t.Errorf("%d of %d stored, %v", stored, lists*n+5, err)
	}
	if len(s.fills) != 0 {
		t.Errorf("still being filled: %+v", s.fills)
	}
}

// A list that never works is tried after growing rests, and the owner is told of it once
// it has failed for the third time. Whoever opens it meanwhile starts nothing.
func TestListThatKeepsFailingIsTriedACountedNumberOfTimes(t *testing.T) {
	clock := struct {
		sync.Mutex
		at time.Time
	}{at: time.Date(2035, 4, 1, 12, 0, 0, 0, time.UTC)}
	now := func() time.Time { clock.Lock(); defer clock.Unlock(); return clock.at }
	s, _, told := newFillService(t, &fillCatalog{}, now)
	row, _ := fillList(t, s, 1000, 1)
	bk, tries := buildKey{row.id, row.rawSpec}, 0
	fail := errors.New("the list site says no, api_key=0123456789abcdef0123456789abcdef")
	for range 24 * 60 {
		if _, waiting := s.fillWaiting(row); !waiting {
			if tries++; tries == 4 {
				s.invalidateMany(map[int64]struct{}{row.id + 1: {}}) // another list
			}
			s.noteBuild(row, bk, nil, fail, false)
			if !s.recentlyFailed(bk) {
				t.Fatal("tried again at once for whoever opens it")
			}
		}
		clock.Lock()
		clock.at = clock.at.Add(time.Minute)
		clock.Unlock()
	}
	// After 1, 5 and 15 minutes, then every hour.
	if tries != 27 {
		t.Errorf("tried %d times in a day", tries)
	}
	if len(told.events) != tries-fillReported+1 || !told.events[0].Failing {
		t.Fatalf("told %d times", len(told.events))
	}
	fill := s.withFill(row, row.view()).Fill
	if fill == nil || fill.Running || fill.NextAt == nil || fill.Reason == "" || fill.Reason == fail.Error() {
		t.Fatalf("its page says %+v", fill)
	}
	// "Rebuild" by hand doesn't wait for the rest to end.
	if _, waiting := s.fillWaiting(row); !waiting {
		t.Fatal("it doesn't rest")
	}
	if _, err := s.Rebuild(t.Context(), idString(row.id)); err != nil {
		t.Errorf("rebuilt by hand while it rests: %v", err)
	}
	if last := told.events[len(told.events)-1]; last.Failing || s.fills[row.id] != nil {
		t.Errorf("filled at last, told %+v", last)
	}
	// An edited list begins anew.
	s.noteBuild(row, bk, nil, fail, false)
	s.invalidate(row.id)
	if _, waiting := s.fillWaiting(row); waiting || s.recentlyFailed(bk) {
		t.Error("an edited list still rests")
	}
}

// A list that stores nothing any more is given up, and tried again by itself: neither a
// restart nor the refresh pass is needed.
func TestListThatStoodStillIsFilledByItself(t *testing.T) {
	defer func(d time.Duration, r []time.Duration) { fillLimit, fillRests = d, r }(fillLimit, fillRests)
	limit := fillLimit
	fillLimit, fillRests = time.Millisecond, []time.Duration{time.Millisecond}
	s, _, told := newFillService(t, &fillCatalog{}, time.Now)
	row, _ := fillList(t, s, 1000, 1)
	bk := buildKey{row.id, row.rawSpec}
	_, err := s.withinLimit(t.Context(), row, func(ctx context.Context) (*memberSet, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if !errors.Is(err, core.ErrNoProgress) || !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "nothing could be stored for ") || strings.Contains(err.Error(), "too long") {
		t.Fatalf("given up with %v", err)
	}
	fillLimit = limit // the next try gets the time it needs
	s.noteBuild(row, bk, nil, err, false)
	for {
		got, err := s.rowByID(t.Context(), idString(row.id))
		if err != nil {
			t.Fatal(err)
		}
		if !got.lastBuilt.IsZero() {
			break
		}
		time.Sleep(time.Millisecond)
	}
	told.Lock()
	defer told.Unlock()
	if len(told.events) != 0 {
		t.Errorf("the owner is told after one failure: %+v", told.events)
	}
}

type fillTMDB struct{ discovers int }

func (f *fillTMDB) GetJSON(_ context.Context, path string, _ url.Values, out any) error {
	switch path {
	case "/list/7":
		return json.Unmarshal([]byte(`{"items":[{"media_type":"movie","id":1}],"total_pages":1,"total_results":1}`), out)
	case "/discover/movie":
		f.discovers++
	}
	return errors.New("discover unavailable")
}

func TestPressedDiscoverKeepsItsFillRest(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1800000000, 0)
	s, db, _ := newFillService(t, &fillCatalog{}, func() time.Time { return now })
	tmdb := &fillTMDB{}
	s.api.c = tmdb
	row, err := s.insertRow(ctx, core.CollectionSpec{Name: "Discover", MediaType: MediaMovie, Match: "all", Refresh: RefreshDaily, Sort: "source", Sources: []core.CollectionSource{{Kind: "tmdbDiscover", Params: map[string]string{"with_genres": "28"}}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, "UPDATE collections_specs SET last_built_at=? WHERE id=?", now.Unix(), row.id); err != nil {
		t.Fatal(err)
	}
	if err = s.BulkAction(ctx, []string{row.publicID()}, "rebuild")[0]; err != nil {
		t.Fatal(err)
	}
	for range 120 {
		s.runDue(ctx, false, 0)
		now = now.Add(time.Minute)
	}
	// At minutes 0, 1, 6, 21 and 81, as for any failed fill.
	if tmdb.discovers != 5 {
		t.Errorf("%d builds in two hours, want 5", tmdb.discovers)
	}
}

func TestPressedRebuildDuringFillRest(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1800000000, 0)
	s, _, _ := newFillService(t, &fillCatalog{}, func() time.Time { return now })
	s.api.c = &fillTMDB{}
	row, err := s.insertRow(ctx, core.CollectionSpec{Name: "List", MediaType: MediaMovie, Match: "all", Refresh: RefreshDaily, Sort: "source", Sources: []core.CollectionSource{{Kind: "tmdbUserList", URL: "7"}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	s.noteFill(row, errors.New("list unavailable"))
	if _, waiting := s.fillWaiting(row); !waiting {
		t.Fatal("the fill did not rest")
	}
	if err := s.BulkAction(ctx, []string{row.publicID()}, "rebuild")[0]; err != nil {
		t.Fatal(err)
	}
	s.runDue(ctx, false, 0)
	got, err := s.rowByID(ctx, row.publicID())
	if err != nil || got.lastBuilt.IsZero() {
		t.Fatalf("pressed rebuild is still waiting: %v", err)
	}
}

func TestEditedSpecLosesTheQueuedPress(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1800000000, 0)
	var edit func()
	s, db, _ := newFillService(t, &fillCatalog{}, func() time.Time {
		if f := edit; f != nil {
			edit = nil
			f()
		}
		return now
	})
	row, _ := fillList(t, s, 2, 1)
	if err := s.BulkAction(ctx, []string{row.publicID()}, "rebuild")[0]; err != nil {
		t.Fatal(err)
	}
	// runDue reads the queue, takes the time and then reads the specifications.
	edit = func() {
		sp := row.spec
		sp.Sort = "title"
		if err := s.writeSpecUpdate(ctx, row.id, sp, false, nil, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	s.runDue(ctx, false, 0)
	var queued, pressed int
	if err := db.QueryRowContext(ctx, "SELECT rebuild_queued,rebuild_pressed FROM collections_specs WHERE id=?", row.id).Scan(&queued, &pressed); err != nil {
		t.Fatal(err)
	}
	if edit != nil || pressed != 0 || queued != 0 {
		t.Errorf("build did not use the edited row's press: queued %d pressed %d", queued, pressed)
	}
}
