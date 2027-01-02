package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type releaseClient struct {
	TMDB
	details   map[int64]*tmdb.MovieDetails
	searchIDs []int64
	calls     int
}

func (f *releaseClient) MovieDetails(_ context.Context, id int64) (*tmdb.MovieDetails, error) {
	f.calls++
	if d := f.details[id]; d != nil {
		return d, nil
	}
	return nil, errors.New("offline")
}
func (f *releaseClient) MovieDetailsFresh(ctx context.Context, id int64) (*tmdb.MovieDetails, error) {
	return f.MovieDetails(ctx, id)
}
func (f *releaseClient) SearchMovies(_ context.Context, _ string, _ int) (*tmdb.Paged[tmdb.Movie], error) {
	result := &tmdb.Paged[tmdb.Movie]{}
	for _, id := range f.searchIDs {
		result.Results = append(result.Results, f.details[id].Movie)
	}
	return result, nil
}
func (f *releaseClient) MovieList(_ context.Context, _ string, _ int) (*tmdb.Paged[tmdb.Movie], error) {
	return &tmdb.Paged[tmdb.Movie]{Results: []tmdb.Movie{f.details[1].Movie, f.details[3].Movie}, TotalPages: 1}, nil
}
func (f *releaseClient) CollectionDetails(_ context.Context, _ int64) (*tmdb.CollectionDetails, error) {
	return &tmdb.CollectionDetails{ID: 10, Name: "Series", Parts: []tmdb.Movie{f.details[1].Movie, f.details[3].Movie}}, nil
}
func releaseDetail(t *testing.T, text string) *tmdb.MovieDetails {
	t.Helper()
	var d tmdb.MovieDetails
	if err := json.Unmarshal([]byte(text), &d); err != nil {
		t.Fatal(err)
	}
	return &d
}
func TestHomeReleaseGateBackfillAndCorrections(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2025, 4, 1, 12, 0, 0, 0, time.UTC)
	client := &releaseClient{searchIDs: []int64{1, 3}, details: map[int64]*tmdb.MovieDetails{
		1: releaseDetail(t, `{"id":1,"title":"A","release_date":"2025-01-01","release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":5,"release_date":"2025-07-01T00:00:00Z"}]},{"iso_3166_1":"CA","release_dates":[{"type":4,"release_date":"2025-04-01T00:00:00Z"}]}]}}`),
		2: releaseDetail(t, `{"id":2,"title":"B","release_date":"2025-01-01","release_dates":{"results":[]}}`),
		3: releaseDetail(t, `{"id":3,"title":"C","release_date":"2025-01-01","release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":4,"release_date":"2025-05-01T00:00:00Z"}]}]}}`),
		4: releaseDetail(t, `{"id":4,"title":"D","release_date":"2025-01-01"}`),
	}}
	c, err := New(db, client, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	for id := int64(1); id <= 4; id++ {
		if err = c.UpsertTitle(ctx, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: "Movie", Released: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}, true); err != nil {
			t.Fatal(err)
		}
	}
	page, err := c.Browse(ctx, core.BrowseQuery{})
	if err != nil || page.Total != 4 {
		t.Fatalf("default off: %+v %v", page, err)
	}
	c.UpdateConfig(config.Catalog{ReleaseMode: config.ModeDigital})
	page, err = c.Browse(ctx, core.BrowseQuery{})
	if err != nil || page.Total != 0 {
		t.Fatalf("unknown: %+v %v", page, err)
	}
	if client.calls != 0 {
		t.Fatal("browse fetched details")
	}
	if n, err := c.BackfillHomeReleases(ctx, 2); err != nil || n != 2 {
		t.Fatalf("bounded: %d %v", n, err)
	}
	if n, err := c.BackfillHomeReleases(ctx, 2); err != nil || n != 2 {
		t.Fatalf("remaining: %d %v", n, err)
	}
	page, err = c.Browse(ctx, core.BrowseQuery{Limit: 1})
	if err != nil || page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("page: %+v %v", page, err)
	}
	page2, err := c.Browse(ctx, core.BrowseQuery{Limit: 1, Offset: 1})
	if err != nil || page2.Total != 1 || len(page2.Items) != 0 {
		t.Fatalf("page2: %+v %v", page2, err)
	}
	for id := int64(1); id <= 4; id++ {
		got, err := c.Get(ctx, core.MovieKey(id))
		if id == 1 {
			if err != nil || got.Year != 2025 {
				t.Fatalf("visible %d: %+v %v", id, got, err)
			}
		} else if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("hidden %d: %+v %v", id, got, err)
		}
	}
	summary := []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie}, {Key: core.MovieKey(3), Type: core.TypeMovie}, {Key: core.MovieKey(999), Type: core.TypeMovie}}
	if got := c.FilterVisibility(ctx, summary); len(got) != 1 || got[0].Key != core.MovieKey(1) {
		t.Fatalf("remote summaries: %+v", got)
	}
	duplicates := []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie}, {Key: core.MovieKey(1), Type: core.TypeMovie}}
	if err := c.hydrateHomeRelease(ctx, duplicates); err != nil {
		t.Fatal(err)
	}
	for _, title := range duplicates {
		if !title.HomeReleaseChecked || title.HomeReleased.IsZero() {
			t.Fatalf("duplicate summary lost release facts: %+v", title)
		}
	}
	// Distinct missing keys cross query batches without hiding or duplicating
	// the repeated visible title at either end of the input.
	many := []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie}}
	for id := int64(1000); id < 1500; id++ {
		many = append(many, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie})
	}
	many = append(many, core.Title{Key: core.MovieKey(1), Type: core.TypeMovie})
	if err := c.hydrateHomeRelease(ctx, many); err != nil {
		t.Fatal(err)
	}
	if !many[0].HomeReleaseChecked || !many[len(many)-1].HomeReleaseChecked || many[1].HomeReleaseChecked {
		t.Fatal("batched summaries lost or invented release facts")
	}
	if err = c.UpsertTitle(ctx, core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1}, Title: "Summary", Released: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}, true); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Get(ctx, core.MovieKey(1)); err != nil {
		t.Fatalf("summary erased evidence: %v", err)
	}
	beforeCalls := client.calls
	search, err := c.Search(ctx, "Any", []core.MediaType{core.TypeMovie}, 20)
	if err != nil || len(search) != 1 || search[0].Key != core.MovieKey(1) {
		t.Fatalf("search: %+v %v", search, err)
	}
	_, collection, err := c.Collection(ctx, 10)
	if err != nil || len(collection) != 1 || collection[0].Key != core.MovieKey(1) {
		t.Fatalf("collection: %+v %v", collection, err)
	}
	list, err := c.List(ctx, "popular", core.TypeMovie, 20)
	if err != nil || len(list) != 1 || list[0].Key != core.MovieKey(1) {
		t.Fatalf("home list: %+v %v", list, err)
	}
	cached, err := c.CachedTitles(ctx, []core.RatingKey{core.MovieKey(1), core.MovieKey(3)})
	if err != nil || len(cached) != 1 || cached[0].Key != core.MovieKey(1) {
		t.Fatalf("cached: %+v %v", cached, err)
	}
	if client.calls != beforeCalls {
		t.Fatal("browse paths fetched per-title details")
	}
	// Age and historical fallback admission never replace a known home date.
	if _, err := db.ExecContext(ctx, `UPDATE catalog_home_release SET fallback_admitted=1 WHERE key=?`, int64(core.MovieKey(2))); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, core.MovieKey(2)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown date admitted: %v", err)
	}
	// Corrected physical dates can admit a title, but future dates cannot.
	client.details[2] = releaseDetail(t, `{"id":2,"title":"B","release_date":"2025-01-01","release_dates":{"results":[{"iso_3166_1":"GB","release_dates":[{"type":4,"release_date":"2025-08-01T00:00:00Z"}]}]}}`)
	client.details[3] = releaseDetail(t, `{"id":3,"title":"C","release_date":"2025-01-01","release_dates":{"results":[{"iso_3166_1":"JP","release_dates":[{"type":5,"release_date":"2025-04-01T00:00:00Z"}]}]}}`)
	now = now.Add(25 * time.Hour)
	if _, err = c.BackfillHomeReleases(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Get(ctx, core.MovieKey(3)); err != nil {
		t.Fatalf("corrected future date: %v", err)
	}
	c, err = New(db, client, config.Catalog{ReleaseMode: config.ModeDigital}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.Get(ctx, core.MovieKey(2)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("future date admitted after restart: %+v %v", got, err)
	}
	c.UpdateConfig(config.Catalog{})
	page, err = c.Browse(ctx, core.BrowseQuery{})
	if err != nil || page.Total != 4 {
		t.Fatalf("disabled: %+v %v", page, err)
	}
}

func TestHomeReleaseBoundary(t *testing.T) {
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := core.Title{Type: core.TypeMovie, Released: start, HomeReleaseChecked: true}
	if homeReleaseVisible(&t1, start.Add(120*24*time.Hour), 0) || !homeReleaseVisible(&t1, start.Add(120*24*time.Hour+time.Second), 0) {
		t.Fatal("cinema age boundary")
	}
	t1.HomeReleased = start.Add(100 * 24 * time.Hour)
	if homeReleaseVisible(&t1, start.Add(90*24*time.Hour), 0) || !homeReleaseVisible(&t1, t1.HomeReleased, 0) {
		t.Fatal("dated boundary")
	}
}

func TestCachedGetManyDoesNotFetchOrAdmitFallback(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2025, 4, 1, 12, 0, 0, 0, time.UTC)
	client := &releaseClient{details: map[int64]*tmdb.MovieDetails{}}
	c, err := New(db, client, config.Catalog{ReleaseMode: config.ModeDigital}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	movie := core.Title{Key: core.MovieKey(44), Type: core.TypeMovie, IDs: core.IDs{TMDB: 44}, Released: now.AddDate(-1, 0, 0)}
	if err := c.UpsertTitle(ctx, movie, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_home_release(key,checked,earliest_ts,fallback_admitted,attempted_at) VALUES(?,1,0,0,0)`, int64(movie.Key)); err != nil {
		t.Fatal(err)
	}
	before := movie
	before.Key, before.IDs.TMDB, before.Released = core.MovieKey(45), 45, now.Add(-89*24*time.Hour)
	known := movie
	known.Key, known.IDs.TMDB = core.MovieKey(46), 46
	unknown := movie
	unknown.Key, unknown.IDs.TMDB = core.MovieKey(47), 47
	for _, title := range []core.Title{before, known, unknown} {
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_home_release(key,checked,earliest_ts,fallback_admitted,attempted_at) VALUES(?,1,0,0,0),(?,1,?,0,0)`, int64(before.Key), int64(known.Key), now.Add(-24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	got, err := c.CachedGetMany(ctx, []core.RatingKey{movie.Key, before.Key, known.Key, unknown.Key, core.MovieKey(999)})
	if err != nil || len(got) != 3 || got[known.Key].Key != known.Key || got[movie.Key].Key != movie.Key || got[unknown.Key].Key != unknown.Key {
		t.Fatalf("eligibility: %v %v", got, err)
	}
	var admitted int
	if err := db.QueryRowContext(ctx, `SELECT fallback_admitted FROM catalog_home_release WHERE key=?`, int64(movie.Key)).Scan(&admitted); err != nil || admitted != 0 {
		t.Fatalf("fallback write: %d %v", admitted, err)
	}
	if client.calls != 0 {
		t.Fatalf("remote calls: %d", client.calls)
	}
}

func TestHomeReleaseOffsetDaysAcrossCatalogAndSearch(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	// Movie 1: digital release 2026-11-17 (21 days after now).
	// Movie 2: no digital date, cinema release 90 days before now (< 120d fallback).
	// Movie 3: digital release 2026-10-20 (7 days before now), cinema > 200 days before now.
	// Movie 4: no digital date, cinema release 150 days before now (> 120d fallback).
	// The provider result for "Odyssey" contains only that title. Whether
	// the parallel provider read finishes cannot introduce unrelated hits.
	client := &releaseClient{searchIDs: []int64{1}, details: map[int64]*tmdb.MovieDetails{
		1: releaseDetail(t, `{"id":1,"title":"Odyssey","release_date":"2026-09-01","release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":4,"release_date":"2026-11-17T00:00:00Z"}]}]}}`),
		2: releaseDetail(t, `{"id":2,"title":"RecentCinema","release_date":"2026-07-29","release_dates":{"results":[]}}`),
		3: releaseDetail(t, `{"id":3,"title":"RecentDigital","release_date":"2026-03-01","release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":5,"release_date":"2026-10-20T00:00:00Z"}]}]}}`),
		4: releaseDetail(t, `{"id":4,"title":"OldCinema","release_date":"2026-05-01","release_dates":{"results":[]}}`),
	}}
	c, err := New(db, client, config.Catalog{ReleaseMode: config.ModeDigital}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for id, rel := range map[int64]string{1: "2026-09-01", 2: "2026-07-29", 3: "2026-03-01", 4: "2026-05-01"} {
		dt, _ := time.Parse("2006-01-02", rel)
		if err := c.UpsertTitle(ctx, core.Title{
			Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id},
			Title: client.details[id].Title, Released: dt, Popularity: 50, VoteCount: 500,
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := c.BackfillHomeReleases(ctx, 10); err != nil || n != 4 {
		t.Fatalf("backfill: %d %v", n, err)
	}

	// Offset 0: only Movie 3 (passed digital) and Movie 4 (120d fallback) are visible.
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}})
	if err != nil || page.Total != 2 {
		t.Fatalf("offset 0 browse: %+v %v", page, err)
	}
	if hits, err := c.Search(core.WithExplicitSearch(ctx), "Odyssey", []core.MediaType{core.TypeMovie}, 10); err != nil || len(c.FilterVisibility(core.WithExplicitSearch(ctx), hits)) != 0 {
		t.Fatalf("offset 0 search admitted future digital date: %+v %v", hits, err)
	}

	// Offset -20: 2026-11-17 - 20d = 2026-10-28 > 2026-10-27, still hidden.
	c.UpdateConfig(config.Catalog{ReleaseMode: config.ModeDigital, HomeReleaseOffsetDays: -20})
	if page, err = c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}}); err != nil || page.Total != 2 {
		t.Fatalf("offset -20 browse: %+v %v", page, err)
	}

	// Offset -21: 2026-11-17 - 21d = 2026-10-27 <= now, Movie 1 becomes visible everywhere;
	// Movie 2 (missing home date, < 120d cinema age) remains hidden (fallback unchanged).
	c.UpdateConfig(config.Catalog{ReleaseMode: config.ModeDigital, HomeReleaseOffsetDays: -21})
	page, err = c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}})
	if err != nil || page.Total != 3 {
		t.Fatalf("offset -21 browse: %+v %v", page, err)
	}
	if _, err := c.Get(ctx, core.MovieKey(1)); err != nil {
		t.Fatalf("offset -21 Get(1): %v", err)
	}
	if _, err := c.Get(ctx, core.MovieKey(2)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("offset -21 Get(2) should keep 120d fallback unchanged, got %v", err)
	}
	hits, err := c.Search(core.WithExplicitSearch(ctx), "Odyssey", []core.MediaType{core.TypeMovie}, 10)
	if err != nil {
		t.Fatal(err)
	}
	vis := c.FilterVisibility(core.WithExplicitSearch(ctx), hits)
	if len(vis) == 0 || vis[0].Key != core.MovieKey(1) {
		t.Fatalf("offset -21 Find on TMDB search did not admit Odyssey first: %+v", vis)
	}
	many, err := c.CachedGetMany(ctx, []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(4)})
	if err != nil || len(many) != 2 || many[core.MovieKey(1)].Key == 0 || many[core.MovieKey(2)].Key != 0 {
		t.Fatalf("offset -21 CachedGetMany: %+v %v", many, err)
	}
	rawPrev, err := c.PreviewVisibility(ctx, nil)
	if err != nil || rawPrev.(VisibilityPreview).Total != 3 {
		t.Fatalf("offset -21 PreviewVisibility: %+v %v", rawPrev, err)
	}

	// Positive offset +14: Movie 3 (2026-10-20 + 14d = 2026-11-03 > now) is delayed and NOT overridden by cinema age;
	// Movie 4 (missing home date, > 120d cinema age) stays visible (fallback unchanged).
	c.UpdateConfig(config.Catalog{ReleaseMode: config.ModeDigital, HomeReleaseOffsetDays: 14})
	page, err = c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}})
	if err != nil || page.Total != 1 || page.Items[0].Key != core.MovieKey(4) {
		t.Fatalf("offset +14 browse: %+v %v", page, err)
	}
}

