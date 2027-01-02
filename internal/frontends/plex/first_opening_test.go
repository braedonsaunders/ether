package plex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plexguid"
	"github.com/braedonsaunders/ether/internal/plexmeta"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	openFilm    = "5d7768265af944001f1f6976"
	openTwin    = "5d7768265af944001f1f6977"
	openShow    = "5d9c086fe9d5a1001f4e6a01"
	openSeason  = "602e67d61d3358002c411c01"
	openEpisode = "5d9c1275e9d5a1001f4ff001"
	openActor   = "5d77682654f42c001f8c2650"
)

// openingPlex is Plex's metadata provider for one film and one series.
type openingPlex struct {
	*httptest.Server
	mu    sync.Mutex
	asked map[string]int
	hold  chan struct{} // not nil: nothing is answered until it closes
	down  bool
	twin  bool // a second record claims the film
}

func newOpeningPlex(t *testing.T) *openingPlex {
	p := &openingPlex{asked: map[string]int{}}
	person := fmt.Sprintf(`"Role":[{"id":%q,"tag":"Mara Voss","role":"The Narrator","Guid":[{"id":"tmdb://819"}]}]`, openActor)
	film := `{"guid":"plex://movie/` + openFilm + `","type":"movie","title":"Fjord Harbor","year":1999,"contentRating":"R","rating":7.9,"audienceRating":9.6,"ratingImage":"rottentomatoes://image.rating.ripe","audienceRatingImage":"rottentomatoes://image.rating.upright","Guid":[{"id":"tmdb://550"}],` + person + `}`
	show := `{"guid":"plex://show/` + openShow + `","type":"show","title":"Boundary Bay","year":2008,"audienceRating":9.7,"audienceRatingImage":"rottentomatoes://image.rating.upright","Guid":[{"id":"tmdb://1396"}],` + person + `}`
	season := `{"guid":"plex://season/` + openSeason + `","type":"season","index":1,"title":"Season 1"}`
	episode := `{"guid":"plex://episode/` + openEpisode + `","type":"episode","index":1,"parentIndex":1,"title":"Pilot","audienceRating":9.1,"audienceRatingImage":"themoviedb://image.rating",` + person + `}`
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		what := strings.TrimPrefix(r.URL.Path, "/library/metadata/")
		p.mu.Lock()
		p.asked[what]++
		hold, down, twin := p.hold, p.down, p.twin
		p.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		body := map[string]string{openFilm: film, openShow: show, openShow + "/children": season, openSeason + "/children": episode, openEpisode: episode}[what]
		if what == "matches" {
			body = film
			if r.URL.Query().Get("type") == "2" {
				body = show
			}
		}
		if other := strings.ReplaceAll(film, openFilm, openTwin); twin && what == "matches" {
			body = film + "," + other
		} else if twin && what == openTwin {
			body = other
		}
		if body == "" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"MediaContainer":{"Metadata":[`+body+`]}}`)
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *openingPlex) set(hold chan struct{}, down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hold, p.down = hold, down
}

func (p *openingPlex) requests() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]int{}
	for k, n := range p.asked {
		out[k] = n
	}
	return out
}

func openingFixture(t *testing.T, plex *openingPlex, wait time.Duration) (*fixture, *plexguid.Service) {
	db := store.OpenTest(t)
	for _, row := range []core.Title{fightClub, breakingBad} {
		if _, err := db.Exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,year,detail,detail_at,fetched_at) VALUES(?,?,?,?,?,1,1000,1000) ON CONFLICT(key) DO NOTHING`,
			int64(row.Key), string(row.Type), row.IDs.TMDB, row.Title, row.Year); err != nil {
			t.Fatal(err)
		}
	}
	token := func() string { return "fixture" }
	var pg *plexguid.Service
	meta := plexmeta.New(db, plexmeta.Options{BaseURL: plex.URL, HTTP: plex.Client(), Token: token, Background: true,
		Enabled: func() bool { return true },
		GUID:    func(ctx context.Context, k core.RatingKey) string { return pg.Cached(ctx, k) },
	})
	pg = plexguid.New(db, plexguid.Options{BaseURL: plex.URL, HTTP: plex.Client(), Token: token, Background: true,
		Record: func(ctx context.Context, k core.RatingKey, guid string, record json.RawMessage) {
			if err := meta.Keep(ctx, k, guid, record); err != nil {
				t.Errorf("ratings of %v not stored: %v", k, err)
			}
		},
	})
	t.Cleanup(func() { pg.Close(); meta.Close() })
	f := newFixture()
	t.Cleanup(func() { f.srv.Close() })
	f.setDB(db)
	for _, k := range []core.RatingKey{fightClub.Key, breakingBad.Key, bbE1.Key} {
		title := f.catalog.titles[k]
		title.Cast = []core.Person{{TMDB: 819, Name: "Mara Voss", Role: "The Narrator"}}
		f.catalog.titles[k] = title
	}
	f.srv.openingWait = wait
	f.srv.setPlexGUID(pg)
	f.srv.setPlexMeta(meta)
	return f, pg
}

