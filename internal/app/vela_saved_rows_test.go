package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/personalize"
)

type velaHomeCard struct {
	Name  string
	Watch struct {
		PositionSeconds float64
		Played          bool
		Favorite        bool
	}
}

type velaHome map[string][]velaHomeCard

func (h velaHome) names(row string) (names []string) {
	for _, card := range h[row] {
		names = append(names, card.Name)
	}
	return names
}

// velaSavedRows is a viewer with a Home of the rows below, all of them made and saved.
type velaSavedRows struct {
	a      *App
	viewer *core.User
	open   func() velaHome
	start  func() // Vela begins anew, with what is saved
	add    func(n int) core.Title
}

const (
	rowContinue  = "Going on"
	rowFavorites = "Loved"
	rowAdded     = "New here"
	rowTopRated  = "Best"
)

func newVelaSavedRows(t *testing.T) *velaSavedRows {
	t.Helper()
	a := setupTestAppOwner(t)
	ctx := t.Context()
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w := &velaSavedRows{a: a, viewer: viewer}
	now := time.Now()
	w.add = func(n int) core.Title {
		t.Helper()
		title := core.Title{Key: core.MovieKey(int64(90000 + n)), Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(90000 + n)}, Title: fmt.Sprintf("Film %02d", n), Year: now.Year() - 2,
			Released: now.AddDate(-2, 0, 0), Runtime: 100 * time.Minute, Genres: []string{"Drama"}, Rating: 7 + float64(n)/10, VoteCount: 5000, Popularity: 50, Language: "en"}
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		return title
	}
	for n := 1; n <= 6; n++ {
		w.add(n)
	}
	var rows []core.Row
	for i, row := range []struct{ name, kind string }{{rowContinue, personalize.KindContinue}, {rowFavorites, personalize.KindFavorites},
		{rowAdded, personalize.KindRecentlyAdded}, {rowTopRated, personalize.KindTopRated}} {
		rows = append(rows, core.Row{Name: row.name, Source: core.RowSource{Kind: row.kind}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: i + 1}})
	}
	if _, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, Rows: rows}); err != nil {
		t.Fatal(err)
	}
	var inst frontend.Instance
	w.start = func() {
		t.Helper()
		exp, err := a.newSurfaceExperience("vela")
		if err != nil {
			t.Fatal(err)
		}
		inst, err = vela.Frontend{DB: a.db, ReplayKey: make([]byte, 32)}.Mount(ctx, frontend.Host{Sessions: frontendtest.Sessions{}, Experience: exp, PageFreshness: a.browseFreshness, Identity: frontendtest.Identity{
			ResolveFunc: func(context.Context, string) (*core.User, error) { return viewer, nil },
			ResolveDeviceFunc: func(context.Context, string, core.Device) (*core.User, time.Time, error) {
				return viewer, time.Time{}, nil
			},
		}})
		if err != nil {
			t.Fatal(err)
		}
		mounted := inst
		t.Cleanup(func() { _ = mounted.Close(context.Background()) })
	}
	w.start()
	w.open = func() velaHome {
		t.Helper()
		request, answered := context.WithCancel(ctx)
		defer answered()
		r := httptest.NewRequest(http.MethodGet, "/vela/v0/bootstrap", nil).WithContext(request)
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("X-Vela-Device-Id", "saved-rows")
		rec := httptest.NewRecorder()
		inst.Handler().ServeHTTP(rec, r)
		var body struct {
			Rows []struct {
				Name  string
				Items []struct{ Title velaHomeCard }
			}
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("Home: %d %s", rec.Code, rec.Body)
		}
		home := velaHome{}
		for _, row := range body.Rows {
			for _, item := range row.Items {
				home[row.Name] = append(home[row.Name], item.Title)
			}
		}
		return home
	}
	return w
}

// save opens Home until its rows are saved.
func (w *velaSavedRows) save(t *testing.T) {
	t.Helper()
	w.settle(t)
	if err := w.a.personalize.Rebuild(t.Context(), w.viewer); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		w.open()
		w.settle(t)
	}
	var saved int
	if err := w.a.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM mediabrowser_personal_home WHERE protocol='vela-rows'").Scan(&saved); err != nil || saved == 0 {
		t.Fatalf("the rows are not saved: %d, %v", saved, err)
	}
}

// settle waits for what is made behind the answers, and for nothing else.
func (w *velaSavedRows) settle(t *testing.T) {
	t.Helper()
	if !w.a.quiesce(t.Context(), 2*time.Minute) {
		t.Fatal("the work behind the answers did not finish")
	}
}

func savedRowsFilm(n int) core.RatingKey { return core.MovieKey(int64(90000 + n)) }