func TestLegacyHomeReleaseRefreshClassifiesTVAndTheatricalMovies(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	client := &releaseClient{details: map[int64]*tmdb.MovieDetails{
		1: releaseDetail(t, `{"id":1,"title":"TV","release_date":"2026-11-01","release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":6,"release_date":"2026-11-01T00:00:00Z"}]}]}}`),
		2: releaseDetail(t, `{"id":2,"title":"Premiere and TV","release_date":"2026-11-01","release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":1,"release_date":"2026-11-01T00:00:00Z"},{"type":6,"release_date":"2026-11-15T00:00:00Z"}]}]}}`),
		3: releaseDetail(t, `{"id":3,"title":"Cinema","release_date":"2026-11-01","release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":3,"release_date":"2026-11-01T00:00:00Z"}]}]}}`),
	}}
	c, err := New(db, client, config.Catalog{ReleaseMode: config.ModeDigital}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	keys := []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)}
	for _, key := range keys {
		if err := c.UpsertTitle(ctx, c.movieDetailsToTitle(ctx, client.details[key.TMDB()]), true); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO catalog_home_release(key,checked) VALUES(?,1)", key); err != nil {
			t.Fatal(err)
		}
		if c.TheatricalOnlyMovies(ctx, []core.RatingKey{key})[key] {
			t.Fatalf("legacy row %v implied a theatrical release", key)
		}
	}
	if n, err := c.backfillHomeReleases(ctx, 3, true); n != 3 || err != nil {
		t.Fatalf("legacy backfill = %d, %v", n, err)
	}
	if n, err := c.backfillHomeReleases(ctx, 3, true); n != 0 || err != nil {
		t.Fatalf("repeated legacy backfill = %d, %v", n, err)
	}
	got, err := c.HomeReleases(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}
	theatrical := c.TheatricalOnlyMovies(ctx, keys)
	for i, want := range []time.Time{tmdb.ParseDate("2026-11-01"), tmdb.ParseDate("2026-11-15"), {}} {
		if got[keys[i]] != want || theatrical[keys[i]] != (i == 2) {
			t.Fatalf("movie %v: home = %v, theatrical only = %t", keys[i], got[keys[i]], theatrical[keys[i]])
		}
	}
	page, err := c.Browse(ctx, core.BrowseQuery{})
	if err != nil || page.Total != 2 {
		t.Fatalf("digital browse = %+v, %v", page, err)
	}
}

