package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type markedAPI struct{ *universeTMDB }

func (m markedAPI) MovieSummary(ctx context.Context, id int64) (*tmdb.MovieDetails, error) {
	d, err := m.universeTMDB.MovieSummary(ctx, id)
	if err == nil && id == 81 {
		err = json.Unmarshal([]byte(`{"softcore":true,"title":"LarchQuartz"}`), d)
	}
	return d, err
}

func checkMarkedShelf(t *testing.T, c *Catalog, want int) {
	t.Helper()
	ctx := core.WithSearchLocalOnly(t.Context())
	f := core.Filter{Type: core.TypeMovie}
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Limit: 10})
	if err != nil || len(page.Items) != want || page.Total != want {
		t.Errorf("browse: items %d total %d err %v, want %d", len(page.Items), page.Total, err, want)
	}
	if n, err := c.CountLibraryBrowse(ctx, f); err != nil || n != want {
		t.Errorf("count %d err %v want %d", n, err, want)
	}
	rows, err := c.Search(ctx, "LarchQuartz", []core.MediaType{core.TypeMovie}, 10)
	if err != nil || len(rows) != want {
		t.Errorf("search: %d err %v want %d", len(rows), err, want)
	}
	_, err = c.CachedGet(ctx, core.MovieKey(81))
	if want == 0 && !errors.Is(err, core.ErrNotFound) || want == 1 && err != nil {
		t.Errorf("cached get err %v want visibility %d", err, want)
	}
}
func TestEroticExportAndSwitch(t *testing.T) {
	ctx := t.Context()
	u := markedAPI{&universeTMDB{movies: []uMovie{{id: 81, date: "2001-01-01", pop: 11}}}}
	cfg := config.Catalog{MinPopularity: 5}
	c, err := New(store.OpenTest(t), u, cfg, nil, WithExports(u))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pass, err := c.runExportPass(ctx, false)
	if err != nil || len(pass.backlog) != 1 {
		t.Fatalf("export %v %v", pass, err)
	}
	if _, err = c.fillByID(ctx, false, pass.backlog, false, false); err != nil {
		t.Fatal(err)
	}
	c.SetTMDB(nil)
	for _, on := range []bool{false, true, false} {
		cfg.IncludeAdult = on
		c.UpdateConfig(cfg)
		want := 0
		if on {
			want = 1
		}
		checkMarkedShelf(t, c, want)
	}
}
func TestEroticCachedDetailAndExceptions(t *testing.T) {
	for _, tc := range []string{"cached", "local file", "plugin", "owner addition", "manual"} {
		t.Run(tc, func(t *testing.T) {
			c := newChunkTestCatalog(t)
			defer c.Close()
			ctx := t.Context()
			m := tmdb.Movie{ID: 81, Title: "LarchQuartz", ReleaseDate: "2001-01-01", Popularity: 51}
			row := c.movieToTitle(ctx, m)
			if tc == "manual" {
				row.ManualType = "movie"
			}
			if err := c.UpsertDetailedTitle(ctx, row); err != nil {
				t.Fatal(err)
			}
			checkMarkedShelf(t, c, 1)
			switch tc {
			case "manual":
				if _, err := c.db.ExecContext(ctx, "UPDATE catalog_titles SET manual_type='movie' WHERE key=?", row.Key); err != nil {
					t.Fatal(err)
				}
			case "local file":
				keepFile(t, c, row.Key)
			case "owner addition":
				if _, err := c.db.ExecContext(ctx, "INSERT INTO catalog_owner_includes(key,added_at) VALUES (?,1)", row.Key); err != nil {
					t.Fatal(err)
				}
				if err := c.reloadOwnerIncludes(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := json.Unmarshal([]byte(`{"softcore":true}`), &m); err != nil {
				t.Fatal(err)
			}
			title := c.movieDetailsToTitle(ctx, &tmdb.MovieDetails{Movie: m})
			if tc != "manual" {
				if err := c.UpsertDetailedTitle(ctx, title); err != nil {
					t.Fatal(err)
				}
			}
			if tc == "cached" || tc == "plugin" {
				checkMarkedShelf(t, c, 0)
				if tc == "plugin" {
					row.Key = core.PluginKey(81)
					if !c.VisibleForViewer(&core.User{ID: 1, IsOwner: true}, &row) {
						t.Fatal("plugin library hidden")
					}
				}
			} else {
				checkMarkedShelf(t, c, 1)
			}
		})
	}
}
func TestEroticSeriesAndCredits(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	ctx := t.Context()
	show := core.ShowKey(82)
	keys := []core.RatingKey{show, core.SeasonKey(82, 1), core.EpisodeKey(82, 1, 1)}
	for j, k := range keys {
		row := core.Title{Key: k, Type: []core.MediaType{core.TypeShow, core.TypeSeason, core.TypeEpisode}[j], Title: "CedarQuartz", Released: time.Unix(1e9, 0)}
		if j > 0 {
			row.ShowKey = show
			row.Season = 1
			row.Episode = j - 1
		}
		if err := c.UpsertDetailedTitle(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	var r tmdb.MultiResult
	if err := json.Unmarshal([]byte(`{"media_type":"tv","name":"CedarQuartz","id":82,"popularity":25,"softcore":true,"first_air_date":"2001-01-01"}`), &r); err != nil {
		t.Fatal(err)
	}
	if !c.tvToTitle(ctx, r.AsTV()).Adult {
		t.Error("series mark lost")
	}
	written(t, c)
	for _, on := range []bool{false, true, false} {
		c.UpdateConfig(config.Catalog{IncludeAdult: on})
		for _, key := range keys {
			row, err := c.CachedTitle(ctx, key)
			if err != nil || row.Adult == on {
				t.Errorf("key %d on %t err %v", key, on, err)
			}
		}
		rows, _ := c.selectPersonWorks(ctx, &tmdb.PersonCombinedCredits{Cast: []tmdb.PersonCredit{{MultiResult: r}}})
		if (len(rows) > 0) != on {
			t.Errorf("credits %d on %t", len(rows), on)
		}
	}
}

func TestEroticOldCardAndReload(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	key := core.MovieKey(81)
	row := core.Title{Key: key, Type: core.TypeMovie, Title: "LarchQuartz", Released: time.Unix(1e9, 0)}
	yes, no := true, false
	for i, on := range []bool{true, false, true, false} {
		c, err := New(db, nil, config.Catalog{IncludeAdult: on}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := c.UpsertDetailedTitle(ctx, row); err != nil {
				t.Fatal(err)
			}
			c.TMDBHidden(ctx, key, false, &yes)
		}
		if c.TMDBHidden(ctx, key, false, nil) == on || c.VisibleForViewer(nil, &row) != on || (len(c.FilterVisibility(ctx, []core.Title{row})) == 1) != on {
			t.Errorf("old card visible on %v", on)
		}
		if on {
			checkMarkedShelf(t, c, 1)
		} else {
			checkMarkedShelf(t, c, 0)
		}
		if i == 3 {
			if c.TMDBHidden(ctx, key, false, &no) {
				t.Fatal("explicit correction ignored")
			}
			c.UpdateConfig(config.Catalog{IncludeAdult: true})
			if !c.TMDBHidden(ctx, key, true, &yes) {
				t.Fatal("hard adult shown")
			}
			written(t, c)
			checkMarkedShelf(t, c, 0)
		}
		c.Close()
	}
}

func TestEroticOwnerAddsThenRemoves(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	defer c.Close()
	yes := true
	row := c.movieToTitle(ctx, tmdb.Movie{ID: 81, Title: "LarchQuartz", ReleaseDate: "2001-01-01", Popularity: 51, Softcore: &yes})
	if err := c.UpsertDetailedTitle(ctx, row); err != nil {
		t.Fatal(err)
	}
	if _, err := c.IncludeTitle(ctx, row.Key); err != nil {
		t.Fatal(err)
	}
	looked(c)
	checkMarkedShelf(t, c, 1)
	if _, err := c.RemoveInclude(ctx, row.Key); err != nil {
		t.Fatal(err)
	}
	looked(c)
	checkMarkedShelf(t, c, 0)
}

func TestEroticAgeLimitUnchanged(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	defer c.Close()
	yes := true
	row := c.movieToTitle(ctx, tmdb.Movie{ID: 81, Title: "LarchQuartz", ReleaseDate: "2001-01-01", Popularity: 51, Softcore: &yes})
	if err := c.UpsertDetailedTitle(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := c.storeRating(ctx, row.Key, false, "", "", "", nil, true); err != nil {
		t.Fatal(err)
	}
	c.UpdateConfig(config.Catalog{IncludeAdult: true})
	title, err := c.CachedGet(ctx, row.Key)
	if err != nil || title.EnforcementRating != "" {
		t.Fatalf("softcore became an age limit %v %v", title, err)
	}
}

func TestEroticSearchTail(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	tail, err := buildTailIndex(gzLines(t, `{"id":81,"original_title":"LarchQuartz","popularity":1}`), gzLines(t), (&namesBuilder{}).build(), nil)
	if err != nil {
		t.Fatal(err)
	}
	c.setTailIndex(tail)
	yes := true
	c.TMDBHidden(t.Context(), core.MovieKey(81), false, &yes)
	for _, on := range []bool{false, true, false} {
		c.UpdateConfig(config.Catalog{IncludeAdult: on})
		hits, _ := c.searchTail(parseSearchQuery("LarchQuartz"), true, false, 10)
		_, ok := c.tailEntry(core.MovieKey(81))
		if (len(hits) > 0) != on || ok != on {
			t.Errorf("tail hit when switch %v: %d %v", on, len(hits), ok)
		}
	}
}

func TestEroticExportThenDetailPreservesProgress(t *testing.T) {
	ctx := t.Context()
	u := &universeTMDB{movies: []uMovie{{id: 81, date: "2001-01-01", pop: 11}}}
	db := store.OpenTest(t)
	cfg := config.Catalog{MinPopularity: 5}
	c, err := New(db, u, cfg, nil, WithExports(u))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pass, err := c.runExportPass(ctx, false)
	if err != nil || len(pass.backlog) != 1 {
		t.Fatalf("export %v %v", pass, err)
	}
	if _, err = c.fillByID(ctx, false, pass.backlog, false, false); err != nil {
		t.Fatal(err)
	}
	k := core.MovieKey(81)
	if _, err := c.CachedGet(ctx, k); err != nil {
		t.Fatal(err)
	}
	s := state.New(db, state.Options{})
	if err := s.LegacyProgress(ctx, 1, k, 7*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := s.Scrobble(ctx, 2, k); err != nil {
		t.Fatal(err)
	}
	d, err := (markedAPI{u}).MovieSummary(ctx, 81)
	if err != nil {
		t.Fatal(err)
	}
	detail := c.movieDetailsToTitle(ctx, d)
	if err := c.UpsertDetailedTitle(ctx, detail); err != nil {
		t.Fatal(err)
	}
	c.SetTMDB(nil)
	checkMarkedShelf(t, c, 0)
	if _, err := c.PostPlayTitle(ctx, k); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("post-play err %v", err)
	}
	cfg.IncludeAdult = true
	c.UpdateConfig(cfg)
	checkMarkedShelf(t, c, 1)
	if resume, err := s.Get(ctx, 1, k); err != nil || resume.ViewOffset != 7*time.Minute {
		t.Fatalf("resume %v %v", resume, err)
	}
	if watched, err := s.Get(ctx, 2, k); err != nil || watched.ViewCount != 1 {
		t.Fatalf("history %v %v", watched, err)
	}
}

// Search holds its own index of titles. A film shown again is in it at once,
// also when its row is restored by the flush of a mark that was still waiting.
func TestEroticFilmShownAgainIsFoundAtOnce(t *testing.T) {
	for _, how := range []string{"TMDB takes the mark back", "switched on"} {
		t.Run(how, func(t *testing.T) {
			ctx := t.Context()
			c := newChunkTestCatalog(t)
			defer c.Close()
			film := softFilm(t, c, 81)
			yes, no := true, false
			c.TMDBHidden(ctx, film.Key, false, &yes)
			written(t, c)
			checkMarkedShelf(t, c, 0)
			settled(c) // the search index is built without the film
			if how == "switched on" {
				c.unwrittenMu.Lock()
				c.wait(film.Key, true, false)
				c.unwrittenMu.Unlock()
				cfg := c.config()
				cfg.IncludeAdult = true
				c.UpdateConfig(cfg)
			} else {
				c.TMDBHidden(ctx, film.Key, false, &no)
				written(t, c)
			}
			checkMarkedShelf(t, c, 1)
		})
	}
}

// A file somebody keeps stays visible with the switch off, to every viewer, and
// the title is hidden again once the file is gone.
func TestEroticKeptFile(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	defer c.Close()
	key := core.MovieKey(81)
	if err := c.UpsertDetailedTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, Title: "LarchQuartz", Released: time.Unix(1e9, 0), Popularity: 51}); err != nil {
		t.Fatal(err)
	}
	yes := true
	c.TMDBHidden(ctx, key, false, &yes)
	written(t, c)
	checkMarkedShelf(t, c, 0)
	keepFile(t, c, key)
	if err := c.RefreshLibraryMembership(ctx, core.LocalCatalogueSource(core.LibraryMovies)); err != nil {
		t.Fatal(err)
	}
	looked(c)
	checkMarkedShelf(t, c, 1)
	family := core.User{ID: 2}
	if _, err := c.CachedGet(core.WithCatalogViewer(ctx, &family), key); err != nil {
		t.Fatalf("family viewer: %v", err)
	}
	if _, err := c.db.ExecContext(ctx, "DELETE FROM local_files"); err != nil {
		t.Fatal(err)
	}
	if err := c.RefreshLibraryMembership(ctx, core.LocalCatalogueSource(core.LibraryMovies)); err != nil {
		t.Fatal(err)
	}
	looked(c)
	checkMarkedShelf(t, c, 0)
}

// written stores the marks that wait behind an answer, as the queue does.
func written(t *testing.T, c *Catalog) {
	t.Helper()
	if err := c.flushMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// keepFile gives key a matched own file in the Movies library.
func keepFile(t *testing.T, c *Catalog, key core.RatingKey) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO libraries(id,key,name,source,media_type,created_at,updated_at) VALUES(1,'films','Films','local','movie',1,1)`,
		`INSERT INTO local_roots(id,library_id,path,created_at,updated_at) VALUES(1,1,'/films',1,1)`,
		`INSERT INTO local_files(id,root_id,relpath,match_state,title_key,created_at,updated_at) VALUES(1,1,'film','matched',` + strconv.FormatInt(int64(key), 10) + `,1,1)`,
	} {
		if _, err := c.db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
}

// softcoreWalk answers as TMDB does: a softcore film only when it was asked for.
type softcoreWalk struct{ *universeTMDB }

func (w softcoreWalk) DiscoverMovies(ctx context.Context, p tmdb.DiscoverParams) (*tmdb.Paged[tmdb.Movie], error) {
	res, err := w.universeTMDB.DiscoverMovies(ctx, p)
	if err != nil {
		return nil, err
	}
	yes := true
	if !p.IncludeSoftcore {
		res.Results = nil
	}
	for i := range res.Results {
		res.Results[i].Softcore = &yes
	}
	return res, nil
}

// A title stored before the upgrade is hidden once the vote walk reads it
// again, with the switch off.
func TestEroticVoteWalkMarksStoredTitles(t *testing.T) {
	ctx := t.Context()
	u := softcoreWalk{&universeTMDB{movies: []uMovie{{id: 81, date: "2001-01-01", pop: 11, votes: 500}}}}
	c, err := New(store.OpenTest(t), u, config.Catalog{MinPopularity: 5, MinVotes: 100}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.UpsertDetailedTitle(ctx, core.Title{Key: core.MovieKey(81), Type: core.TypeMovie, Title: "LarchQuartz", Released: time.Unix(1e9, 0), Popularity: 11}); err != nil {
		t.Fatal(err)
	}
	if err := c.walkDiscover(ctx, c.voteWalk(false), newSyncWriter(c)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CachedGet(ctx, core.MovieKey(81)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("still shown: %v", err)
	}
}

// A page of new marks is written with the rows it is about, and drops the
// cached lists no more often for it: the first walk marks titles by the
// thousand.
func TestEroticPageOfNewMarks(t *testing.T) {
	ctx := tmdb.Background(t.Context()) // as a walk
	c := newChunkTestCatalog(t)
	defer c.Close()
	// stored writes a page of 20 and answers how often the lists were dropped
	// and in how many write transactions. A slow machine cuts a page into more
	// of them, and each drops the lists as it commits.
	stored := func(first int64, soft bool) (drops, writes int64) {
		titles := make([]core.Title, 20)
		for i := range titles {
			titles[i] = c.movieToTitle(ctx, tmdb.Movie{ID: first + int64(i), Title: "LarchQuartz", ReleaseDate: "2001-01-01", Softcore: &soft})
		}
		counted, stats := store.WithQueryStats(ctx)
		before := c.writeGen.Load()
		if err := c.upsertSummaries(counted, titles, false); err != nil {
			t.Fatal(err)
		}
		return int64(c.writeGen.Load() - before), stats.WriteTransactions()
	}
	stored(900, false)
	if drops, writes := stored(950, true); drops > writes {
		t.Errorf("new hidden titles dropped the lists %d times in %d writes", drops, writes)
	}
	// Hiding stored titles drops them once more for each write, not for each
	// title.
	stored(900, false)
	if drops, writes := stored(900, true); drops > 2*writes {
		t.Errorf("hiding stored titles dropped the lists %d times in %d writes", drops, writes)
	}
	// Nothing is left for a second transaction.
	if len(c.unwritten) != 0 {
		t.Errorf("%d marks not written with their rows", len(c.unwritten))
	}
	var marks, hidden int
	if err := c.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM catalog_meta WHERE k LIKE 'tmdb-mark/%'),(SELECT COUNT(*) FROM catalog_titles WHERE adult=1)`).Scan(&marks, &hidden); err != nil || marks != 40 || hidden != 40 {
		t.Fatalf("marks %d hidden %d err %v", marks, hidden, err)
	}
}

func TestEroticMarkDoesNotWaitForWriter(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES('held','1')`); err != nil {
		t.Fatal(err)
	}
	answered := make(chan bool, 1)
	go func() {
		yes := true
		answered <- c.TMDBHidden(ctx, core.MovieKey(81), false, &yes)
	}()
	select {
	case hidden := <-answered:
		if !hidden {
			t.Error("shown with the switch off")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the answer waited for the writer")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := c.flushMarks(ctx); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := db.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, "tmdb-mark/"+strconv.FormatInt(int64(core.MovieKey(81)), 10)).Scan(&raw); err != nil || raw != "softcore" {
		t.Fatalf("stored %q err %v", raw, err)
	}
}

// An own file can be matched before its title's row is stored: it is shown all
// the same.
func TestEroticNewOwnFile(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	defer c.Close()
	key := core.MovieKey(81)
	keepFile(t, c, key)
	yes := true
	title := c.movieToTitle(ctx, tmdb.Movie{ID: 81, Title: "LarchQuartz", ReleaseDate: "2001-01-01", Softcore: &yes, Popularity: 51})
	if err := c.upsertSummaries(ctx, []core.Title{title}, false); err != nil {
		t.Fatal(err)
	}
	checkMarkedShelf(t, c, 1)
}

// softcoreSearch finds one softcore film.
type softcoreSearch struct{ *universeTMDB }

func (softcoreSearch) SearchMovies(context.Context, string, int) (*tmdb.Paged[tmdb.Movie], error) {
	yes := true
	return &tmdb.Paged[tmdb.Movie]{Page: 1, TotalPages: 1, Results: []tmdb.Movie{{ID: 81, Title: "LarchQuartz", ReleaseDate: "2001-01-01", Softcore: &yes}}}, nil
}

// TMDB answers a viewer's search with softcore films: the switch decides.
func TestEroticViewerSearch(t *testing.T) {
	ctx := t.Context()
	for _, on := range []bool{false, true} {
		c, err := New(store.OpenTest(t), softcoreSearch{&universeTMDB{}}, config.Catalog{IncludeAdult: on}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		hits, err := c.fetchTitleSearch(ctx, "LarchQuartz", true, false, 10, 1)
		if err != nil || (len(hits) == 1) != on {
			t.Errorf("switch %t: %d hits err %v", on, len(hits), err)
		}
	}
}

// settled waits for the marks written behind an answer.
func settled(c *Catalog) {
	if idle := c.BackgroundIdle(); idle != nil {
		<-idle
	}
}

func hiddenRows(t *testing.T, c *Catalog, where string, key core.RatingKey) (rows, hidden int) {
	t.Helper()
	if err := c.db.QueryRowContext(t.Context(), `SELECT COUNT(*),COALESCE(SUM(adult),0) FROM catalog_titles WHERE `+where+`=?`, key).Scan(&rows, &hidden); err != nil {
		t.Fatal(err)
	}
	return rows, hidden
}

func softFilm(t *testing.T, c *Catalog, id int64) core.Title {
	t.Helper()
	row := core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: "LarchQuartz", Released: time.Unix(1e9, 0)}
	if err := c.UpsertDetailedTitle(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	return row
}

func said(t *testing.T, c *Catalog, key core.RatingKey, soft bool) {
	t.Helper()
	c.TMDBHidden(tmdb.Background(t.Context()), key, false, &soft)
}

// Browse reads stored rows, so a mark a viewer's request brings is written at
// once and not with the queue.
func TestEroticViewerRequestSettlesStoredRow(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	row, yes := softFilm(t, c, 81), true
	c.TMDBHidden(t.Context(), row.Key, false, &yes)
	settled(c)
	if _, hidden := hiddenRows(t, c, "key", row.Key); hidden != 1 {
		t.Fatal("Browse still lists it")
	}
}

// A correction holds against what was on its way before it: an earlier
// commit that reports late, and a summary queued with the old answer.
func TestEroticCorrectionHolds(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	defer c.Close()
	row := softFilm(t, c, 81)
	said(t, c, row.Key, true)
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	late, err := c.storeMarks(ctx, tx, []core.RatingKey{row.Key})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	said(t, c, row.Key, false)
	written(t, c)
	late()
	written(t, c)
	stale := row
	stale.Adult = true
	if err := c.UpsertDetailedTitle(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if _, hidden := hiddenRows(t, c, "key", row.Key); hidden != 0 || c.mark(row.Key).raw != "" {
		t.Fatalf("hidden again: %d %+v", hidden, c.mark(row.Key))
	}
}

// Another metadata provider knows nothing of TMDB's mark: its refresh and its
// episodes leave a hidden title hidden.
func TestEroticOtherProviderRows(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	defer c.Close()
	film := softFilm(t, c, 81)
	show := core.Title{Key: core.ShowKey(82), Type: core.TypeShow, Title: "CedarQuartz", IDs: core.IDs{TMDB: 82, TVDB: 300}, Released: time.Unix(1e9, 0)}
	if err := c.UpsertDetailedTitle(ctx, show); err != nil {
		t.Fatal(err)
	}
	said(t, c, film.Key, true)
	said(t, c, show.Key, true)
	written(t, c)
	refreshed := film
	if err := c.storeSourceDetails(ctx, &refreshed, core.MetadataTVDB, true); err != nil {
		t.Fatal(err)
	}
	if _, hidden := hiddenRows(t, c, "key", film.Key); hidden != 1 {
		t.Error("another provider's refresh showed the film")
	}
	order := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	if err := c.storeOrderManifest(ctx, &show, order, []core.SeasonSummary{{Season: 1, EpisodeCount: 1}}); err != nil {
		t.Fatal(err)
	}
	seasons, _, err := c.orderManifest(ctx, show.Key, order)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.storeOrderSeason(ctx, &show, order, seasons[0], []core.EpisodeDetail{{
		Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "82:1:1"}, Season: 1, Episode: 1, Title: "One", AirDate: "2020-01-01",
	}}); err != nil {
		t.Fatal(err)
	}
	if rows, hidden := hiddenRows(t, c, "show_key", show.Key); rows == 0 || hidden != rows {
		t.Errorf("%d of %d rows of the hidden show are hidden", hidden, rows)
	}
}

func keepTitle(t *testing.T, c *Catalog, id int, key core.RatingKey) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO keep_titles(id,title_key,created_at,updated_at) VALUES(?,?,1,1)`,
		`INSERT INTO keep_reasons(keep_id,reason,created_at) SELECT id,'request',1 FROM keep_titles WHERE id=? AND title_key=?`,
	} {
		if _, err := c.db.ExecContext(t.Context(), q, id, key); err != nil {
			t.Fatal(err)
		}
	}
}

// What Keep has is kept, the show of a kept episode with it. A title Keep comes
// to have is shown, and one it gives up is hidden again.
func TestEroticKeptInKeep(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	film, later := softFilm(t, c, 81), softFilm(t, c, 83)
	show := core.ShowKey(82)
	episode := core.Title{Key: core.EpisodeKey(82, 1, 1), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, Title: "One", Released: time.Unix(1e9, 0)}
	for _, row := range []core.Title{{Key: show, Type: core.TypeShow, Title: "CedarQuartz", Released: time.Unix(1e9, 0)}, episode} {
		if err := c.UpsertDetailedTitle(t.Context(), row); err != nil {
			t.Fatal(err)
		}
	}
	keepTitle(t, c, 1, film.Key)
	keepTitle(t, c, 2, episode.Key)
	for _, key := range []core.RatingKey{film.Key, show, later.Key} {
		said(t, c, key, true)
	}
	written(t, c)
	for _, key := range []core.RatingKey{film.Key, show} {
		if _, hidden := hiddenRows(t, c, "key", key); hidden != 0 {
			t.Errorf("%s is in Keep and hidden", key)
		}
	}
	keepTitle(t, c, 3, later.Key)
	c.KeptChanged()
	looked(c)
	if _, hidden := hiddenRows(t, c, "key", later.Key); hidden != 0 {
		t.Error("stayed hidden after Keep took it")
	}
	if _, err := c.db.ExecContext(t.Context(), `DELETE FROM keep_titles WHERE id=3`); err != nil {
		t.Fatal(err)
	}
	c.KeptChanged()
	looked(c)
	if _, hidden := hiddenRows(t, c, "key", later.Key); hidden != 1 {
		t.Error("still shown after Keep gave it up")
	}
}

// Keep's import from Sonarr reads and loads the episodes of a hidden show.
func TestEroticKeepImportReadsHiddenShow(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	c.MetadataSources().Register(silentSource{t: t})
	ctx, show := t.Context(), core.ShowKey(70)
	listShow(t, c, core.Title{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 70}, Title: "Harbour Lane"},
		core.Title{Key: core.SeasonKey(70, 1), Type: core.TypeSeason, ShowKey: show, Season: 1, LeafCount: 1, ChildCount: 1},
		core.Title{Key: core.EpisodeKey(70, 1, 1), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, Released: metadataDate("2025-01-02")})
	said(t, c, show, true)
	written(t, c)
	if _, err := c.StoredEpisodeList(ctx, show); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("a viewer got the hidden show: %v", err)
	}
	l, err := c.StoredEpisodeList(Keeping(ctx), show)
	if err != nil || len(l.Episodes) != 1 {
		t.Fatalf("the import got %d episodes, %v", len(l.Episodes), err)
	}
	if _, err := c.LoadSeasons(Keeping(ctx), show, []int{1}); err != nil {
		t.Fatal(err)
	}
}

