package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
)

// keptWorld is an app with a kept list whose rows the test writes: what a row says is
// tested where the list is made.
type keptWorld struct {
	*App
	t *testing.T
	h http.Handler
}

func newKeptWorld(t *testing.T, catCfg config.Catalog) *keptWorld {
	t.Helper()
	a, c := newIPTVLibraryTestApp(t, catCfg)
	a.keepRunner.Store = keep.NewStore(a.db, nil)
	a.cluster = cluster.NewSolo(cluster.Local{}, a.log)
	w := &keptWorld{App: a, t: t, h: c.handler()}
	w.switchKeep(true)
	w.exec(`UPDATE keep_list_reads SET done=asked`)
	return w
}

func (w *keptWorld) switchKeep(on bool) {
	w.t.Helper()
	if err := w.cfg.Update(func(c *config.Config) error { c.Keep.Enabled = on; return nil }); err != nil {
		w.t.Fatal(err)
	}
}

func (w *keptWorld) exec(q string, args ...any) {
	w.t.Helper()
	if _, err := w.db.ExecContext(w.t.Context(), q, args...); err != nil {
		w.t.Fatal(err)
	}
}

// keep has a person keep a title, a show with key.Kind() of one, and says whether a
// copy of it is here.
func (w *keptWorld) keep(key core.RatingKey, here bool) {
	w.t.Helper()
	scope, state, status := "title", "not-held/looking", keep.StatusLooking
	if here {
		state, status = "ready", keep.StatusReady
	}
	if key.Kind() == core.KindShow {
		scope, state = "show", fmt.Sprintf("show %d/9 0", store.BoolInt(here))
	}
	w.exec(`INSERT INTO keep_titles(title_key,scope,profile,created_at,updated_at) VALUES(?,?,'HD',0,0)`, key, scope)
	w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT id,'owner','1',0 FROM keep_titles WHERE title_key=?`, key)
	w.exec(`INSERT INTO keep_list(keep_id,state,status) SELECT id,CAST(? AS TEXT),CAST(? AS BIGINT) FROM keep_titles WHERE title_key=?`, state, status, key)
}

func (w *keptWorld) copyWent(key core.RatingKey) {
	w.exec(`UPDATE keep_list SET state='not-held/looking',status=? WHERE keep_id=(SELECT id FROM keep_titles WHERE title_key=?)`, keep.StatusLooking, key)
}

func (w *keptWorld) sync() {
	w.t.Helper()
	if err := w.syncKeptLibraries(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
}

// title stores a title of the catalogue that came out days ago, in a cinema if a film.
func (w *keptWorld) title(key core.RatingKey, days int, genres ...string) core.Title {
	w.t.Helper()
	x := core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: key.TMDB()}, Title: "Film " + strconv.FormatInt(key.TMDB(), 10), Genres: genres, ContentRating: "R", HomeReleaseChecked: true,
		Released: time.Now().AddDate(0, 0, -days)}
	switch key.Kind() {
	case core.KindShow:
		x.Type, x.Title = core.TypeShow, "Show "+strconv.FormatInt(key.TMDB(), 10)
	case core.KindEpisode:
		x.Type, x.ShowKey, x.Season, x.Episode, x.IDs = core.TypeEpisode, core.ShowKey(key.TMDB()), key.Season(), key.Episode(), core.IDs{}
	}
	if err := w.catalog.UpsertDetailedTitle(w.t.Context(), x); err != nil {
		w.t.Fatal(err)
	}
	w.exec(`UPDATE catalog_titles SET detail=1,detail_at=? WHERE key=?`, time.Now().Unix(), key)
	return x
}

func (w *keptWorld) library(name string, typ core.MediaType, sources ...string) core.Library {
	w.t.Helper()
	rec := callLibraryAPI(w.t, w.h, http.MethodPost, "/", map[string]any{"name": name, "mediaType": typ, "sources": sources}, http.StatusCreated)
	var made struct{ ID core.LibraryID }
	if err := json.Unmarshal(rec.Body.Bytes(), &made); err != nil {
		w.t.Fatal(err)
	}
	if err := w.syncKeptLibraries(w.t.Context()); err != nil && !errors.Is(err, keep.ErrPending) { // the leader's part
		w.t.Fatal(err)
	}
	return w.libraryNow(made.ID)
}

func (w *keptWorld) libraryNow(id core.LibraryID) core.Library {
	w.t.Helper()
	lib, err := w.libraries.Get(w.t.Context(), id)
	if err != nil {
		w.t.Fatal(err)
	}
	return lib
}

func (w *keptWorld) shown(ctx context.Context, lib core.Library, f core.Filter) []core.RatingKey {
	w.t.Helper()
	return w.browse(ctx, libraryScopeFilter(lib, f))
}

func (w *keptWorld) browse(ctx context.Context, filter core.Filter) (keys []core.RatingKey) {
	w.t.Helper()
	page, err := w.catalog.Browse(ctx, core.BrowseQuery{Filter: filter, Limit: 50})
	if err != nil {
		w.t.Fatal(err)
	}
	for _, item := range page.Items {
		keys = append(keys, item.Key)
	}
	slices.Sort(keys)
	return keys
}

func (w *keptWorld) members(source string) (keys []core.RatingKey) {
	w.t.Helper()
	of, err := w.sourceMembers(w.t.Context(), source)
	if err != nil {
		w.t.Fatal(err)
	}
	for key := range of {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func wantKeys(t *testing.T, what string, got []core.RatingKey, want ...core.RatingKey) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}

// The members are a copy of what Keep says: made when the library is, made again from
// nothing, and not touched where nothing changed.
func TestKeptLibraryIsAView(t *testing.T) {
	w := newKeptWorld(t, config.Catalog{})
	one, two, three, show := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.ShowKey(4)
	for _, key := range []core.RatingKey{one, two, three, show} {
		w.title(key, 900)
	}
	w.keep(one, true)
	w.keep(two, false)
	w.keep(show, true)
	w.sync()
	if n := len(w.members(core.KeptMovies)) + len(w.members(core.KeptShowsHere)); n != 0 {
		t.Fatalf("%d members without a library", n)
	}
	all, here := w.library("Kept", core.TypeMovie, core.KeptMovies), w.library("Here", core.TypeMovie, core.KeptMoviesHere)
	shows := w.library("Shows", core.TypeShow, core.KeptShowsHere)
	exact := func(when string) {
		t.Helper()
		wantKeys(t, when+", all that is kept", w.shown(t.Context(), all, core.Filter{}), one, two)
		wantKeys(t, when+", what is here", w.shown(t.Context(), here, core.Filter{}), one)
		wantKeys(t, when+", shows", w.shown(t.Context(), shows, core.Filter{}), show)
	}
	exact("made")
	changes := func() (out []int64) {
		t.Helper()
		for _, id := range []string{core.KeptMovies, core.KeptMoviesHere, core.KeptShowsHere} {
			n, err := memberGeneration(t.Context(), w.db, id)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, n)
		}
		return out
	}
	state := func() (out []string) {
		t.Helper()
		for _, id := range []string{core.KeptMovies, core.KeptMoviesHere, core.KeptShowsHere} {
			var refreshed, count int64
			var trouble string
			if err := w.db.QueryRowContext(t.Context(), `SELECT refreshed,item_count,last_error FROM libraries_catalogue_state WHERE source_id=?`, id).Scan(&refreshed, &count, &trouble); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(refreshed, count, trouble))
		}
		return out
	}
	w.exec(`UPDATE libraries_catalogue_state SET refreshed=1`) // long ago
	made, said := changes(), state()
	w.sync()
	if !slices.Equal(changes(), made) || !slices.Equal(state(), said) {
		t.Errorf("written though nothing changed: %v, %v", said, state())
	}
	w.exec(`UPDATE libraries_catalogue_state SET item_count=9,last_error='no'`)
	w.sync()
	for i, now := range state() {
		if !strings.HasSuffix(now, []string{" 2", " 1", " 1"}[i]) {
			t.Errorf("source %d says %q", i, now)
		}
	}
	if !slices.Equal(changes(), made) {
		t.Error("members were written though only their number was wrong")
	}
	w.exec(`DELETE FROM libraries_catalogue_members`)
	w.exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, core.KeptMovies, three)
	w.sync()
	exact("made again")

	w.copyWent(one)
	w.exec(`DELETE FROM keep_titles WHERE title_key=?`, two)
	w.keep(three, true)
	w.sync()
	wantKeys(t, "changed, all that is kept", w.members(core.KeptMovies), one, three)
	wantKeys(t, "changed, what is here", w.members(core.KeptMoviesHere), three)
	// While Keep cannot tell, everything stays.
	w.exec(`UPDATE keep_list_reads SET asked=asked+1,done=0`)
	w.exec(`DELETE FROM keep_list`)
	if err := w.syncKeptLibraries(t.Context()); !errors.Is(err, keep.ErrPending) {
		t.Fatal(err)
	}
	wantKeys(t, "pending", w.members(core.KeptMoviesHere), three)
}

// The leader compares when it starts and after the kept list changed on any node, also on
// one without a console, and keeping a title does not wait for that.
func TestKeptLibraryFollows(t *testing.T) {
	w := newKeptWorld(t, config.Catalog{})
	one, two := core.MovieKey(1), core.MovieKey(2)
	w.title(one, 900)
	w.title(two, 900)
	w.library("Kept", core.TypeMovie, core.KeptMovies)
	w.keep(one, true) // before the leader's turn
	ctx, stop := context.WithCancel(t.Context())
	w.keepRunner.Store.IndexList(func() keep.ListAccounts { return keep.ListAccounts{Configured: map[string]string{}} })
	var loops sync.WaitGroup
	loops.Go(func() { w.followKept(ctx, 10*time.Millisecond, w.syncKeptLibraries) })
	events := w.keptEvents()
	loops.Go(func() { events(ctx) })
	defer loops.Wait()
	defer stop()
	until := func(what string, want ...core.RatingKey) {
		t.Helper()
		for end := time.Now().Add(time.Minute); !slices.Equal(w.members(core.KeptMovies), want); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %v", what, w.members(core.KeptMovies))
			}
		}
	}
	until("at the start", one)

	// A press while the members cannot be written.
	w.keptSyncMu.Lock()
	unlock := func() { w.keptSyncMu.Unlock() }
	if store.DialectOf(w.db) == store.Postgres {
		tx, err := w.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(t.Context(), `LOCK TABLE libraries_catalogue_members IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
		unlock = func() { _ = tx.Rollback(); w.keptSyncMu.Unlock() }
	}
	press, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	service := keep.Service{Store: w.keepRunner.Store, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil },
		CatalogTitle: w.catalog.CachedTitle}
	_, err := service.Keep(press, keep.Principal{ID: 1, Owner: true}, two)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	until("after the press", one, two)
}