// A film that was never asked about gets its dates once copies turn up or
// somebody plays it, in every release mode. Without an answer they stay unknown.
func TestReleaseDatesAreReadOutsideDigitalMode(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	started := now
	cinema := `"release_date":"2026-12-15","release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":3,"release_date":"2026-12-15T00:00:00Z"}]}]}`
	client := &releaseClient{details: map[int64]*tmdb.MovieDetails{
		1: releaseDetail(t, `{"id":1,"title":"Cinema",`+cinema+`}`),
		2: releaseDetail(t, `{"id":2,"title":"Played",`+cinema+`}`),
		4: releaseDetail(t, `{"id":4,"title":"On TV","release_date":"2026-12-15","release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":6,"release_date":"2026-12-15T00:00:00Z"}]}]}}`),
	}}
	c, err := New(store.OpenTest(t), client, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for id := int64(1); id <= 4; id++ {
		if err := c.UpsertTitle(ctx, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: "Movie", Released: now.AddDate(0, 0, -7)}, true); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id int64) *core.Title {
		t.Helper()
		title, err := c.ReadReleaseDates(ctx, core.MovieKey(id))
		if err != nil && (id != 3 || title == nil || !errors.Is(err, ErrReleaseDatesUnanswered)) {
			t.Fatal(err)
		}
		return title
	}
	if got := read(1); !got.HomeReleaseChecked || !got.TheatricalReleaseKnown || !got.HomeVideoReleased.IsZero() {
		t.Fatalf("cinema film: checked=%v cinema=%v", got.HomeReleaseChecked, got.TheatricalReleaseKnown)
	}
	if got := read(4); !got.HomeReleaseChecked || got.TheatricalReleaseKnown {
		t.Fatalf("film shown on TV: checked=%v cinema=%v", got.HomeReleaseChecked, got.TheatricalReleaseKnown)
	}
	if got := read(3); got.HomeReleaseChecked { // TMDB does not answer
		t.Fatal("a film without an answer counts as checked")
	}
	asked := client.calls
	read(1)
	read(3)
	if client.calls != asked {
		t.Fatalf("asked %d times more on the same day", client.calls-asked)
	}

	now = now.Add(ReleaseDatesRetry)
	read(1)
	read(3)
	if client.calls != asked+1 {
		t.Fatalf("asked %d times after %s, want only the one without an answer again", client.calls-asked, ReleaseDatesRetry)
	}

	// What a Play reads. The film was never opened before.
	if got, err := c.Get(ctx, core.MovieKey(2)); err != nil || !got.HomeReleaseChecked || !got.TheatricalReleaseKnown {
		t.Fatalf("title at Play: %+v, %v", got, err)
	}
	if got, err := c.Get(ctx, core.MovieKey(3)); err != nil || got.HomeReleaseChecked {
		t.Fatalf("title at Play without an answer: %+v, %v", got, err)
	}

	// The day after, a home date appears. Only films in cinemas are asked again.
	now = now.AddDate(0, 0, 2)
	client.details[1] = releaseDetail(t, `{"id":1,"title":"Cinema","release_date":"2026-12-15","release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":3,"release_date":"2026-12-15T00:00:00Z"},{"type":4,"release_date":"2026-12-24T00:00:00Z"}]}]}}`)
	if n, err := c.recheckCinemaMovies(ctx, 10); err != nil || n != 2 {
		t.Fatalf("rechecked %d, %v; want the two cinema films", n, err)
	}
	if got, err := c.CachedTitle(ctx, core.MovieKey(1)); err != nil || got.HomeVideoReleased.IsZero() {
		t.Fatalf("new home date not stored: %+v, %v", got, err)
	}

	// After a start each film is asked once more on the same day.
	asked = client.calls
	read(1)
	if client.calls != asked {
		t.Fatal("asked again on the same day")
	}
	now = now.Add(time.Hour)
	c.startedAt = now.Unix()
	c.datesAsked.Clear()
	for range 3 {
		read(1)
	}
	if client.calls != asked+1 || !now.After(started) {
		t.Fatalf("asked %d times after a start, want once", client.calls-asked)
	}
}

