package app

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

type linkedAccount struct {
	name   string
	titles []core.Title
}

func (l *linkedAccount) Watchlist(context.Context, int64, int) ([]core.Title, error) {
	return l.titles, nil
}

func (l *linkedAccount) WatchlistAccount(context.Context, int64) (string, bool, error) {
	return l.name, l.name != "", nil
}

// What Keep is told of a list, and that every way a list changes has it read.
func TestKeptLists(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Defaults(t.TempDir()).Catalog, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	film, other := core.MovieKey(9101), core.MovieKey(9102)
	var titles []core.Title
	for _, k := range []core.RatingKey{film, other} {
		x := core.Title{Key: k, Type: core.TypeMovie, IDs: core.IDs{TMDB: k.TMDB()}, Title: "Film " + k.String(), Released: time.Now().AddDate(-1, 0, 0)}
		if err := cat.UpsertDetailedTitle(ctx, x); err != nil {
			t.Fatal(err)
		}
		titles = append(titles, x)
	}
	a := &App{db: db, catalog: cat, log: quietLog()}
	t.Cleanup(a.background.Close)
	a.keepRunner.Store = keep.NewStore(db, nil)
	if a.collections, err = collections.New(db, cat, quietLog(), collections.WithOnRebuilt(a.onCollectionRebuilt)); err != nil {
		t.Fatal(err)
	}
	viewer := core.User{ID: 7, Username: "viewer"}
	linked := &linkedAccount{titles: titles[:1]}
	a.watchlist = watchlist.New(db, watchlist.Options{Catalog: cat, Trakt: linked, OnSynced: a.onWatchlistSynced,
		OnChanged: func(id int64) { a.lookAtKeptList(keptListSource(keptWatchlist, id)) },
		Users:     func(context.Context) ([]core.User, error) { return []core.User{viewer}, nil }})
	if err := a.watchlist.SaveSettings(ctx, watchlist.Settings{Enabled: true, Trakt: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	made, err := a.collections.CreateSpec(ctx, core.CollectionSpec{Name: "Picked", MediaType: "movie", Match: "all", Sort: "source", Refresh: "daily",
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{film.String(), other.String()}}}})
	if err != nil {
		t.Fatal(err)
	}
	id, err := strconv.ParseInt(made.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	picked, watched := keptListSource(keptCollection, id), keptListSource(keptWatchlist, viewer.ID)

	lookAt := func(source string) (at int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(look_at,0) FROM keep_lists WHERE source=?`, source).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	service := keep.Service{Store: a.keepRunner.Store, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }}
	for _, source := range []string{picked, watched} {
		if _, err := service.SwitchOnList(ctx, keep.Principal{Owner: true}, keep.ListChoice{Source: source}); err != nil {
			t.Fatal(err)
		}
	}
	// looked does something that changes the list, and waits until it is due.
	looked := func(source string, change func() error) {
		t.Helper()
		later := time.Now().Add(time.Hour).UnixMilli()
		if _, err := db.ExecContext(ctx, `UPDATE keep_lists SET look_at=? WHERE source=?`, later, source); err != nil {
			t.Fatal(err)
		}
		if err := change(); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(10 * time.Second); lookAt(source) >= later; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("nobody looks at", source)
			}
		}
	}
	read := func(source string, settled bool, want ...core.RatingKey) keep.ListReading {
		t.Helper()
		got, err := a.readStoredList(ctx, source)
		if err != nil || got.Settled != settled || len(got.Stamp) != 1 || !slices.Equal(got.Titles, want) {
			t.Fatalf("%s: %+v, %v", source, got, err)
		}
		return got
	}

	looked(picked, func() error { _, err := a.collections.Rebuild(ctx, made.ID); return err })
	built := read(picked, true, film, other)
	for _, mark := range built.Stamp {
		if mark == "" {
			t.Fatalf("a collection that was built: %v", built.Stamp)
		}
	}
	// A list that could not be read to its end: what is there counts, and it is no news.
	partial := func(is int) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET partial_build=? WHERE id=?`, is, id); err != nil {
			t.Fatal(err)
		}
	}
	partial(1)
	for source, mark := range read(picked, false, film, other).Stamp {
		if _, same := built.Stamp[source]; !same || mark != "" {
			t.Fatalf("a part of it: %q at %q", source, mark)
		}
	}
	partial(0)
	// So is one from elsewhere: all of it is there once its build is whole.
	kind := func(from, to string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET spec_json=REPLACE(spec_json,?,?) WHERE id=?`, from, to, id); err != nil {
			t.Fatal(err)
		}
	}
	kind(`"titles"`, `"traktList"`)
	read(picked, true, film, other)
	partial(1)
	read(picked, false, film, other)
	partial(0)
	kind(`"traktList"`, `"titles"`)

	looked(watched, func() error {
		_, err := a.watchlist.Mutate(ctx, &viewer, other, true, watchlist.MembershipWrite)
		return err
	})
	if one, two := read(watched, true, other), read(watched, true, other); one.Stamp["ether"] == "" || one.Stamp["ether"] == two.Stamp["ether"] {
		t.Fatalf("a watchlist without an account: %v, then %v", one.Stamp, two.Stamp)
	}
	linked.name = "one"
	if got := read(watched, false, other); got.Stamp["trakt one"] != "" {
		t.Fatalf("before the first snapshot: %v", got.Stamp)
	}
	looked(watched, func() error { return a.watchlist.Sync(ctx, &viewer) })
	got, err := a.readStoredList(ctx, watched)
	if err != nil || len(got.Titles) != 2 || got.Stamp["trakt one"] == "" {
		t.Fatalf("after it: %+v, %v", got, err)
	}

	for source, want := range map[string]error{"": errListSource, "collection": errListSource, "collection:x": errListSource, "collection:0": errListSource,
		"friends:1": errListSource, "collection:999999": core.ErrNotFound, "watchlist:99": core.ErrNotFound} {
		if got, err := a.readStoredList(ctx, source); !errors.Is(err, want) {
			t.Errorf("%q: %+v, %v", source, got, err)
		}
	}

	// The last picked titles are taken off. Every build that finds none keeps its time,
	// and the list is gone through all the same.
	kept := a.keepRunner.Store
	feeder := &keep.Lists{Store: kept, Read: a.readStoredList, Profile: service.ProfileFor, AddsOn: func() bool { return true }}
	state := func() (state keep.ListState) {
		t.Helper()
		if err := kept.LookAtList(ctx, picked); err != nil {
			t.Fatal(err)
		}
		for did := true; did; {
			if did, _, err = feeder.Next(ctx); err != nil {
				t.Fatal(err)
			}
		}
		err := db.QueryRowContext(ctx, `SELECT t.state FROM keep_list_titles t JOIN keep_lists l ON l.id=t.list_id WHERE l.source=? AND t.title_key=?`, picked, int64(film)).Scan(&state)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		return state
	}
	edit := func(add, remove []core.RatingKey) {
		t.Helper()
		if _, err := a.collections.EditMembers(ctx, made.ID, add, remove, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := a.collections.Rebuild(ctx, made.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got := state(); got != keep.ListKept {
		t.Fatalf("on the list: %q", got)
	}
	edit(nil, []core.RatingKey{film, other})
	read(picked, true)
	for range 3 { // within a moment
		if got := state(); got != keep.ListKept {
			t.Fatalf("just taken off: %q", got)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE keep_list_titles SET missed_at=missed_at-?`, (73 * time.Hour).Milliseconds()); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "" {
		t.Fatalf("after three days: %q", got)
	}
	// One from elsewhere that was found empty has been read once, however often it is
	// looked at: a build that finds it empty again keeps its time.
	kind(`"titles"`, `"traktList"`)
	if one, two := read(picked, true), read(picked, true); !maps.Equal(one.Stamp, two.Stamp) {
		t.Fatalf("an empty list from elsewhere: %v, then %v", one.Stamp, two.Stamp)
	}
	kind(`"traktList"`, `"titles"`)
	edit([]core.RatingKey{film}, nil)
	if got := state(); got != keep.ListKept {
		t.Fatalf("back: %q", got)
	}
}