// The leader's loop by the clock: once an hour, soon after a change but not more often
// than every 15 seconds, and less often after each try that failed until one does not.
func TestKeptLibraryLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &App{log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, quietLog())}
		var mu sync.Mutex
		var ends error
		last := time.Now()
		var waited []time.Duration
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.followKept(ctx, keptLibraryEvery, func(context.Context) error {
				mu.Lock()
				defer mu.Unlock()
				waited, last = append(waited, time.Since(last)), time.Now()
				return ends
			})
		}()
		is := func(what string, want ...time.Duration) {
			t.Helper()
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(waited, want) {
				t.Errorf("%s: %v, want %v", what, waited, want)
			}
			waited = nil
		}
		from := func(err error) {
			mu.Lock()
			defer mu.Unlock()
			ends = err
		}
		is("at the start", 0)
		time.Sleep(2*keptLibraryIdle + time.Second)
		is("nothing happens", keptLibraryIdle, keptLibraryIdle)
		for _, topic := range []string{keptListTopic, cluster.TopicResync} {
			time.Sleep(10 * time.Minute)
			_ = a.cluster.Publish(ctx, topic, nil)
			is(topic, 10*time.Minute+time.Second)
			for range 5 { // all of them soon after
				_ = a.cluster.Publish(ctx, topic, nil)
			}
			is("too soon after " + topic)
			time.Sleep(keptLibraryEvery + time.Second)
			is("many after "+topic, keptLibraryEvery)
		}
		from(keep.ErrPending)
		time.Sleep(keptLibraryIdle)
		is("it begins to fail", keptLibraryIdle)
		time.Sleep(keptLibraryEvery * 255)
		var longer []time.Duration
		for wait := keptLibraryEvery; wait < keptLibraryIdle; wait *= 2 {
			longer = append(longer, wait)
		}
		is("it goes on failing", longer...)
		from(errors.New("no"))
		time.Sleep(3 * keptLibraryIdle)
		is("it fails for long", keptLibraryIdle, keptLibraryIdle, keptLibraryIdle)
		time.Sleep(time.Minute)
		from(nil)
		_ = a.cluster.Publish(ctx, keptListTopic, nil)
		is("woken while it fails", time.Minute+time.Second)
		from(keep.ErrPending)
		time.Sleep(keptLibraryIdle)
		is("after a success", keptLibraryIdle)
		time.Sleep(keptLibraryEvery)
		is("it waits anew", keptLibraryEvery)
		stop()
		<-done
	})
}

