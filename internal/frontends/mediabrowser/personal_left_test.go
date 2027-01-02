package mediabrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// An app reads the list of the rows of Home, and then the titles of each. In between Home
// can become another one, such as the viewer's own after an update. A row that the app has
// from the list still has its titles then, those that the viewer may see now.
func TestARowOfTheListKeepsItsTitlesWhenHomeChanges(t *testing.T) {
	for _, protocol := range []string{"jellyfin", "emby"} {
		t.Run(protocol, func(t *testing.T) {
			titles := map[frontend.RatingKey]frontend.Title{}
			for i, name := range []string{"Apple", "Pear", "Plum"} {
				key := frontend.RatingKey(3 + i)
				titles[key] = frontend.Title{Key: key, Type: "movie", Title: name}
			}
			row := func(id string, keys ...frontend.RatingKey) frontend.Row {
				r := frontend.Row{ID: id, Title: id, Kind: "trending", Purpose: frontend.RowRecommendation}
				for _, key := range keys {
					title := titles[key]
					r.Entries = append(r.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title})
				}
				return r
			}
			var revision atomic.Uint64
			var hidden atomic.Bool
			exp := batchExperience{frontendtest.Experience{
				RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
					if revision.Load() == 0 {
						return []frontend.Row{row("home.general", 3, 4)}, nil
					}
					return []frontend.Row{row("home.own", 5)}, nil
				},
				UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
					return map[frontend.RatingKey]frontend.WatchStatus{}, nil
				},
			}, func(keys []frontend.RatingKey) []frontend.Title {
				var out []frontend.Title
				for _, key := range keys {
					if title, ok := titles[key]; ok && !(hidden.Load() && key == 4) {
						out = append(out, title)
					}
				}
				return out
			}}
			host := frontend.Host{Experience: exp, Sessions: frontendtest.Sessions{},
				RecommendationRevision: func(int64) uint64 { return revision.Load() },
				Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
					return &frontend.Viewer{ID: 1, Username: "ada"}, nil
				}}}
			var inst frontend.Instance
			var err error
			if protocol == "emby" {
				inst, err = (Emby{MachineID: "test"}).Mount(t.Context(), host)
			} else {
				inst, err = (Jellyfin{MachineID: "test"}).Mount(t.Context(), host)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer inst.Close(context.Background())
			titlesOf := func(id string) string {
				number := personalViewNumber(1, id)
				parent, err := ids.GUID(ids.View, number)
				if err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodGet, "/Items/Latest?ParentId="+parent+"&Limit=10", nil)
				r.Header.Set("X-Emby-Token", "grant")
				r.Header.Set("X-Emby-Device-Id", "living-room")
				inst.Handler().ServeHTTP(w, r)
				return w.Body.String()
			}
			if got := titlesOf("home.general"); !strings.Contains(got, "Apple") || !strings.Contains(got, "Pear") {
				t.Fatalf("the first list: %s", got)
			}
			revision.Store(1)
			hidden.Store(true)
			inst.(interface{ RefreshPersonalHome(int64) }).RefreshPersonalHome(1) // their own model is there
			// Hours later the app is opened again, and it has the list of before.
			keep := inst.(*instance)
			keep.personal.mu.Lock()
			for key, rows := range keep.personal.left {
				for n := range rows {
					rows[n].at = rows[n].at.Add(-24 * time.Hour)
				}
				keep.personal.left[key] = rows
			}
			keep.personal.mu.Unlock()
			if got := titlesOf("home.own"); !strings.Contains(got, "Plum") {
				t.Fatalf("the list of now: %s", got)
			}
			if got := titlesOf("home.general"); !strings.Contains(got, "Apple") || strings.Contains(got, "Pear") {
				t.Errorf("a row of the list from before: %s", got)
			}
			// They have watched something since: what is gone is gone.
			inst.(interface{ InvalidatePersonalHome(int64) }).InvalidatePersonalHome(1)
			if got := titlesOf("home.general"); strings.Contains(got, "Apple") {
				t.Errorf("a row that is empty on purpose: %s", got)
			}
			if got := titlesOf("home.never"); strings.Contains(got, "Apple") || strings.Contains(got, "Plum") {
				t.Errorf("a row that was in none: %s", got)
			}
		})
	}
}

// batchExperience reads titles as they may be seen now.
type batchExperience struct {
	frontendtest.Experience
	batch func([]frontend.RatingKey) []frontend.Title
}