func (w *velaSavedRows) watch(t *testing.T, n int, minutes time.Duration) {
	t.Helper()
	// Some clocks stand still for a while, and films watched at the same time have no order.
	for start := time.Now().UnixNano(); time.Now().UnixNano() <= start; {
		runtime.Gosched()
	}
	if err := w.a.state.Progress(t.Context(), w.viewer.ID, savedRowsFilm(n), minutes*time.Minute, 100*time.Minute, "stopped"); err != nil {
		t.Fatal(err)
	}
	// Vela is answered once the position is stored.
	if stored := w.a.state.WatchWritesIdle(); stored != nil {
		<-stored
	}
}

func (w *velaSavedRows) love(t *testing.T, n int, on bool) {
	t.Helper()
	if _, err := w.a.favorites.Set(t.Context(), w.viewer, favorites.Subject{Kind: favorites.KindTitle, ID: savedRowsFilm(n).String()}, on); err != nil {
		t.Fatal(err)
	}
}

// What somebody did themselves is right at the very next opening, whether Vela went on or
// was started anew, and also when new rows were being made while they did it.
func TestVelaSavedRowsHaveWhatThePersonDidAtOnce(t *testing.T) {
	for _, how := range []string{"while Vela runs", "after a start", "while new rows are made"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel() // each waits for the model to follow what was watched
			w := newVelaSavedRows(t)
			w.watch(t, 1, 20)
			w.watch(t, 2, 30)
			w.watch(t, 3, 40)
			w.love(t, 4, true)
			w.save(t)
			added := 10
			// next does something and opens Home once, without any waiting in between.
			next := func(act func()) velaHome {
				t.Helper()
				switch how {
				case "after a start":
					act()
					w.start()
				case "while new rows are made":
					added++
					w.add(added)
					w.open()
					act()
				default:
					act()
				}
				return w.open()
			}
			check := func(what string, home velaHome, row string, want ...string) {
				t.Helper()
				if got := home.names(row); !slices.Equal(got, want) {
					t.Errorf("%s: %q has %v, want %v", what, row, got, want)
				}
			}
			card := func(home velaHome, row, name string) velaHomeCard {
				t.Helper()
				for _, card := range home[row] {
					if card.Name == name {
						return card
					}
				}
				t.Fatalf("%s is not in %q: %v", name, row, home.names(row))
				return velaHomeCard{}
			}
			check("at first", w.open(), rowContinue, "Film 03", "Film 02", "Film 01")

			home := next(func() { w.watch(t, 1, 50) })
			check("a film was watched further", home, rowContinue, "Film 01", "Film 03", "Film 02")
			if at := card(home, rowContinue, "Film 01").Watch.PositionSeconds; at != 3000 {
				t.Errorf("its position is %v s, want 3000", at)
			}
			home = next(func() { w.watch(t, 3, 99) })
			check("a film was finished", home, rowContinue, "Film 01", "Film 02")
			if !card(home, rowAdded, "Film 03").Watch.Played {
				t.Error("the finished film is not marked as watched on another row")
			}
			if !card(next(func() { w.love(t, 5, true) }), rowAdded, "Film 05").Watch.Favorite {
				t.Error("a new favorite is not marked")
			}
			if card(next(func() { w.love(t, 5, false) }), rowAdded, "Film 05").Watch.Favorite {
				t.Error("what is no favorite any more is still marked")
			}
			check("removed from Continue Watching", next(func() {
				if err := w.a.state.HideContinue(t.Context(), w.viewer.ID, savedRowsFilm(2)); err != nil {
					t.Fatal(err)
				}
			}), rowContinue, "Film 01")

			// Rows that were being made meanwhile bring nothing back.
			w.settle(t)
			check("once all is made", w.open(), rowContinue, "Film 01")
		})
	}
}

// A new film is on every row that it belongs on at the second opening, on which all rows are
// as if they had just been made.
func TestVelaSavedRowsHaveANewFilmAtTheSecondOpening(t *testing.T) {
	w := newVelaSavedRows(t)
	w.save(t)
	w.add(9)
	first := w.open()
	if got := first.names(rowAdded); len(got) != 6 {
		t.Fatalf("the opening right after does not show the saved rows: %v", got)
	}
	w.settle(t)
	second := w.open()
	if got := second.names(rowAdded); len(got) != 7 || !slices.Contains(got, "Film 09") {
		t.Errorf("the new film is missing at the second opening: %v", got)
	}
	if _, err := w.a.db.ExecContext(t.Context(), "DELETE FROM mediabrowser_personal_home"); err != nil {
		t.Fatal(err)
	}
	w.start()
	made := w.open()
	for _, row := range []string{rowContinue, rowFavorites, rowAdded, rowTopRated} {
		if !slices.Equal(second.names(row), made.names(row)) {
			t.Errorf("%q has %v at the second opening, and %v when it is made new", row, second.names(row), made.names(row))
		}
	}
}