// A library of kept titles is one like every other: of its titles it shows those that
// the Movies and the TV Shows library show, by the release mode, the ratings and its own
// rules. An old film whose copy is here is out for all of them, though nobody saw a
// release of it.
func TestKeptLibraryIsLikeEveryOther(t *testing.T) {
	recent, old, recentShow, oldShow := core.MovieKey(77101), core.MovieKey(77102), core.ShowKey(77103), core.ShowKey(77104)
	for _, tc := range []struct {
		mode         string
		seen         bool // a release of the new ones was seen
		films, shows []core.RatingKey
	}{
		{config.ModeDigital, false, []core.RatingKey{old}, []core.RatingKey{recentShow, oldShow}},
		{config.ModeDigital, true, []core.RatingKey{old}, []core.RatingKey{recentShow, oldShow}},
		{config.ModePlayable, false, []core.RatingKey{old}, []core.RatingKey{oldShow}},
		{config.ModePlayable, true, []core.RatingKey{recent, old}, []core.RatingKey{recentShow, oldShow}},
	} {
		t.Run(fmt.Sprintf("%s, seen %t", tc.mode, tc.seen), func(t *testing.T) {
			a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
				c.Keep.Enabled = true
				c.Availability.Mode = tc.mode
			})
			w := &keptWorld{App: a, t: t, h: (&librariesConsole{app: a}).handler()}
			w.exec(`UPDATE keep_list_reads SET done=asked`)
			// Only with a feed does the playable mode ask for a release that was seen.
			a.availability.Close()
			var err error
			if a.availability, err = availability.New(availability.Deps{DB: a.db, Config: a.cfg.Read, Feeds: &pageFeed{}, Catalog: a.catalog, Validator: a.resolver, Logger: quietLog()}); err != nil {
				t.Fatal(err)
			}
			for key, days := range map[core.RatingKey]int{recent: 20, old: 900, recentShow: 0, oldShow: 900} {
				w.title(key, days, "Drama")
				w.keep(key, true)
			}
			owner := core.WithCatalogViewer(t.Context(), &core.User{ID: 1, IsOwner: true})
			// The release mode is asked for a page of the library, and for titles that
			// something else found in it.
			shown := func(ctx context.Context, lib core.Library, f core.Filter) (kept []core.RatingKey) {
				t.Helper()
				scope := libraryScopeFilter(lib, f)
				f, err := a.availability.PagingFilter(ctx, scope)
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range w.browse(ctx, f) {
					if key == recent || key == old || key == recentShow || key == oldShow {
						kept = append(kept, key)
					}
				}
				return kept
			}
			if tc.seen {
				f, err := a.availability.PagingFilter(owner, core.Filter{Type: core.TypeMovie})
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range []core.RatingKey{recent, core.EpisodeKey(recentShow.TMDB(), 1, 1)} { // a show has one with its first episode
					w.exec(`INSERT INTO availability_gate(policy,rating_key,first_playable_at,updated_at) VALUES(?,?,1,1)`, f.GatePolicy, key)
				}
				a.catalog.ConsoleGateChanged()
			}
			found := func(ctx context.Context, lib core.Library) (kept []core.RatingKey) {
				t.Helper()
				var titles []core.Title
				for _, key := range []core.RatingKey{recent, old, recentShow, oldShow} {
					x, err := a.catalog.CachedTitle(ctx, key)
					if err != nil {
						t.Fatal(err)
					}
					if x.Type == lib.MediaType {
						titles = append(titles, *x)
					}
				}
				for _, x := range a.availability.FilterDiscovery(core.WithLibraryVisibilityScope(ctx, libraryScopeFilter(lib, core.Filter{})), titles) {
					kept = append(kept, x.Key)
				}
				return kept
			}
			wantKeys(t, "Movies", shown(owner, w.libraryNow(core.LibraryMovies), core.Filter{}), tc.films...)
			wantKeys(t, "TV Shows", shown(owner, w.libraryNow(core.LibraryShows), core.Filter{}), tc.shows...)
			for _, source := range []string{core.KeptMovies, core.KeptMoviesHere, core.KeptShows, core.KeptShowsHere} {
				typ, _, _ := core.KeptCatalogueSource(source)
				want, lib := tc.films, w.library(source, typ, source)
				if typ == core.TypeShow {
					want = tc.shows
				}
				wantKeys(t, source, shown(owner, lib, core.Filter{}), want...)
				wantKeys(t, source+", found otherwise", found(owner, lib), want...)
				child := core.WithCatalogViewer(t.Context(), &core.User{ID: 5, MaxContentRating: "PG"})
				wantKeys(t, source+", for a child", shown(child, lib, core.Filter{MaxContentRating: "PG"}))
				rec := callLibraryAPI(t, w.h, http.MethodPost, "/", map[string]any{"name": "Horror of " + source, "mediaType": typ, "sources": []string{source},
					"rules": libraryRules(core.Filter{Type: typ, Genres: []string{"Horror"}}), "visibilityDefault": "hide"}, http.StatusCreated)
				var part struct{ ID core.LibraryID }
				if err := json.Unmarshal(rec.Body.Bytes(), &part); err != nil {
					t.Fatal(err)
				}
				wantKeys(t, source+", a part", shown(owner, w.libraryNow(part.ID), core.Filter{}))
			}
		})
	}
}

