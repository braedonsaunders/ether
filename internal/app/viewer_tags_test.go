package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/safety"
)

// A viewer allowed only titles tagged "kids" sees and plays the tagged
// titles and their episodes on Plex and Jellyfin, and nothing untagged.
func TestAllowedTagsViewerOnPlexAndJellyfin(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	rel := time.Date(2015, 5, 1, 0, 0, 0, 0, time.UTC)
	taggedMovie := core.Title{Key: core.MovieKey(9201), Type: core.TypeMovie, IDs: core.IDs{TMDB: 9201}, Title: "Brightmeadow Picnic", Released: rel, Year: 2015, ContentRating: "G", VoteCount: 50, Rating: 7, Popularity: 9}
	plainMovie := core.Title{Key: core.MovieKey(9202), Type: core.TypeMovie, IDs: core.IDs{TMDB: 9202}, Title: "Brightmeadow Heist", Released: rel, Year: 2015, ContentRating: "G", VoteCount: 50, Rating: 7, Popularity: 8}
	taggedShow := core.Title{Key: core.ShowKey(9203), Type: core.TypeShow, IDs: core.IDs{TMDB: 9203}, Title: "Brightmeadow Friends", Released: rel, Year: 2015, ContentRating: "TV-G", VoteCount: 50, Rating: 7, Popularity: 7}
	plainShow := core.Title{Key: core.ShowKey(9204), Type: core.TypeShow, IDs: core.IDs{TMDB: 9204}, Title: "Brightmeadow Nights", Released: rel, Year: 2015, ContentRating: "TV-G", VoteCount: 50, Rating: 7, Popularity: 6}
	for _, title := range []core.Title{taggedMovie, plainMovie, taggedShow, plainShow} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	if res, err := a.catalog.BulkTags(ctx, []core.RatingKey{taggedMovie.Key, taggedShow.Key}, []string{"Kids"}, nil); err != nil || res.Changed != 2 {
		t.Fatalf("tagging: %+v %v", res, err)
	}

	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(ctx, "kidtags", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.safety.Put(ctx, id, safety.Policy{AllowedTags: []string{"kids"}}); err != nil {
		t.Fatal(err)
	}
	u, err := a.users.ActiveUser(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	// The play gate: the production title predicate on what the catalogue
	// serves. An episode follows its show's tags.
	episodeOf := func(show core.Title) *core.Title {
		return &core.Title{Key: core.EpisodeKey(show.IDs.TMDB, 1, 1), Type: core.TypeEpisode, ShowKey: show.Key, Title: "Pilot", ContentRating: "TV-G"}
	}
	for _, tc := range []struct {
		name  string
		title *core.Title
		want  bool
	}{
		{"tagged movie", &taggedMovie, true},
		{"untagged movie", &plainMovie, false},
		{"tagged show", &taggedShow, true},
		{"episode of the tagged show", episodeOf(taggedShow), true},
		{"episode of an untagged show", episodeOf(plainShow), false},
	} {
		if got := experience.TitleAllowed(a.safety, u, tc.title); got != tc.want {
			t.Errorf("play gate %s: %v, want %v", tc.name, got, tc.want)
		}
	}
	if _, err := a.safety.ConfirmPlayback(ctx, u, false, time.Now()); err != nil {
		t.Fatalf("viewer may not play at all: %v", err)
	}

	plexInst, ok := a.frontends.registry.Instance("plex")
	if !ok {
		t.Fatal("plex server unavailable")
	}
	plexToken, err := a.users.IssueDelegation(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	plexCall := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "192.168.1.20:1234"
		r.Header.Set("X-Plex-Token", plexToken)
		r.Header.Set("X-Plex-Client-Identifier", "tags-test")
		r.Header.Set("X-Plex-Product", "Plex Web")
		r.Header.Set("Accept", "application/json")
		plexInst.Handler().ServeHTTP(w, r)
		return w
	}
	inst, err := a.frontends.registry.Mount(ctx, core.Protocol("jellyfin"))
	if err != nil {
		t.Fatal(err)
	}
	defer a.frontends.registry.Unmount(ctx, core.Protocol("jellyfin"))
	var jfToken string
	jfCall := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "192.168.1.20:1234"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", `MediaBrowser Client="TV", Device="tv", DeviceId="tags-tv", Version="1", Token="`+jfToken+`"`)
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	login := jfCall("POST", "/Users/AuthenticateByName", `{"Username":"kidtags","Pw":"password-1234"}`)
	if login.Code != 200 {
		t.Fatalf("login %d %s", login.Code, login.Body)
	}
	var signed struct {
		AccessToken string
		User        struct {
			ID string `json:"Id"`
		}
	}
	if err := json.Unmarshal(login.Body.Bytes(), &signed); err != nil {
		t.Fatal(err)
	}
	jfToken = signed.AccessToken

	// Detail pages.
	for _, tc := range []struct {
		title core.Title
		want  bool
	}{{taggedMovie, true}, {plainMovie, false}, {taggedShow, true}, {plainShow, false}} {
		w := plexCall("/library/metadata/" + tc.title.Key.String())
		if got := w.Code == 200 && strings.Contains(w.Body.String(), tc.title.Title); got != tc.want {
			t.Errorf("plex detail %s: visible=%v want %v (code %d)", tc.title.Title, got, tc.want, w.Code)
		}
		w = jfCall("GET", "/Users/"+signed.User.ID+"/Items/"+ids.RatingKeyGUID(tc.title.Key), "")
		if got := w.Code == 200 && strings.Contains(w.Body.String(), tc.title.Title); got != tc.want {
			t.Errorf("jellyfin detail %s: visible=%v want %v (code %d)", tc.title.Title, got, tc.want, w.Code)
		}
	}
	// Browse: the tag list reaches the SQL that pages the library.
	w := jfCall("GET", "/Items?Recursive=true&IncludeItemTypes=Movie,Series&Limit=50&userId="+signed.User.ID, "")
	if w.Code != 200 {
		t.Fatalf("jellyfin browse %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, title := range []core.Title{taggedMovie, taggedShow} {
		if !strings.Contains(body, title.Title) {
			t.Errorf("jellyfin browse is missing %s", title.Title)
		}
	}
	for _, title := range []core.Title{plainMovie, plainShow} {
		if strings.Contains(body, title.Title) {
			t.Errorf("jellyfin browse shows untagged %s", title.Title)
		}
	}
	// Untagging the movie hides it at once.
	if _, err := a.catalog.BulkTags(ctx, []core.RatingKey{taggedMovie.Key}, nil, []string{"kids"}); err != nil {
		t.Fatal(err)
	}
	if experience.TitleAllowed(a.safety, u, &taggedMovie) {
		t.Error("an untagged title stayed playable")
	}
	if w := plexCall("/library/metadata/" + taggedMovie.Key.String()); w.Code == 200 && strings.Contains(w.Body.String(), taggedMovie.Title) {
		t.Error("plex detail still shows the untagged movie")
	}
}