// The day on which a film was first seen at a watch provider stays, also when the
// provider is gone. The same answer writes nothing.
func TestWatchProviderDayIsKept(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	film := core.Title{Key: core.MovieKey(1)}
	save := func(listed bool, now int64) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		dates := &tmdb.ReleaseDates{Listed: listed}
		if err := json.Unmarshal([]byte(`{"results":[{"iso_3166_1":"US","release_dates":[{"type":3,"release_date":"2026-11-11T00:00:00Z"}]}]}`), dates); err != nil {
			t.Fatal(err)
		}
		if err := saveHomeReleases(ctx, tx, film, dates, now); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (rows int, listed int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(CASE WHEN kind=7 THEN released_ts END),0) FROM catalog_home_release_dates`).Scan(&rows, &listed); err != nil {
			t.Fatal(err)
		}
		return
	}
	save(false, 1000)
	if rows, listed := read(); rows != 1 || listed != 0 {
		t.Fatalf("%d rows, listed %d before any provider", rows, listed)
	}
	save(true, 2000)
	if rows, listed := read(); rows != 2 || listed != 2000 {
		t.Fatalf("%d rows, listed %d, want 2 and 2000", rows, listed)
	}
	if store.DialectOf(db) == store.SQLite {
		for _, event := range []string{"INSERT", "DELETE"} {
			if _, err := db.ExecContext(ctx, `CREATE TRIGGER no_`+event+` BEFORE `+event+` ON catalog_home_release_dates BEGIN SELECT RAISE(ABORT,'written again'); END`); err != nil {
				t.Fatal(err)
			}
		}
	}
	save(true, 3000)
	save(false, 4000)
	if rows, listed := read(); rows != 2 || listed != 2000 {
		t.Fatalf("%d rows, listed %d, want the same 2 and 2000", rows, listed)
	}
}

// Films known by one name from the same year or one beside it are told to each other.
func TestFilmNamesakes(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	add := func(id int64, title string, year int, popularity float64) core.Title {
		t.Helper()
		film := core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: title, Year: year, Popularity: popularity, Released: time.Date(year, 3, 1, 0, 0, 0, 0, time.UTC)}
		if err := c.UpsertTitle(t.Context(), film, true); err != nil {
			t.Fatal(err)
		}
		return film
	}
	runner := add(1, "Lighthouse", 2026, 30)
	add(2, "LIGHTHOUSE", 2026, 1)
	add(3, "The Lighthouse", 2025, 5)
	add(4, "Lighthouse", 2019, 50)
	add(5, "Lighthouse Up", 2026, 50)
	got, err := c.FilmNamesakes(t.Context(), &runner)
	if err != nil {
		t.Fatal(err)
	}
	var keys []core.RatingKey
	for _, film := range got {
		keys = append(keys, film.Key)
	}
	if want := []core.RatingKey{core.MovieKey(3), core.MovieKey(2)}; !slices.Equal(keys, want) {
		t.Errorf("films of the same name %v, want %v", keys, want)
	}
}

// The question about other films of a name is answered for a remake, too.
func TestOtherFilmNamed(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for id, film := range map[int64]struct {
		title string
		year  int
	}{1: {"The Baker and the Thief", 2026}, 2: {"The Baker and the Thief", 2023}, 3: {"Beneath the Harbour", 2026}} {
		title := core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: film.title, Year: film.year, Released: time.Date(film.year, 3, 1, 0, 0, 0, 0, time.UTC)}
		if err := c.UpsertTitle(t.Context(), title, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		year  int
		other bool
	}{
		{"The Baker and the Thief", 2024, true}, {"The.Baker.and.the.Thief", 2023, true}, {"The Baker and the Thief", 2026, false},
		{"Beneath the Harbour", 2026, true}, {"Beneath the Harbour", 2020, false},
	} {
		if got, err := c.OtherFilmNamed(t.Context(), core.MovieKey(1), tc.name, tc.year, 1); err != nil || got != tc.other {
			t.Errorf("%s %d: %v, %v, want %v", tc.name, tc.year, got, err, tc.other)
		}
	}
	if got, err := c.OtherFilmNamed(t.Context(), core.MovieKey(1), "The Baker and the Thief", 2024, 0); err != nil || got {
		t.Errorf("a film of 2023 counts for exactly 2024: %v, %v", got, err)
	}
	if _, err := c.OtherFilmNamed(t.Context(), core.MovieKey(1), "", 2026, 1); err == nil {
		t.Error("an answer without a name")
	}
}

// A film whose year the catalogue doesn't know can be any film of its name, but it
// isn't one of exactly this year.
func TestOtherFilmWithoutAYear(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertTitle(t.Context(), core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Harbor Restored"}, true); err != nil {
		t.Fatal(err)
	}
	for beside, want := range []bool{false, true} {
		if other, err := c.OtherFilmNamed(t.Context(), core.MovieKey(1), "Harbor Restored", 2026, beside); err != nil || other != want {
			t.Errorf("%d years beside: another film=%v, %v, want %v", beside, other, err, want)
		}
	}
}

// Up to 0.4.1 only a film's home dates were kept. They don't say when a film that was in
// cinemas was first shown.
func TestHomeDateIsNoFirstScreening(t *testing.T) {
	ctx, now := t.Context(), time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	released, premiere, home := now.AddDate(0, 0, -40), now.AddDate(0, 0, -50), now.AddDate(0, 0, 3)
	for id, tc := range map[int64]struct {
		theatrical int
		dates      map[int]time.Time
		want       time.Time
	}{
		1: {1, map[int]time.Time{4: home}, time.Time{}},
		2: {-1, map[int]time.Time{4: home}, time.Time{}},
		3: {0, map[int]time.Time{4: home}, home},
		4: {1, map[int]time.Time{1: premiere, 4: home}, premiere},
		5: {1, map[int]time.Time{3: released, 4: home}, released},
	} {
		key := core.MovieKey(id)
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: "Movie", Year: 2026, Released: released}, true); err != nil {
			t.Fatal(err)
		}
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_home_release(key,checked,earliest_ts,theatrical) VALUES(?,1,?,?)`, int64(key), home.Unix(), tc.theatrical); err != nil {
			t.Fatal(err)
		}
		for kind, day := range tc.dates {
			if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',?,?)`, int64(key), kind, day.Unix()); err != nil {
				t.Fatal(err)
			}
		}
		title, err := c.CachedTitle(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if !title.FirstPublicScreening.Equal(tc.want) {
			t.Errorf("film %d: first shown %v, want %v", id, title.FirstPublicScreening, tc.want)
		}
	}
}