// A source that cannot be written does not stop the others, whichever comes first.
func TestKeptSourceFails(t *testing.T) {
	for refused, written := range map[string]string{core.KeptMoviesHere: core.KeptShowsHere, core.KeptShowsHere: core.KeptMoviesHere} {
		t.Run(refused, func(t *testing.T) {
			w := newKeptWorld(t, config.Catalog{})
			keys := map[string]core.RatingKey{core.KeptMoviesHere: core.MovieKey(1), core.KeptShowsHere: core.ShowKey(2)}
			w.library("Here", core.TypeMovie, core.KeptMoviesHere)
			w.library("Shows", core.TypeShow, core.KeptShowsHere)
			for _, key := range keys {
				w.keep(key, true)
			}
			refuse := fmt.Sprintf(`CREATE TRIGGER refuses BEFORE INSERT ON libraries_catalogue_members WHEN NEW.source_id='%s' BEGIN SELECT RAISE(ABORT,'no'); END`, refused)
			if store.DialectOf(w.db) == store.Postgres {
				w.exec(`CREATE FUNCTION refuses() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no'; END; $$`)
				refuse = fmt.Sprintf(`CREATE TRIGGER refuses BEFORE INSERT ON libraries_catalogue_members FOR EACH ROW WHEN (NEW.source_id='%s') EXECUTE FUNCTION refuses()`, refused)
			}
			w.exec(refuse)
			if err := w.syncKeptLibraries(t.Context()); err == nil || !strings.Contains(err.Error(), refused) {
				t.Errorf("it says %v", err)
			}
			wantKeys(t, written, w.members(written), keys[written])
			wantKeys(t, refused, w.members(refused))
		})
	}
}

