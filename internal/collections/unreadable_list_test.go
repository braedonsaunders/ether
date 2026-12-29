package collections

// H17: only a readable, really empty list may empty anything. An answer
// that is no list, or in which not one entry can be read, is a failed sync.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func unreadableWebService(t *testing.T, body string) *Service {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	now := time.Now
	return &Service{
		web:   newWebClient(server.Client(), "Ether/test", now),
		bases: ExternalBases{StevenLu: server.URL, MDBList: server.URL, AniListAPI: server.URL},
		now:   now, log: slog.Default(),
	}
}

func TestUnreadableStevenLuFailsReadableEmptyStands(t *testing.T) {
	for _, body := range []string{"", "null", "[{}]"} {
		s := unreadableWebService(t, body)
		if _, err := s.fetchStevenLu(context.Background(), ""); err == nil {
			t.Fatalf("StevenLu body %q read as a list", body)
		}
	}
	s := unreadableWebService(t, "[]")
	refs, err := s.fetchStevenLu(context.Background(), "")
	if err != nil || len(refs) != 0 {
		t.Fatalf("readable empty StevenLu list: refs=%v err=%v", refs, err)
	}
	s = unreadableWebService(t, `[{"title":"Film","tmdb_id":7}]`)
	refs, err = s.fetchStevenLu(context.Background(), "")
	if err != nil || len(refs) != 1 || refs[0].TMDB != 7 {
		t.Fatalf("good StevenLu entry lost: refs=%+v err=%v", refs, err)
	}
}

func TestUnreadableMDBListFailsReadableEmptyStands(t *testing.T) {
	for _, body := range []string{"", "null", "[{}]", `{"items":[{}]}`} {
		s := unreadableWebService(t, body)
		if _, err := s.fetchMDBListJSON(context.Background(), s.bases.MDBList, "/x/json", url.Values{}, false); err == nil {
			t.Fatalf("MDBList body %q read as a list", body)
		}
	}
	s := unreadableWebService(t, "[]")
	refs, err := s.fetchMDBListJSON(context.Background(), s.bases.MDBList, "/x/json", url.Values{}, false)
	if err != nil || len(refs) != 0 {
		t.Fatalf("readable empty MDBList: refs=%v err=%v", refs, err)
	}
	s = unreadableWebService(t, `[{"tmdb_id":9,"title":"Film","mediatype":"movie"}]`)
	refs, err = s.fetchMDBListJSON(context.Background(), s.bases.MDBList, "/x/json", url.Values{}, false)
	if err != nil || len(refs) != 1 || refs[0].TMDB != 9 {
		t.Fatalf("good MDBList entry lost: refs=%+v err=%v", refs, err)
	}
}

func TestUnreadableAniListFailsReadableEmptyStands(t *testing.T) {
	s := unreadableWebService(t, `{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[{"name":"Watching","entries":[{}]}]}}}`)
	s.anime.ids = map[int64]animeIDs{1: {show: 1}}
	s.anime.loaded = s.now()
	if _, err := s.fetchAniList(context.Background(), "https://anilist.co/user/kai/animelist"); err == nil {
		t.Fatal("AniList list with no readable entry read as a list")
	}
	s = unreadableWebService(t, `{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[{"name":"Watching","entries":[]}]}}}`)
	s.anime.ids = map[int64]animeIDs{1: {show: 1}}
	s.anime.loaded = s.now()
	refs, err := s.fetchAniList(context.Background(), "https://anilist.co/user/kai/animelist")
	if err != nil || len(refs) != 0 {
		t.Fatalf("readable empty AniList list: refs=%v err=%v", refs, err)
	}
}

type unreadableTMDB struct{ body string }

func (f unreadableTMDB) GetJSON(_ context.Context, _ string, _ url.Values, out any) error {
	return json.Unmarshal([]byte(f.body), out)
}