func (e batchExperience) BatchTitles(_ context.Context, _ *frontend.Viewer, keys []frontend.RatingKey) ([]frontend.Title, error) {
	return e.batch(keys), nil
}

// Right after a start the app has the list from before it. The viewer's own rows are being
// made: until then their list stays, and whoever opens one of its rows waits for it.
func TestTheListFromBeforeStaysUntilTheOwnRowsAreThere(t *testing.T) {
	film := frontend.Title{Key: 5, Type: "movie", Title: "Plum"}
	general := frontend.Title{Key: 3, Type: "movie", Title: "Apple"}
	var own atomic.Bool
	exp := batchExperience{frontendtest.Experience{
		RowsFunc: func(ctx context.Context, _ frontend.RowRequest) ([]frontend.Row, error) {
			row := frontend.Row{ID: "home.own", Title: "Top 10 for You", Kind: "top-10", Purpose: frontend.RowRecommendation, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &film}}}
			if !own.Load() {
				core.ReportHomeWorkLater(ctx)
				row = frontend.Row{ID: "home.general", Title: "Popular", Kind: "popular", Purpose: frontend.RowRecommendation, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &general}}}
			}
			return []frontend.Row{row}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}, func(keys []frontend.RatingKey) (out []frontend.Title) {
		for _, key := range keys {
			for _, title := range []frontend.Title{film, general} {
				if title.Key == key {
					out = append(out, title)
				}
			}
		}
		return out
	}}
	number := personalViewNumber(1, "home.own")
	parent, err := ids.GUID(ids.View, number)
	if err != nil {
		t.Fatal(err)
	}
	gone := personalViewNumber(1, "home.gone")
	goneID, err := ids.GUID(ids.View, gone)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := encodeShelves([]personalShelf{{number: number, wireID: parent, name: "Top 10 for You", kind: "movies", count: 1},
		{number: gone, wireID: goneID, name: "New This Week", kind: "movies", count: 1, keys: []frontend.RatingKey{99}}})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), frontend.Host{Experience: exp, Sessions: frontendtest.Sessions{}, PersonalHomes: savedLists{saved},
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1, Username: "ada"}, nil
		}}})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(context.Background())
	get := func(path string) string {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Emby-Token", "grant")
		r.Header.Set("X-Emby-Device-Id", "living-room")
		inst.Handler().ServeHTTP(w, r)
		return w.Body.String()
	}
	for range 3 {
		if list := get("/UserViews"); !strings.Contains(list, "Top 10 for You") || strings.Contains(list, "Popular") || strings.Contains(list, "New This Week") {
			t.Fatalf("the list right after the start: %s", list)
		}
		inst.(interface{ RefreshPersonalHome(int64) }).RefreshPersonalHome(1)
	}
	titles := make(chan string)
	go func() { titles <- get("/Items/Latest?ParentId=" + parent + "&Limit=10") }()
	time.Sleep(20 * time.Millisecond) // it waits by now, or it finds them there
	own.Store(true)
	core.HomeWorkSettled()
	if got := <-titles; !strings.Contains(got, "Plum") {
		t.Errorf("a row of that list: %s", got)
	}
}

// savedLists is the list that was saved before the start.
type savedLists struct{ body []byte }

func (s savedLists) LoadPersonalHome(context.Context, string, int64, string) ([]byte, error) {
	return s.body, nil
}

func (savedLists) SavePersonalHome(context.Context, string, int64, string, []byte) error { return nil }

func (savedLists) PersonalHomeViewers(context.Context) ([]core.User, error) { return nil, nil }