// What another node wrote meanwhile is not undone from what was read before.
func TestKeptSourceOvertaken(t *testing.T) {
	w := newKeptWorld(t, config.Catalog{})
	w.library("Kept", core.TypeMovie, core.KeptMovies)
	ctx := t.Context()
	before, err := memberGeneration(ctx, w.db, core.KeptMovies)
	if err != nil {
		t.Fatal(err)
	}
	w.exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, core.KeptMovies, core.MovieKey(1))
	// Whether the members differ from what was read, or only their number.
	for _, wanted := range [][]core.RatingKey{nil, {core.MovieKey(1)}} {
		if wrote, err := w.syncKeptSource(ctx, core.KeptMovies, wanted, before, time.Minute); wrote || !errors.Is(err, errKeptOvertaken) {
			t.Fatal(wanted, wrote, err)
		}
	}
	wantKeys(t, "after", w.members(core.KeptMovies), core.MovieKey(1))
}

// The button compares the source asked for, says when Keep has not read its list yet, and
// leaves the time of the last success then.
func TestKeptSourceSyncNow(t *testing.T) {
	w := newKeptWorld(t, config.Catalog{})
	w.keep(core.MovieKey(1), true)
	w.library("Kept", core.TypeMovie, core.KeptMovies)
	w.library("Shows", core.TypeShow, core.KeptShows)
	w.keep(core.MovieKey(2), true)
	w.keep(core.ShowKey(3), true)
	press := func(status int) {
		callLibraryAPI(t, w.h, http.MethodPost, "/catalogue-sources/"+core.KeptMovies+"/sync", nil, status)
	}
	press(http.StatusOK)
	wantKeys(t, "kept", w.members(core.KeptMovies), core.MovieKey(1), core.MovieKey(2))
	wantKeys(t, "shows", w.members(core.KeptShows))
	w.exec(`UPDATE keep_list_reads SET done=0`)
	press(http.StatusServiceUnavailable)
	var refreshed int64
	if err := w.db.QueryRowContext(t.Context(), `SELECT refreshed FROM libraries_catalogue_state WHERE source_id=?`, core.KeptMovies).Scan(&refreshed); err != nil || refreshed == 0 {
		t.Errorf("last success: %d, %v", refreshed, err)
	}
}

// A preview reads a source anew while no library has it, and leaves one that a library has
// to the leader.
func TestKeptPreviewReadsWhatNobodyFollows(t *testing.T) {
	w := newKeptWorld(t, config.Catalog{})
	w.keep(core.MovieKey(1), true)
	preview := func() {
		t.Helper()
		callLibraryAPI(t, w.h, http.MethodPost, "/preview", map[string]any{"mediaType": core.TypeMovie, "sources": []string{core.KeptMovies}}, http.StatusOK)
	}
	preview()
	wantKeys(t, "after the first", w.members(core.KeptMovies), core.MovieKey(1))
	wantKeys(t, "another source", w.members(core.KeptMoviesHere))
	w.keep(core.MovieKey(2), true)
	preview()
	wantKeys(t, "after the second", w.members(core.KeptMovies), core.MovieKey(1), core.MovieKey(2))
	lib := w.library("Kept", core.TypeMovie, core.KeptMovies)
	w.keep(core.MovieKey(3), true)
	preview()
	wantKeys(t, "with a library", w.members(core.KeptMovies), core.MovieKey(1), core.MovieKey(2))
	callLibraryAPI(t, w.h, http.MethodDelete, fmt.Sprint("/", lib.ID), nil, http.StatusNoContent)
	preview()
	wantKeys(t, "without it again", w.members(core.KeptMovies), core.MovieKey(1), core.MovieKey(2), core.MovieKey(3))
}

// Saving a library waits for no comparison, and neither does its preview: the leader
// fills it.
func TestKeptLibraryIsSavedAtOnce(t *testing.T) {
	w := newKeptWorld(t, config.Catalog{})
	w.keep(core.MovieKey(1), true)
	w.keptSyncMu.Lock() // a long comparison
	defer w.keptSyncMu.Unlock()
	woken := make(chan struct{}, 9)
	defer w.cluster.Subscribe(keptListTopic, func([]byte) { woken <- struct{}{} })()
	saved := make(chan core.LibraryID, 1)
	go func() {
		body := map[string]any{"name": "Kept", "mediaType": core.TypeMovie, "sources": []string{core.KeptMovies}}
		callLibraryAPI(t, w.h, http.MethodPost, "/preview", map[string]any{"mediaType": core.TypeMovie, "sources": []string{core.KeptMovies}}, http.StatusOK)
		rec := callLibraryAPI(t, w.h, http.MethodPost, "/", body, http.StatusCreated)
		var made struct{ ID core.LibraryID }
		_ = json.Unmarshal(rec.Body.Bytes(), &made)
		callLibraryAPI(t, w.h, http.MethodPatch, fmt.Sprint("/", made.ID), map[string]any{"sources": []string{core.KeptMoviesHere}}, http.StatusOK)
		saved <- made.ID
	}()
	select {
	case <-saved:
	case <-time.After(time.Minute):
		t.Fatal("it waits")
	}
	for range 2 { // for the new library and for the change
		select {
		case <-woken:
		case <-time.After(time.Minute):
			t.Fatal("the leader does not hear of it")
		}
	}
}