func TestUnreadableTMDBUserListKeepsStoredTitles(t *testing.T) {
	mk := func(body string) *Gather {
		now := time.Now()
		s := &Service{api: newTMDBAPI(unreadableTMDB{body}, func() time.Time { return now }), now: func() time.Time { return now }}
		return &Gather{Ctx: context.Background(), Svc: s, Src: core.CollectionSource{URL: "https://www.themoviedb.org/list/5"}, now: now}
	}
	for _, body := range []string{"null", `{"results":[{}],"total_pages":1}`} {
		g := mk(body)
		tmdbUserListKind{}.Gather(g)
		if !g.Res.incomplete || g.Res.keepWhy == "" {
			t.Fatalf("TMDB user list body %q did not keep stored titles: %+v", body, g.Res)
		}
	}
	g := mk(`{"results":[],"total_pages":1,"total_results":0}`)
	tmdbUserListKind{}.Gather(g)
	if g.Res.incomplete || len(g.Res.keys) != 0 {
		t.Fatalf("readable empty TMDB user list: %+v", g.Res)
	}
	g = mk(`{"results":[{"id":3,"media_type":"movie"}],"total_pages":1}`)
	tmdbUserListKind{}.Gather(g)
	if g.Res.incomplete || len(g.Res.keys) != 1 {
		t.Fatalf("good TMDB user list entry lost: %+v", g.Res)
	}
	// Only entries of a kind the list does not take, each with an ID:
	// read, so the empty answer stands.
	g = mk(`{"results":[{"id":3,"media_type":"person"}],"total_pages":1}`)
	tmdbUserListKind{}.Gather(g)
	if g.Res.incomplete || len(g.Res.keys) != 0 {
		t.Fatalf("person-only TMDB user list refused: %+v", g.Res)
	}
}

func TestUnreadableDiscoverPageFailsReadableEmptyStands(t *testing.T) {
	mk := func(body string) *tmdbAPI {
		return newTMDBAPI(unreadableTMDB{body}, time.Now)
	}
	for _, body := range []string{"null", `{"results":[{}],"total_results":1,"total_pages":1}`} {
		if _, _, err := mk(body).discoverPages(context.Background(), "movie", url.Values{}, 10, 1); err == nil {
			t.Fatalf("discover body %q read as results", body)
		}
	}
	out, _, err := mk(`{"results":[],"total_results":0,"total_pages":0}`).discoverPages(context.Background(), "movie", url.Values{}, 10, 1)
	if err != nil || len(out) != 0 {
		t.Fatalf("readable empty discover answer: out=%v err=%v", out, err)
	}
	// Only adult entries, each with an ID: read and rightly left out, so
	// the empty answer stands.
	out, _, err = mk(`{"results":[{"id":5,"title":"Adults Only","adult":true}],"total_results":1,"total_pages":1}`).discoverPages(context.Background(), "movie", url.Values{}, 10, 1)
	if err != nil || len(out) != 0 {
		t.Fatalf("adult-only discover answer refused: out=%v err=%v", out, err)
	}
}

// Entries of known other Trakt kinds with an identity were read; a bare
// kind with no ID and no title was not.
func TestUnreadableTraktKindsNeedIdentity(t *testing.T) {
	fetch := func(t *testing.T, body string) error {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, body)
		}))
		t.Cleanup(server.Close)
		s := &Service{web: newWebClient(server.Client(), "Ether/test", time.Now), bases: ExternalBases{TraktAPI: server.URL},
			traktCfg: func() config.Trakt { return config.Trakt{ClientID: "client-123"} }}
		_, err := s.fetchTrakt(context.Background(), longListSources["Trakt"].URL, listWant{})
		return err
	}
	for _, body := range []string{`[{"type":"movie"}]`, `[{"type":"movie","movie":{}}]`, `[{"type":"person","person":{}}]`} {
		if err := fetch(t, body); err == nil {
			t.Fatalf("Trakt body %q read as a list", body)
		}
	}
	for _, body := range []string{
		`[{"type":"person","person":{"name":"A Person","ids":{"trakt":9}}}]`,
		`[{"type":"season","show":{"title":"Show","ids":{"tmdb":4}}}]`,
		`[{"type":"movie","movie":{"title":"Film"}}]`,
	} {
		if err := fetch(t, body); err != nil {
			t.Fatalf("Trakt body %q refused: %v", body, err)
		}
	}
}