// After a start the app gets the list from before it, and Home may have other rows by now:
// it is another day. Every row of the list has titles when it is opened, and one that
// nothing is left of isn't in it. A list that was saved without the titles of its rows is
// not given out.
func TestEveryRowOfTheListFromBeforeTheStartHasTitles(t *testing.T) {
	titles := map[frontend.RatingKey]frontend.Title{}
	for key := frontend.RatingKey(1); key <= 9; key++ {
		titles[key] = frontend.Title{Key: key, Type: "movie", Title: fmt.Sprintf("Film %d", key)}
	}
	exp := batchExperience{frontendtest.Experience{
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			film := titles[1]
			return []frontend.Row{{ID: "home.today", Title: "Today", Kind: "trending", Purpose: frontend.RowRecommendation, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &film}}}}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}, func(keys []frontend.RatingKey) (out []frontend.Title) {
		for _, key := range keys {
			if title, ok := titles[key]; ok {
				out = append(out, title)
			}
		}
		return out
	}}
	yesterday := func(name string, keys ...frontend.RatingKey) personalShelf {
		number := personalViewNumber(1, name)
		wire, err := ids.GUID(ids.View, number)
		if err != nil {
			t.Fatal(err)
		}
		return personalShelf{number: number, wireID: wire, name: name, kind: "movies", count: 5, keys: keys}
	}
	whole, err := encodeShelves([]personalShelf{yesterday("Mysteries", 2, 3, 4, 5), yesterday("Thrillers", 91, 92, 93, 6), yesterday("Gone", 94, 95, 96, 97, 98)})
	if err != nil {
		t.Fatal(err)
	}
	names, err := encodeShelves([]personalShelf{yesterday("Mysteries"), yesterday("Thrillers")})
	if err != nil {
		t.Fatal(err)
	}
	for _, protocol := range []string{"jellyfin", "emby"} {
		for _, test := range []struct {
			name, form string
			body       []byte
			want       []string
		}{
			{"with titles", "designer-v4", whole, []string{"Mysteries", "Thrillers"}},
			{"names only", "designer-v3", names, []string{"Today"}},
		} {
			t.Run(protocol+" "+test.name, func(t *testing.T) {
				host := frontend.Host{Experience: exp, Sessions: frontendtest.Sessions{}, PersonalHomes: listsOfForm{savedLists{test.body}, test.form},
					Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
						return &frontend.Viewer{ID: 1, Username: "ada"}, nil
					}}}
				var inst frontend.Instance
				var err error
				if protocol == "emby" {
					inst, err = (Emby{MachineID: "test"}).Mount(t.Context(), host)
				} else {
					inst, err = (Jellyfin{MachineID: "test"}).Mount(t.Context(), host)
				}
				if err != nil {
					t.Fatal(err)
				}
				defer inst.Close(context.Background())
				get := func(path string) string {
					w := httptest.NewRecorder()
					r := httptest.NewRequest(http.MethodGet, path, nil)
					r.Header.Set("X-Emby-Token", "grant")
					r.Header.Set("X-Emby-Device-Id", "living-room")
					inst.Handler().ServeHTTP(w, r)
					return w.Body.String()
				}
				var list struct{ Items []struct{ Id, Name string } }
				if err := json.Unmarshal([]byte(get("/UserViews")), &list); err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, row := range list.Items {
					got = append(got, row.Name)
					if titles := get("/Items/Latest?ParentId=" + row.Id + "&Limit=10"); !strings.Contains(titles, "Film ") {
						t.Errorf("%s is empty: %s", row.Name, titles)
					}
				}
				if !slices.Equal(got, test.want) {
					t.Errorf("the list is %q, want %q", got, test.want)
				}
			})
		}
	}
}

// listsOfForm has the saved list only for those who ask for its form.
type listsOfForm struct {
	savedLists
	form string
}

func (s listsOfForm) LoadPersonalHome(ctx context.Context, protocol string, viewer int64, config string) ([]byte, error) {
	if !strings.HasPrefix(config, s.form+"\n") {
		return nil, nil
	}
	return s.savedLists.LoadPersonalHome(ctx, protocol, viewer, config)
}