// A node that does none of Keep's work can lead the libraries.
func TestKeptLibraryWithoutKeepsWork(t *testing.T) {
	w := newKeptWorld(t, config.Catalog{})
	w.keep(core.MovieKey(1), true)
	w.keepRunner.Store, w.keepMirror = nil, nil
	w.library("Here", core.TypeMovie, core.KeptMoviesHere)
	wantKeys(t, "here", w.members(core.KeptMoviesHere), core.MovieKey(1))
}

// A page of Plex that is stored for a library of kept titles is another one once a copy
// came.
func TestKeptSectionIsAnotherOnce(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) { c.Keep.Enabled = true })
	w := &keptWorld{App: a, t: t, h: (&librariesConsole{app: a}).handler()}
	w.exec(`UPDATE keep_list_reads SET done=asked`)
	film := core.MovieKey(77201)
	w.keep(film, false)
	lib := w.library("Here", core.TypeMovie, core.KeptMoviesHere)
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(t.Context(), "viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(t.Context()); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.ActiveUser(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	exp, err := a.newSurfaceExperience("plex")
	if err != nil {
		t.Fatal(err)
	}
	members := func() int64 {
		t.Helper()
		ctx := frontend.WithSectionHubScope(t.Context(), frontend.SectionHubScope{Library: lib.ID})
		revision, _, err := exp.(interface {
			HomeRevision(context.Context, *core.User) (frontend.HomeRevision, bool, error)
		}).HomeRevision(ctx, viewer)
		if err != nil {
			t.Fatal(err)
		}
		return revision.SectionMembership
	}
	before := members()
	w.exec(`UPDATE keep_list SET state='ready',status=?`, keep.StatusReady)
	w.sync()
	if after := members(); after == before {
		t.Error("the same page after a copy came")
	}
}