func openPage(t *testing.T, f *fixture, k core.RatingKey) string {
	t.Helper()
	rec := f.get(t, "/library/metadata/"+k.String()+"?includeExtras=1&includeRelated=1", jsonAccept...)
	if rec.Code != http.StatusOK {
		t.Fatalf("page = %d %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func missingFrom(page, guid string) (missing []string) {
	for _, want := range []string{`"guid":"` + guid + `"`, `"tagKey":"` + openActor + `"`, `"audienceRating":9`} {
		if !strings.Contains(page, want) {
			missing = append(missing, want)
		}
	}
	return missing
}

// The page a title is opened on for the first time has its identity, cast and
// ratings, for one request of its record. The next one asks nothing.
func TestFirstOpeningIsComplete(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  core.RatingKey
		guid string
		asks string
	}{
		{"film", fightClub.Key, "plex://movie/" + openFilm, fmt.Sprint(map[string]int{"matches": 1, openFilm: 1})},
		{"series", breakingBad.Key, "plex://show/" + openShow, fmt.Sprint(map[string]int{"matches": 1, openShow: 1})},
		{"episode", bbE1.Key, "plex://episode/" + openEpisode, fmt.Sprint(map[string]int{"matches": 1, openShow: 1, openShow + "/children": 1, openSeason + "/children": 1, openEpisode: 1})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plex := newOpeningPlex(t)
			f, _ := openingFixture(t, plex, time.Hour)
			page := openPage(t, f, tc.key)
			if missing := missingFrom(page, tc.guid); missing != nil {
				t.Errorf("the first opening has no %v: %s", missing, page)
			}
			if missing := missingFrom(openPage(t, f, tc.key), tc.guid); missing != nil {
				t.Errorf("the second opening has no %v", missing)
			}
			asked := plex.requests()
			delete(asked, openSeason) // its texts are fetched behind the page
			if got := fmt.Sprint(asked); got != tc.asks {
				t.Errorf("Plex was asked %s, want %s", got, tc.asks)
			}
		})
	}
}

// A Plex that doesn't answer holds a page only as long as the wait. What was
// begun goes on, so the next opening is complete without asking again.
func TestFirstOpeningOutlastsSlowPlex(t *testing.T) {
	plex := newOpeningPlex(t)
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	plex.set(hold, false)
	f, pg := openingFixture(t, plex, time.Nanosecond)
	if page := openPage(t, f, fightClub.Key); strings.Contains(page, "plex://movie/") {
		t.Fatalf("an identity without an answer: %s", page)
	}
	running := pg.BeginOpen(t.Context(), fightClub.Key)
	if running == nil {
		t.Fatal("the lookup ended with the page")
	}
	release()
	<-running
	page := openPage(t, f, fightClub.Key)
	if missing := missingFrom(page, "plex://movie/"+openFilm); missing != nil {
		t.Errorf("the next opening has no %v: %s", missing, page)
	}
	if got, want := fmt.Sprint(plex.requests()), fmt.Sprint(map[string]int{"matches": 1, openFilm: 1}); got != want {
		t.Errorf("Plex was asked %s, want %s", got, want)
	}
}

// A Plex that fails is no answer: the page opens, and the next opening asks.
func TestFirstOpeningAfterPlexWasDown(t *testing.T) {
	plex := newOpeningPlex(t)
	plex.set(nil, true)
	f, _ := openingFixture(t, plex, time.Hour)
	openPage(t, f, fightClub.Key)
	plex.set(nil, false)
	page := openPage(t, f, fightClub.Key)
	if missing := missingFrom(page, "plex://movie/"+openFilm); missing != nil {
		t.Errorf("the next opening has no %v: %s", missing, page)
	}
}

// An answer that proves nothing hardly does so the next time. The page waits
// for it once. It is asked for again behind the page.
func TestFirstOpeningOfAnAmbiguousTitle(t *testing.T) {
	plex := newOpeningPlex(t)
	plex.twin = true
	f, pg := openingFixture(t, plex, time.Hour)
	openPage(t, f, fightClub.Key)
	pg.Wait()

	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	plex.set(hold, false)
	openPage(t, f, fightClub.Key) // comes back although Plex doesn't answer

	plex.mu.Lock()
	plex.twin = false
	plex.mu.Unlock()
	release()
	pg.Wait()
	openPage(t, f, fightClub.Key)
	pg.Wait()
	page := openPage(t, f, fightClub.Key)
	if missing := missingFrom(page, "plex://movie/"+openFilm); missing != nil {
		t.Errorf("once Plex tells them apart, the page has no %v: %s", missing, page)
	}
}

// Plex can rate a title above what a viewer may see. The page that learns it
// isn't shown to them.
func TestFirstOpeningHoldsTheViewersLimit(t *testing.T) {
	plex := newOpeningPlex(t)
	f, _ := openingFixture(t, plex, time.Hour)
	film := f.catalog.titles[fightClub.Key]
	film.ContentRating = "PG"
	f.catalog.titles[film.Key] = film
	f.srv.testAuth().users["kid"] = core.User{ID: 30, Username: "kid", MaxContentRating: "PG"}
	rec := f.get(t, "/library/metadata/"+film.Key.String()+"?includeExtras=1", "X-Plex-Token", "kid")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("page = %d %s", rec.Code, rec.Body.String())
	}
}

// Lists look nothing up.
func TestListsAskPlexNothing(t *testing.T) {
	plex := newOpeningPlex(t)
	f, pg := openingFixture(t, plex, time.Hour)
	for _, path := range []string{"/hubs", "/library/sections/1/all?type=1", "/hubs/search?query=fjord",
		"/library/metadata/" + breakingBad.Key.String() + "/children"} {
		if rec := f.get(t, path, jsonAccept...); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d", path, rec.Code)
		}
	}
	pg.Wait()
	if got := plex.requests(); len(got) != 0 {
		t.Errorf("lists asked Plex %v", got)
	}
}