// The list from before the start is given out until Home has been read. It doesn't wait for a
// busy disk to say which of its rows are empty by now. And as long as it is given out its rows
// can be opened, also when the viewer has done something since; after that they are gone.
func TestTheListFromBeforeTheStartIsGivenOutAtOnce(t *testing.T) {
	home := make(chan struct{})
	var busy atomic.Bool
	busy.Store(true)
	film := frontend.Title{Key: 1, Type: "movie", Title: "Film 1"}
	exp := busyExperience{batchExperience{frontendtest.Experience{
		RowsFunc: func(ctx context.Context, _ frontend.RowRequest) ([]frontend.Row, error) {
			select {
			case <-home:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []frontend.Row{{ID: "home.today", Title: "Today", Kind: "trending", Purpose: frontend.RowRecommendation, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &film}}}}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}, func([]frontend.RatingKey) []frontend.Title { return []frontend.Title{film} }}, &busy}
	number := personalViewNumber(1, "home.yesterday")
	parent, err := ids.GUID(ids.View, number)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := encodeShelves([]personalShelf{{number: number, wireID: parent, name: "Yesterday", kind: "movies", count: 1, keys: []frontend.RatingKey{1}}})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), frontend.Host{Experience: exp, Sessions: frontendtest.Sessions{}, PersonalHomes: savedLists{saved},
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1, Username: "ada"}, nil
		}}})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(context.Background())
	get := func(path string) string {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Emby-Token", "grant")
		r.Header.Set("X-Emby-Device-Id", "living-room")
		inst.Handler().ServeHTTP(w, r)
		return w.Body.String()
	}
	if list := get("/UserViews"); !strings.Contains(list, "Yesterday") {
		t.Fatalf("the list while the disk is busy: %s", list)
	}
	busy.Store(false)
	inst.(interface{ InvalidatePersonalHome(int64) }).InvalidatePersonalHome(1)
	if list := get("/UserViews"); !strings.Contains(list, "Yesterday") {
		t.Fatalf("the list after they have done something: %s", list)
	}
	latest := "/Items/Latest?ParentId=" + parent + "&Limit=10"
	if titles := get(latest); !strings.Contains(titles, "Film 1") {
		t.Errorf("a row of the list that was just given out: %s", titles)
	}
	close(home)
	for list := get("/UserViews"); !strings.Contains(list, "Today"); list = get("/UserViews") {
		if t.Context().Err() != nil {
			t.Fatal("Home was never read")
		}
		time.Sleep(time.Millisecond)
	}
	if titles := get(latest); strings.Contains(titles, "Film 1") {
		t.Errorf("a row that is empty on purpose: %s", titles)
	}
}

// busyExperience has a disk that answers nothing while it is busy.
type busyExperience struct {
	batchExperience
	busy *atomic.Bool
}

func (e busyExperience) BatchTitles(ctx context.Context, v *frontend.Viewer, keys []frontend.RatingKey) ([]frontend.Title, error) {
	if e.busy.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return e.batchExperience.BatchTitles(ctx, v, keys)
}

// Right after a start the titles of a row come from the disk one by one. An app that asks
// for the first twelve of a long row waits for those and no others.
func TestARowFromBeforeAStartReadsNoMoreThanItIsAskedFor(t *testing.T) {
	for _, protocol := range []string{"jellyfin", "emby"} {
		t.Run(protocol, func(t *testing.T) {
			var keys []frontend.RatingKey
			for n := range 45 {
				keys = append(keys, frontend.RatingKey(100+n))
			}
			var read []frontend.RatingKey
			var stuck, counts atomic.Bool // the disk gives no more than the first few
			started := make(chan struct{})
			exp := leftExperience{Experience: frontendtest.Experience{
				RowsFunc: func(ctx context.Context, _ frontend.RowRequest) ([]frontend.Row, error) {
					select { // Home is still being made
					case <-started:
					case <-ctx.Done():
					}
					return nil, context.Canceled
				},
				UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
					return map[frontend.RatingKey]frontend.WatchStatus{}, nil
				},
			}, batch: func(ctx context.Context, asked []frontend.RatingKey) (out []frontend.Title, _ error) {
				if stuck.Load() && len(read) > 0 {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				read = append(read, asked...)
				if _, ok := core.CardCountsUntil(ctx); ok {
					counts.Store(true)
				}
				for _, key := range asked {
					if key != 101 { // they may not see it any more
						out = append(out, frontend.Title{Key: key, Type: "movie", Title: fmt.Sprint("Film ", key)})
					}
				}
				return out, nil
			}}
			number := personalViewNumber(1, "home.trending")
			parent, err := ids.GUID(ids.View, number)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := encodeShelves([]personalShelf{{number: number, wireID: parent, name: "Trending Now", kind: "movies", count: 45, keys: keys}})
			if err != nil {
				t.Fatal(err)
			}
			host := frontend.Host{Experience: exp, Sessions: frontendtest.Sessions{}, PersonalHomes: savedLists{saved},
				Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
					return &frontend.Viewer{ID: 1, Username: "ada"}, nil
				}}}
			var inst frontend.Instance
			if protocol == "emby" {
				inst, err = (Emby{MachineID: "test"}).Mount(t.Context(), host)
			} else {
				inst, err = (Jellyfin{MachineID: "test"}).Mount(t.Context(), host)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer inst.Close(context.Background())
			defer close(started)
			get := func(ctx context.Context, path string) (names []string) {
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
				r.Header.Set("X-Emby-Token", "grant")
				r.Header.Set("X-Emby-Device-Id", "living-room")
				inst.Handler().ServeHTTP(w, r)
				if !strings.HasPrefix(path, "/Items/Latest") {
					return nil
				}
				var page []struct{ Name string }
				if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
					t.Fatalf("%d %s: %v", w.Code, w.Body.String(), err)
				}
				for _, item := range page {
					names = append(names, item.Name)
				}
				return names
			}
			get(t.Context(), "/UserViews")
			read = nil // the list has looked whether the row still has any
			names := get(t.Context(), "/Items/Latest?ParentId="+parent+"&Limit=12")
			if len(names) != 12 || names[0] != "Film 100" || names[1] != "Film 102" || names[11] != "Film 112" {
				t.Errorf("the first twelve: %q", names)
			}
			if len(read) > 16 {
				t.Errorf("read %d titles for a row of twelve", len(read))
			}
			read = nil
			stuck.Store(true)
			short, stop := context.WithTimeout(t.Context(), leftTitlesSpare+500*time.Millisecond)
			defer stop()
			if names := get(short, "/Items/Latest?ParentId="+parent+"&Limit=12"); len(names) != 3 {
				t.Errorf("what is there when the time is up: %q", names)
			}
			if !counts.Load() {
				t.Error("the row waits for the numbers of its series until it is refused")
			}
		})
	}
}