// However much changes, one goroutine tells of it, once of each source, and the next
// change after it is done begins another.
func TestKeptLooks(t *testing.T) {
	looks := keptLooks{sources: map[string]bool{"a": true}}
	first, ok := looks.next(false)
	if !ok || first != "a" || looks.sources == nil {
		t.Fatalf("%q, %v, %v", first, ok, looks.sources)
	}
	for range 5 { // while it is told of
		looks.sources["a"] = true
	}
	if again, ok := looks.next(false); !ok || again != "a" {
		t.Fatalf("a change during the telling: %q, %v", again, ok)
	}
	if source, ok := looks.next(false); ok || looks.sources != nil {
		t.Fatalf("nothing left: %q, %v", source, looks.sources)
	}
	looks.sources = map[string]bool{"b": true}
	if source, ok := looks.next(true); ok || looks.sources != nil {
		t.Fatalf("at the end of the server: %q, %v", source, looks.sources)
	}
}

// Whether Ether can read a member of the Plex home: without a PIN, with one, not known.
func TestDiscoveryAccountOfTheHome(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { users.Close() })
	yes, no := true, false
	if err := users.SyncFriends(ctx, []plextv.Friend{{PlexID: 51, Username: "open", Home: true, HomePINProtected: &no},
		{PlexID: 52, Username: "closed", Home: true, HomePINProtected: &yes}, {PlexID: 53, Username: "unsaid", Home: true}, {PlexID: 54, Username: "friend"}}); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, users: users}
	if a.cfg, err = config.Open(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	all, err := users.Users(ctx)
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) bool {
		t.Helper()
		for _, u := range all {
			if u.Username == name {
				account, connected, err := a.discoveryAccount(ctx, u.ID)
				if err != nil || connected && account != strconv.FormatInt(u.PlexID, 10) {
					t.Fatalf("%s: %q, %v", name, account, err)
				}
				return connected
			}
		}
		t.Fatal("no viewer", name)
		return false
	}
	if read("open") {
		t.Error("read without the owner's Plex")
	}
	if err := a.cfg.Update(func(c *config.Config) error { c.Plex.Token = "owner"; return nil }); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"open": true, "closed": false, "unsaid": true, "friend": false} {
		if got := read(name); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
