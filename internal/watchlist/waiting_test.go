package watchlist

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/favorites" // their tables
	_ "github.com/braedonsaunders/ether/internal/notinterested"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

type waitingServer struct {
	*Service
	marks *state.State
	clock atomic.Int64 // Unix seconds; the pushes behind the answer read it too
}

func (x *waitingServer) now() time.Time { return time.Unix(x.clock.Load(), 0).UTC() }

func newWaitingServer(t *testing.T, trakt Source) *waitingServer {
	t.Helper()
	db, err := store.Open(t.Context(), t.TempDir()) // others read beside the writer
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	x := &waitingServer{marks: state.New(db, state.Options{PendingSQLite: true})}
	x.clock.Store(time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC).Unix())
	t.Cleanup(func() { _ = x.marks.Close(context.Background()) })
	titles := fakeCatalog{titles: map[core.RatingKey]core.Title{}}
	for n := range int64(12) {
		film := core.Title{Key: core.MovieKey(n + 1), Type: core.TypeMovie, Title: fmt.Sprint("Harbour ", n+1), Year: 2020, Released: x.now().AddDate(-1, 0, 0)}
		show := core.Title{Key: core.ShowKey(n + 1), Type: core.TypeShow, Title: fmt.Sprint("Quarry ", n+1), Year: 2020, Released: x.now().AddDate(-1, 0, 0)}
		titles.titles[film.Key], titles.titles[show.Key] = film, show
	}
	x.Service = New(db, Options{Waiting: x.marks, Catalog: titles, Trakt: trakt, Now: x.now,
		Allowed: func(context.Context, *core.User, *core.Title) bool { return true }})
	if err := x.SaveSettings(t.Context(), Settings{Enabled: true, Trakt: trakt != nil, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	return x
}

func (x *waitingServer) set(t *testing.T, key core.RatingKey, on bool) MutationResult {
	t.Helper()
	x.clock.Add(60)
	result, err := x.Mutate(t.Context(), &core.User{ID: 1}, key, on, MembershipWrite)
	if err != nil || result.Saved != on {
		t.Fatalf("%s %t: %+v, %v", key, on, result, err)
	}
	return result
}

// holdWriter is an index that is being built. The result ends it and waits until all that
// waited is stored.
func (x *waitingServer) holdWriter(t *testing.T) func() {
	t.Helper()
	writer, err := x.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Rollback() })
	if _, err := writer.ExecContext(t.Context(), `CREATE TABLE built(x)`); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := writer.Rollback(); err != nil {
			t.Fatal(err)
		}
		if idle := x.marks.WatchWritesIdle(); idle != nil {
			<-idle
		}
	}
}