// How long the first fill of a large library takes, and a comparison after it. It only
// prints: run it with -v on the database asked about.
func TestKeptLibraryFirstFill(t *testing.T) {
	const films, shows = 20000, 2000
	w := newKeptWorld(t, config.Catalog{})
	numbers := `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d) `
	for _, of := range []struct {
		n                         int
		key                       core.RatingKey
		typ, scope, state, listed string
	}{{films, core.MovieKey(0), "movie", "title", "ready", fmt.Sprint(int(keep.StatusReady))}, {shows, core.ShowKey(0), "show", "show", "show 3/9 0", fmt.Sprint(int(keep.StatusWaiting))}} {
		n, base := fmt.Sprintf(numbers, of.n), int64(of.key)
		w.exec(n+`INSERT INTO catalog_titles(key,type,tmdb_id,title,browsable) SELECT CAST(? AS BIGINT)+i,CAST(? AS TEXT),i,'x',1 FROM n`, base, of.typ)
		w.exec(n+`INSERT INTO keep_titles(title_key,scope,profile,created_at,updated_at) SELECT CAST(? AS BIGINT)+i,CAST(? AS TEXT),'HD',0,0 FROM n`, base, of.scope)
		w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT id,'owner','1',0 FROM keep_titles WHERE scope=?`, of.scope)
		w.exec(`INSERT INTO keep_list(keep_id,state,status) SELECT id,CAST(? AS TEXT),`+of.listed+` FROM keep_titles WHERE scope=?`, of.state, of.scope)
	}
	ctx := store.WithBackgroundDB(t.Context())
	began := time.Now()
	titles, err := keep.NewStore(store.WorkDB(ctx, w.db), nil).LibraryTitles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: Keep's titles are read in %v", store.DialectOf(w.db), time.Since(began))
	for _, id := range []string{core.KeptMovies, core.KeptMoviesHere, core.KeptShows, core.KeptShowsHere} {
		for _, what := range []string{"filled", "compared"} {
			wanted := keptMembersOf(id, titles)
			before, err := memberGeneration(ctx, w.db, id)
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			wrote, err := w.syncKeptSource(ctx, id, wanted, before, 10*time.Minute)
			if took := time.Since(began); err != nil || wrote != (what == "filled") {
				t.Fatalf("%s %s: %t, %v", id, what, wrote, err)
			} else {
				t.Logf("%s: %s with %d titles is %s in %v (the limit is %v)", store.DialectOf(w.db), id, len(wanted), what, took, keptWriteLimit)
			}
		}
	}
}

// The sources are offered with Keep, what is here first, and go on when it is off
// where a library has them.
func TestKeptSourcesOffered(t *testing.T) {
	w := newKeptWorld(t, config.Catalog{})
	offered := func() (out []string) {
		t.Helper()
		rec := callLibraryAPI(t, w.h, http.MethodGet, "/catalogue-sources?picker=true", nil, http.StatusOK)
		var got struct{ Sources []catalogueSource }
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		for _, src := range got.Sources {
			if src.Group == "kept" {
				out = append(out, fmt.Sprintf("%s %v %t", src.ID, src.MediaTypes, src.Enabled))
			}
		}
		return out
	}
	want := []string{"kept-here:movie [movie] true", "kept-here:show [show] true", "kept:movie [movie] true", "kept:show [show] true"}
	if got := offered(); !slices.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	film := core.MovieKey(1)
	w.title(film, 900)
	lib := w.library("Kept", core.TypeMovie, core.KeptMovies)
	w.switchKeep(false)
	if got := offered(); !slices.Equal(got, []string{"kept:movie [movie] false"}) {
		t.Errorf("while Keep is off: %v", got)
	}
	w.keep(film, false)
	w.sync()
	wantKeys(t, "while Keep is off", w.shown(t.Context(), lib, core.Filter{}), film)
	show := core.ShowKey(2)
	w.title(show, 900)
	w.keep(show, true)
	wantKeys(t, "of both kinds", w.shown(t.Context(), w.library("Both", "", core.KeptMovies, core.KeptShowsHere), core.Filter{}), film, show)
	for _, bad := range []struct {
		typ     core.MediaType
		sources []string
	}{{core.TypeShow, []string{core.KeptMovies}}, {core.TypeMovie, []string{core.KeptShowsHere}}, {core.TypeMovie, []string{"kept:music"}}, {core.TypeMovie, []string{"kept-here:"}}} {
		callLibraryAPI(t, w.h, http.MethodPost, "/", map[string]any{"name": "Bad", "mediaType": bad.typ, "sources": bad.sources}, http.StatusBadRequest)
	}
	// Beside its source a library says how many it has, and a press compares now.
	rec := callLibraryAPI(t, w.h, http.MethodPost, "/catalogue-sources/"+core.KeptMovies+"/sync", nil, http.StatusOK)
	var synced struct{ ItemCount int }
	if err := json.Unmarshal(rec.Body.Bytes(), &synced); err != nil || synced.ItemCount != 1 {
		t.Errorf("synced %s: %v", rec.Body, err)
	}
	rec = callLibraryAPI(t, w.h, http.MethodGet, "/catalogue-sources", nil, http.StatusOK)
	var attached struct{ Sources []catalogueSource }
	if err := json.Unmarshal(rec.Body.Bytes(), &attached); err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(attached.Sources, func(src catalogueSource) bool { return src.ID == core.KeptMovies }); i < 0 ||
		attached.Sources[i].ItemCount == nil || *attached.Sources[i].ItemCount != 1 || attached.Sources[i].Health != "ok" || len(attached.Sources[i].Libraries) != 2 {
		t.Errorf("attached: %s", rec.Body)
	}
	woken := make(chan struct{}, 1)
	defer w.cluster.Subscribe(keptListTopic, func([]byte) { woken <- struct{}{} })()
	callLibraryAPI(t, w.h, http.MethodPost, fmt.Sprintf("/%d/sync", lib.ID), nil, http.StatusAccepted)
	select {
	case <-woken:
	case <-time.After(time.Minute):
		t.Error("the library's own button does not wake the leader")
	}
}

// A server that does not know a source, as one of an older version beside or after this
// one, leaves its titles, and the rest of the library, as they are.
func TestLibraryOfAnUnknownSource(t *testing.T) {
	w := newKeptWorld(t, config.Catalog{})
	ctx := t.Context()
	stored, kept := core.MovieKey(1), core.MovieKey(2)
	w.title(stored, 900)
	w.title(kept, 900)
	w.keep(kept, true)
	lib := w.library("Mixed", core.TypeMovie, core.KeptMovies)
	const unknown = "later:movie"
	w.exec(`UPDATE libraries SET sources=? WHERE id=?`, `["`+unknown+`","`+core.KeptMovies+`"]`, lib.ID)
	w.exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, unknown, stored)
	w.exec(`INSERT INTO libraries_catalogue_state(source_id,refreshed,item_count,last_error) VALUES(?,1,1,'')`, unknown)
	if err := w.libraries.Rename(ctx, lib.ID, "Both"); err != nil { // so that it is read again
		t.Fatal(err)
	}
	lib = w.libraryNow(lib.ID)
	if len(lib.Sources) != 2 {
		t.Fatal(lib.Sources)
	}
	check := func(when string, want ...core.RatingKey) {
		t.Helper()
		wantKeys(t, when, w.shown(ctx, w.libraryNow(lib.ID), core.Filter{}), want...)
		wantKeys(t, when+", stored", w.members(unknown), stored)
		now := w.libraryNow(lib.ID)
		if now.Hidden || !slices.Equal(now.Sources, lib.Sources) {
			t.Errorf("%s: %+v", when, now)
		}
	}
	check("before", stored, kept)
	late := core.MovieKey(3)
	w.title(late, 900)
	w.keep(late, true)
	w.exec(`UPDATE libraries_catalogue_state SET refreshed=1`)
	w.refreshDueCatalogueSources(ctx) // the timers
	w.sync()
	check("after the timer", stored, kept, late)
	w.exec(`DELETE FROM keep_titles WHERE title_key=?`, kept)
	callLibraryAPI(t, w.h, http.MethodPost, fmt.Sprintf("/%d/sync", lib.ID), nil, http.StatusOK) // by hand
	w.refreshDueCatalogueSources(ctx)
	w.sync()
	check("after the button", stored, late)
	rec := callLibraryAPI(t, w.h, http.MethodPost, "/list", nil, http.StatusOK)
	var page struct{ Libraries []libraryDTO }
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	for _, dto := range page.Libraries {
		if dto.ID == lib.ID && (len(dto.Sources) != 2 || dto.NoVisibleTitles) {
			t.Errorf("the library is shown as %+v", dto)
		}
	}
}

// Nothing of a kept library can be chosen as a list to keep, also not by way of a
// collection.
func TestKeptLibraryFeedsNoKeep(t *testing.T) {
	w := newKeptWorld(t, config.Catalog{})
	w.title(core.MovieKey(1), 900)
	w.keep(core.MovieKey(1), true)
	lib := w.library("Kept", core.TypeMovie, core.KeptMovies)
	service := keep.Service{Store: w.keepRunner.Store, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil },
		ListNeeds: func(context.Context) ([]keep.ListNeed, error) { return nil, nil }, ReadSource: w.readStoredList, ViewerOf: keptListViewer}
	for _, source := range []string{core.KeptMovies, core.KeptShows, core.KeptMoviesHere, core.KeptShowsHere, fmt.Sprint("library:", lib.ID), fmt.Sprint("kept:", lib.ID)} {
		if _, err := w.readStoredList(t.Context(), source); !errors.Is(err, keep.ErrListSource) {
			t.Errorf("%s as a list: %v", source, err)
		}
		if _, err := service.SwitchOnList(t.Context(), keep.Principal{Owner: true}, keep.ListChoice{Source: source}); !errors.Is(err, keep.ErrListSource) {
			t.Errorf("%s was switched on as a list: %v", source, err)
		}
		src := core.CollectionSource{Kind: source}
		if err := collections.ValidateLibrarySource(src, "movie"); err == nil {
			t.Errorf("%s is a kind of collection source", source)
		}
		if err := collections.KeepableList(core.CollectionSpec{Name: "By way", MediaType: "movie", Sources: []core.CollectionSource{src}}); !errors.Is(err, collections.ErrNoList) {
			t.Errorf("a collection of %s can be kept: %v", source, err)
		}
	}
}

// The profile a title is kept with never comes of its being kept: not of one that is in
// the library for an episode, nor of one kept again before the library follows. A title
// that is in the library for another source of it has the library's profile.
func TestKeptLibraryChangesNoProfile(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{fixtureDisableAvailability: true}, func(c *config.Config) { c.Keep.Enabled = true })
	w := &keptWorld{App: a, t: t, h: (&librariesConsole{app: a}).handler()}
	w.exec(`UPDATE keep_list_reads SET done=asked`)
	ctx := t.Context()
	film, picked, show, episode := core.MovieKey(1), core.MovieKey(2), core.ShowKey(3), core.EpisodeKey(3, 1, 1)
	for _, key := range []core.RatingKey{film, picked, show, episode} {
		w.title(key, 900)
	}
	films, shows := w.library("Kept", core.TypeMovie, core.KeptMovies, string(core.MetadataManual)), w.library("Kept shows", core.TypeShow, core.KeptShowsHere)
	w.exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, core.ManualMembershipSource(films.ID), picked)
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Quality.Profiles = append(c.Quality.Profiles, core.QualityProfile{Name: "Of the library", MaxHeight: 720})
		c.Quality.Rules = []config.QualityRule{{Profile: "Of the library", Libraries: []int64{int64(films.ID), int64(shows.ID)}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	profile := func(key core.RatingKey) string {
		t.Helper()
		name, err := a.keepProfile(ctx, 0, key)
		if err != nil {
			t.Fatal(err)
		}
		return name
	}
	home := profile(film)
	if home == "Of the library" || profile(show) != home {
		t.Fatalf("before anything is kept: %q", home)
	}
	w.keep(film, true)
	w.keep(episode, true)
	w.sync()
	wantKeys(t, "films", w.members(core.KeptMovies), film)
	wantKeys(t, "shows", w.members(core.KeptShowsHere), show)
	// Playing goes by the rule, and is asked first, so that its answer is remembered.
	for _, key := range []core.RatingKey{film, show, episode} {
		x, err := a.catalog.CachedTitle(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if got := a.resolver.ProfileForTitle(ctx, core.ClientCaps{}, nil, x).Name; got != "Of the library" {
			t.Errorf("%d plays with %q", key, got)
		}
		if got := profile(key); got != home {
			t.Errorf("%d would be kept with %q, want %q", key, got, home)
		}
	}
	// Where a library cannot be read, what playing remembers of it is not asked instead.
	unread, cancel := context.WithCancel(withoutKeptLibraries(ctx))
	cancel()
	all, later := a.libraries, time.Now()
	other, err := libraries.New(ctx, a.db, libraries.Options{Now: func() time.Time { return later }})
	if err != nil {
		t.Fatal(err)
	}
	a.libraries, later = other, later.Add(time.Hour) // it reads them again
	if in, known := a.libProfiles.withoutKept(unread, &core.Title{Key: film, Type: core.TypeMovie}, films.ID); in || !known {
		t.Errorf("a library that cannot be read: %t, %t", in, known)
	}
	a.libraries = all
	if got := profile(picked); got != "Of the library" {
		t.Errorf("a title that was picked for the library is kept with %q", got)
	}
	w.exec(`DELETE FROM keep_titles WHERE title_key=?`, film)
	if got := profile(film); got != home { // the library still has it
		t.Errorf("kept again with %q", got)
	}
}