type leftExperience struct {
	frontendtest.Experience
	batch func(context.Context, []frontend.RatingKey) ([]frontend.Title, error)
}

func (e leftExperience) BatchTitles(ctx context.Context, _ *frontend.Viewer, keys []frontend.RatingKey) ([]frontend.Title, error) {
	return e.batch(ctx, keys)
}

// Infuse has the films and the series of a mixed row as two folders. When Home has other rows
// by now, each of them still has its own titles, and only those.
func TestHalvesOfAMixedRowKeepTheirTitlesWhenHomeChanges(t *testing.T) {
	mixed := splitRow("home.mixed", frontend.RowRecommendation, 2, 2, false)
	titles := map[frontend.RatingKey]frontend.Title{}
	for _, entry := range mixed.Entries {
		titles[entry.Title.Key] = *entry.Title
	}
	var revision atomic.Uint64
	var asked atomic.Int32
	exp := batchExperience{frontendtest.Experience{
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			if revision.Load() == 0 {
				return []frontend.Row{mixed}, nil
			}
			return []frontend.Row{splitRow("home.own", frontend.RowRecommendation, 1, 0, false)}, nil
		},
	}, func(keys []frontend.RatingKey) []frontend.Title {
		var out []frontend.Title
		for _, key := range keys {
			asked.Add(1)
			out = append(out, titles[key])
		}
		return out
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), frontend.Host{Experience: exp, Sessions: frontendtest.Sessions{},
		RecommendationRevision: func(int64) uint64 { return revision.Load() },
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1, Username: "ada"}, nil
		}}})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(context.Background())
	views := splitViews(t, inst, infuseAgent, "en")
	if len(views) != 2 {
		t.Fatalf("the mixed row is %+v in Infuse, want its two halves", views)
	}
	revision.Store(1)
	inst.(interface{ RefreshPersonalHome(int64) }).RefreshPersonalHome(1)
	latest := func(id string) (names []string) {
		var items []struct{ Name string }
		readSplit(t, inst, infuseAgent, "en", "/Items/Latest?Limit=10&ParentId="+id, &items)
		for _, item := range items {
			names = append(names, item.Name)
		}
		return names
	}
	own, err := ids.GUID(ids.View, personalViewNumber(1, "home.own"))
	if err != nil {
		t.Fatal(err)
	}
	if got := latest(own); !slices.Equal(got, []string{"Movie 1"}) { // waits for the Home of now
		t.Fatalf("the row of now has %q", got)
	}
	asked.Store(0)
	for n, want := range []string{"Movie", "Show"} {
		if got := latest(views[n].ID); !slices.Equal(got, []string{want + " 1", want + " 2"}) {
			t.Errorf("%s has %q", views[n].Name, got)
		}
	}
	if got := asked.Load(); got != 4 {
		t.Errorf("%d titles read for both halves, want each half to read its own two", got)
	}
}