// looked waits for the look at the marks that a change of who keeps what asks
// for, and lets the next one start at once.
func looked(c *Catalog) {
	settled(c)
	c.keptMu.Lock()
	c.keptDue, c.keptLooked = false, time.Time{}
	c.keptMu.Unlock()
}

// during runs f when a database call first looks at the context: in the middle
// of whatever the call belongs to.
type during struct {
	context.Context
	once *sync.Once
	f    func()
}

func (d during) Done() <-chan struct{} {
	d.once.Do(d.f)
	return d.Context.Done()
}

func switchedOn(t *testing.T) *Catalog {
	t.Helper()
	db, err := store.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c, err := New(db, nil, config.Catalog{IncludeAdult: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func stillAdult(t *testing.T, c *Catalog, key core.RatingKey) {
	t.Helper()
	written(t, c)
	if err := c.reloadMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, hidden := hiddenRows(t, c, "key", key); hidden != 1 || c.mark(key).raw != "adult" {
		t.Fatalf("porn shown: %d %+v", hidden, c.mark(key))
	}
}

// heardAdult publishes an adult answer as TMDBHidden does, without reading:
// database/sql holds its pool's lock while it looks at a context.
func heardAdult(c *Catalog, key core.RatingKey) {
	c.unwrittenMu.Lock()
	defer c.unwrittenMu.Unlock()
	c.wait(key, false, true)
	c.marks.Store(key, tmdbMark{"adult", true})
}

// A softer answer that was asked before TMDB said adult again is dropped, with
// the switch on and off.
func TestEroticOldAnswerKeepsAdult(t *testing.T) {
	for _, on := range []bool{true, false} {
		c := switchedOn(t)
		c.UpdateConfig(config.Catalog{IncludeAdult: on})
		row, yes, no := softFilm(t, c, 81), true, false
		adult := func() { c.TMDBHidden(tmdb.Background(t.Context()), row.Key, true, &no) }
		adult()
		for _, soft := range []*bool{&yes, &no} {
			ctx := during{tmdb.Background(t.Context()), new(sync.Once), adult}
			if !c.TMDBHidden(ctx, row.Key, false, soft) {
				t.Errorf("switch %t, softcore %t: answered shown", on, *soft)
			}
		}
		stillAdult(t, c, row.Key)
	}
}

// Only what TMDB says writes the stored mark: a server that still knows the
// older word settles by what is stored.
func TestEroticOtherServersWord(t *testing.T) {
	c := switchedOn(t)
	other, err := New(c.db, nil, config.Catalog{IncludeAdult: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	row, no := softFilm(t, c, 81), false
	said(t, c, row.Key, true)
	written(t, c)
	said(t, other, row.Key, true)
	written(t, other)
	c.TMDBHidden(tmdb.Background(t.Context()), row.Key, true, &no)
	written(t, c)
	// A row write of the other server runs beside a flush of its own.
	wrote := other.writingRows()
	written(t, other)
	wrote(row.Key)
	written(t, other)
	if err := other.UpsertDetailedTitle(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	stillAdult(t, c, row.Key)
	stillAdult(t, other, row.Key)
}

// An adult answer that arrives while a writer stores the softcore one is
// written after it.
func TestEroticAnswerDuringWrite(t *testing.T) {
	c := switchedOn(t)
	row := softFilm(t, c, 81)
	said(t, c, row.Key, true)
	tx, err := c.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx := during{t.Context(), new(sync.Once), func() { heardAdult(c, row.Key) }}
	done, err := c.storeMarks(ctx, tx, []core.RatingKey{row.Key})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	done()
	stillAdult(t, c, row.Key)
}

// A hidden show that Keep has come to have opens cold as a kept one.
func TestEroticKeptShowOpensCold(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	show := core.Title{Key: core.ShowKey(82), Type: core.TypeShow, Title: "CedarQuartz", Released: time.Unix(1e9, 0)}
	said(t, c, show.Key, true)
	keepTitle(t, c, 1, show.Key)
	fetched := show
	fetched.Adult = true // as TMDB's answer had it, before Keep had the show
	if err := c.writeLocalPage(t.Context(), []upsertItem{{t: fetched, o: upsertOpts{detail: true, browsable: true}}}, true); err != nil {
		t.Fatal(err)
	}
	if got, err := c.CachedGet(t.Context(), show.Key); err != nil || got.Adult {
		t.Fatalf("the kept show is hidden: %v %v", got, err)
	}
}

// Neither a save nor a row write waits for a look at the marks that is under
// way, and what the save kept shows once it has run.
func TestEroticSaveDoesNotWaitForSettle(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	defer c.Close()
	film := softFilm(t, c, 81)
	said(t, c, film.Key, true)
	written(t, c)
	c.markMu.Lock()
	saved := make(chan error, 1)
	go func() {
		err := c.AttachManualSources(ctx, map[core.RatingKey]core.ManualTitleSource{film.Key: {Plugin: "p", Kind: "k", Ref: "r"}})
		saved <- errors.Join(err, c.UpsertDetailedTitle(ctx, film))
	}()
	select {
	case err := <-saved:
		c.markMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the save waited")
	}
	settled(c)
	if _, hidden := hiddenRows(t, c, "key", film.Key); hidden != 0 {
		t.Fatal("the saved title stayed hidden")
	}
}

// The owner's accepted match counts also when the request that made it is gone.
func TestEroticChoiceReadAfterRequest(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	key := core.MovieKey(81)
	if _, err := c.db.ExecContext(t.Context(), `INSERT INTO catalog_owner_includes(key,added_at) VALUES(?,1)`, key); err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.OwnerChose(gone, key); err != nil || !c.isOwnerIncluded(key) {
		t.Fatalf("the choice was not read: %v", err)
	}
}

func storedMark(t *testing.T, c *Catalog, key core.RatingKey) (raw string) {
	t.Helper()
	err := c.db.QueryRowContext(t.Context(), `SELECT v FROM catalog_meta WHERE k=?`, "tmdb-mark/"+strconv.FormatInt(int64(key), 10)).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return raw
}

// A softer answer a server still has queued does not weaken the adult mark
// another server has stored since.
func TestEroticQueuedAnswerKeepsAdult(t *testing.T) {
	for _, soft := range []bool{true, false} {
		c := switchedOn(t)
		other, err := New(c.db, nil, config.Catalog{IncludeAdult: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		row, no := softFilm(t, c, 81), false
		if !soft { // a correction of softcore, which this server knew
			said(t, other, row.Key, true)
			written(t, other)
		}
		said(t, other, row.Key, soft)
		c.TMDBHidden(tmdb.Background(t.Context()), row.Key, true, &no)
		written(t, c)
		stillAdult(t, other, row.Key)
		if got := storedMark(t, c, row.Key); got != "adult" {
			t.Fatalf("stored %q", got)
		}
	}
}

// A correction of an adult mark the server knew goes through.
func TestEroticAdultCorrected(t *testing.T) {
	for _, soft := range []bool{true, false} {
		c := switchedOn(t)
		row, no := softFilm(t, c, 81), false
		c.TMDBHidden(tmdb.Background(t.Context()), row.Key, true, &no)
		written(t, c)
		said(t, c, row.Key, soft)
		written(t, c)
		want := ""
		if soft {
			want = "softcore"
		}
		if _, hidden := hiddenRows(t, c, "key", row.Key); hidden != 0 || storedMark(t, c, row.Key) != want || c.mark(row.Key).raw != want {
			t.Errorf("softcore %t: hidden %d stored %q", soft, hidden, storedMark(t, c, row.Key))
		}
	}
}

// A flush that PostgreSQL lets another answer overtake, between taking up its
// softcore entry and writing it, leaves the adult mark stored.
func TestEroticOvertakenFlushKeepsAdult(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("SQLite has one writer")
	}
	c.UpdateConfig(config.Catalog{IncludeAdult: true})
	row, no := softFilm(t, c, 81), false
	said(t, c, row.Key, true)
	tx, err := c.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx := during{t.Context(), new(sync.Once), func() {
		c.TMDBHidden(tmdb.Background(t.Context()), row.Key, true, &no)
		written(t, c)
	}}
	done, err := c.storeMarks(ctx, tx, []core.RatingKey{row.Key})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	done()
	stillAdult(t, c, row.Key)
	if got := storedMark(t, c, row.Key); got != "adult" {
		t.Fatalf("stored %q", got)
	}
}