// While an index that is built holds the database's only writer, the watchlist takes what
// somebody does at once: every list shows it, or no longer shows it, as once it is stored.
func TestAWatchlistThatWaitsIsShown(t *testing.T) {
	ctx, viewer := t.Context(), &core.User{ID: 1}
	x := newWaitingServer(t, nil)
	film, show := core.MovieKey, core.ShowKey
	for n := range int64(4) {
		x.set(t, film(n+1), true)
		x.set(t, show(n+1), true)
	}
	// Two came from an account elsewhere, and one of them is there to be played.
	if err := x.replace(ctx, viewer, "trakt", []core.Title{{Key: film(8), Type: core.TypeMovie, Title: "Harbour 8", Released: x.now().AddDate(-1, 0, 0)}, {Key: film(9), Type: core.TypeMovie, Title: "Harbour 9", Released: x.now().AddDate(-1, 0, 0)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.db.ExecContext(ctx, `UPDATE watchlist_items SET available=5,checked=7 WHERE item_key IN (?,?)`, film(8), show(2)); err != nil {
		t.Fatal(err)
	}
	var keys []core.RatingKey
	for n := range int64(10) {
		keys = append(keys, film(n+1), show(n+1))
	}
	shown := func() string {
		t.Helper()
		var out string
		add := func(what string, got any, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			out += fmt.Sprintf("%s %v\n", what, got)
		}
		many, err := x.ContainsMany(ctx, 1, keys)
		add("a page's marks", many, err)
		status, err := x.marks.PageUserData(ctx, 1, keys)
		for _, key := range keys {
			is, err := x.Contains(ctx, 1, key)
			has, at, hasErr := x.Membership(ctx, 1, key)
			if is != has || is != many[key] || is != status[key].InWatchlist || hasErr != nil {
				t.Errorf("%s is on the list: %t, %t, %t and %t, %v", key, is, has, many[key], status[key].InWatchlist, hasErr)
			}
			if at != nil {
				add(key.String(), at, err)
			}
		}
		add("titles", len(status), err)
		for offset, n := 0, 0; n == 0 || offset != 0; n++ {
			page, err := x.MembershipPage(ctx, viewer, offset, 3, "en")
			add("page", page.Keys, err)
			add("badges", page.Badges, nil)
			offset = page.NextOffset
		}
		items, err := x.Items(ctx, viewer)
		for _, item := range items {
			add("item", fmt.Sprint(item.Title.Key, item.Sources, item.AddedAt.Unix(), item.CheckedAt.Unix(), item.AvailableAt.Unix()), err)
		}
		for _, row := range []core.Row{{ID: "all"}, {ID: "split", Source: core.RowSource{Params: map[string]string{core.WatchlistSplitParam: "true"}}}} {
			for _, media := range []core.MediaType{"", core.TypeMovie, core.TypeShow} {
				for _, limit := range []int{1, 3, 20} {
					hubs, err := x.ScopedHubs(WithHomeMedia(ctx, media), viewer, limit, "en", []core.Row{row}, nil)
					for _, hub := range hubs {
						var on []core.RatingKey
						for _, title := range hub.Items {
							on = append(on, title.Key)
						}
						add(fmt.Sprint("row ", hub.ID, " ", media, " ", limit), fmt.Sprint(on, hub.More, hub.ItemBadges), err)
					}
				}
			}
		}
		exported, err := ExportKeys(ctx, x.db, x.marks, 1)
		add("export", exported, err)
		return out
	}

	free := x.holdWriter(t)
	before := shown()
	x.set(t, film(5), true)
	x.set(t, show(6), true)
	x.set(t, film(2), false)
	x.set(t, show(2), false)
	x.set(t, show(4), false)
	x.set(t, show(4), true) // taken back
	x.set(t, film(8), true) // it came from elsewhere only
	x.set(t, film(9), false)
	waiting := shown()
	if waiting == before {
		t.Error("nothing is shown of what waits")
	}
	free()
	if stored := shown(); stored != waiting {
		t.Errorf("shown while it waits\n%s\nand once it is stored\n%s", waiting, stored)
	}
}

// slowTrakt answers when it is told to.
type slowTrakt struct {
	asked  chan string
	answer chan error
}

func (f *slowTrakt) Watchlist(context.Context, int64, int) ([]core.Title, error) { return nil, nil }
func (f *slowTrakt) SetWatchlist(ctx context.Context, _ int64, title core.Title, add bool) (bool, error) {
	f.asked <- fmt.Sprint(title.Key, " ", add)
	select {
	case err := <-f.answer:
		return true, err
	case <-ctx.Done():
		return true, ctx.Err()
	}
}

// Trakt is told behind the answer, in the order in which things were done, and only once a
// change is stored. When it has refused something, the next answer says so.
func TestTraktIsToldBehindTheAnswer(t *testing.T) {
	trakt := &slowTrakt{asked: make(chan string), answer: make(chan error)}
	x := newWaitingServer(t, trakt)
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() { defer close(ended); x.RunAddedChecks(ctx) }()
	defer func() { stop(); <-ended }()

	free := x.holdWriter(t)
	first := x.set(t, core.MovieKey(1), true)
	second := x.set(t, core.MovieKey(1), false)
	x.set(t, core.MovieKey(2), true)
	select {
	case got := <-trakt.asked:
		t.Fatalf("Trakt was told %q before it was stored", got)
	default:
	}
	if first.TraktPending || second.TraktPending {
		t.Error("Trakt is said to have refused something")
	}
	free()
	for _, want := range []string{fmt.Sprint(core.MovieKey(1), " false"), fmt.Sprint(core.MovieKey(2), " true")} {
		if got := <-trakt.asked; got != want {
			t.Errorf("Trakt was told %q, want %q", got, want)
		}
		trakt.answer <- core.ErrNotAvailable
	}
	if !x.set(t, core.MovieKey(3), true).TraktPending {
		t.Error("Trakt has refused two changes, and nobody says so")
	}
	<-trakt.asked
	trakt.answer <- nil
}

// What waits to be stored is on the list of the viewer's films and shows, the newest first,
// and what has been taken off isn't.
func TestTitleKeysWithWhatWaits(t *testing.T) {
	x := newWaitingServer(t, nil)
	x.set(t, core.MovieKey(1), true)
	x.set(t, core.MovieKey(2), true)
	free := x.holdWriter(t)
	x.set(t, core.ShowKey(3), true)
	x.set(t, core.MovieKey(1), false)
	for range 2 {
		keys, all, err := x.TitleKeys(t.Context(), 1, 2)
		if err != nil || !all || !slices.Equal(keys, []core.RatingKey{core.ShowKey(3), core.MovieKey(2)}) {
			t.Fatalf("keys %v, all %t, %v", keys, all, err)
		}
		if keys, all, err = x.TitleKeys(t.Context(), 1, 1); err != nil || all || !slices.Equal(keys, []core.RatingKey{core.ShowKey(3)}) {
			t.Fatalf("the first: %v, all %t, %v", keys, all, err)
		}
		if free != nil {
			free()
			free = nil
		}
	}
}

// A full Trakt list is known when a change is stored, also when it waited for the writer:
// the add stays here without another word to Trakt.
func TestAFullTraktListWithAChangeThatWaits(t *testing.T) {
	trakt := &writableTrakt{failAdds: traktFull}
	x := newWaitingServer(t, trakt)
	x.set(t, core.MovieKey(1), true)
	tell := func() {
		for len(x.changed) > 0 {
			x.pushChange(t.Context(), <-x.changed)
		}
	}
	tell()
	if !mustStatus(t, x.Service, 1).Full {
		t.Fatal("the list isn't marked full")
	}
	tries := trakt.tries()
	free := x.holdWriter(t)
	x.set(t, core.MovieKey(2), true)
	free()
	tell()
	if trakt.tries() != tries || pendingTraktWrites(t, x.Service, 1) != 2 {
		t.Fatalf("%d more tries, %d waiting", trakt.tries()-tries, pendingTraktWrites(t, x.Service, 1))
	}
}
