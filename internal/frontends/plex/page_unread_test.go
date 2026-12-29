package plex

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// failingGUIDs and failingMetadata read from a database that fails as often as fails says.
type failingGUIDs struct {
	frontend.LibraryGUIDs
	of    map[frontend.RatingKey]string
	fails *atomic.Int32
}

func (g failingGUIDs) ReadMany(context.Context, []frontend.RatingKey) (map[frontend.RatingKey]string, error) {
	if g.fails.Add(-1) >= 0 {
		return map[frontend.RatingKey]string{}, errors.New("disk I/O error")
	}
	return g.of, nil
}

func (g failingGUIDs) CachedMany(ctx context.Context, keys []frontend.RatingKey) map[frontend.RatingKey]string {
	of, _ := g.ReadMany(ctx, keys)
	return of
}

type failingMetadata struct {
	frontend.LibraryMetadata
	of    map[frontend.RatingKey]frontend.CachedMetadataOverlay
	fails *atomic.Int32
}

func (m failingMetadata) ReadMany(context.Context, []frontend.RatingKey) (map[frontend.RatingKey]frontend.CachedMetadataOverlay, error) {
	if m.fails.Add(-1) >= 0 {
		return map[frontend.RatingKey]frontend.CachedMetadataOverlay{}, errors.New("disk I/O error")
	}
	return m.of, nil
}

func (m failingMetadata) CachedMany(ctx context.Context, keys []frontend.RatingKey) map[frontend.RatingKey]frontend.CachedMetadataOverlay {
	of, _ := m.ReadMany(ctx, keys)
	return of
}

// What Plex says of a card could not be read. The card comes with the next page. A film
// without a proven identity is as before.
func TestCardThatCouldNotBeReadComesLater(t *testing.T) {
	first, second := core.MovieKey(1), core.MovieKey(2)
	friend := frontend.User{ID: 3, Username: "friend", MaxContentRating: "PG"}
	for _, tc := range []struct {
		name        string
		user        *frontend.User
		guids, meta int32 // reads that fail
		then, later int   // films shown
	}{
		{"read", &friend, 0, 0, 2, 2},
		{"the identity could not be read", &friend, 2, 0, 0, 2},
		{"the title could not be read", &friend, 0, 2, 1, 2},
		{"the identity could be read the second time", &friend, 1, 0, 2, 2},
		{"the owner", &ownerUser, 2, 2, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(func(d *testServerDeps) {
				use := true
				setDepsConfig(d, func() config.Config {
					c := config.Config{}
					c.Plex.Claimed, c.Plex.UsePlexMetadata = true, &use
					return c
				})
			})
			defer f.srv.Close()
			var guidFails, metaFails atomic.Int32
			guidFails.Store(tc.guids)
			metaFails.Store(tc.meta)
			overlay := frontend.CachedMetadataOverlay{GUID: "plex://movie/1", FetchedAt: time.Now()}
			overlay.ContentRating, overlay.Summary = "PG", "A film."
			f.srv.setPlexGUID(failingGUIDs{of: map[frontend.RatingKey]string{first: "plex://movie/1"}, fails: &guidFails})
			f.srv.setPlexMeta(failingMetadata{of: map[frontend.RatingKey]frontend.CachedMetadataOverlay{first: overlay}, fails: &metaFails})
			var titles []frontend.Title
			for _, key := range []frontend.RatingKey{first, second} {
				titles = append(titles, frontend.Title{Key: key, Type: core.TypeMovie, Title: "Film", ContentRating: "G", Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)})
			}
			for i, want := range []int{tc.then, tc.later} {
				ctx := withRequest(t.Context(), &Request{User: tc.user})
				got := f.srv.visibleTitles(ctx, tc.user, titles)
				if len(got) != want || tc.user == &friend && want == 1 && got[0].Key != second {
					t.Errorf("opening %d shows %v, want %d", i+1, got, want)
				}
			}
			guidFails.Store(tc.guids)
			metaFails.Store(tc.meta)
			ctx := withRequest(t.Context(), &Request{User: tc.user})
			if got := f.srv.plexMetaRatingAllowed(ctx, tc.user, &titles[0]); got != (tc.user == &ownerUser || tc.guids+tc.meta < 2) {
				t.Errorf("opened by itself: %t", got)
			}
		})
	}
}

// One failed read can take every card of a Home. The whole one comes once it can be read,
// and never an empty one, whether there is one from before or not: that one can't be checked
// either.
func TestHomeWhoseCardsCouldNotBeRead(t *testing.T) {
	friend := frontend.User{ID: 3, Username: "friend", MaxContentRating: "PG"}
	for _, tc := range []struct {
		name   string
		before bool // there is a finished one
		saved  bool // from before the start
		fails  int32
		code   int
	}{
		{"once", false, false, 1, http.StatusOK},
		{"twice", false, false, 2, http.StatusOK},
		{"always", false, false, 1000, http.StatusServiceUnavailable},
		{"once, with one from before", true, false, 1, http.StatusOK},
		{"twice, with one from before", true, false, 2, http.StatusOK},
		{"always, with one from before", true, false, 1000, http.StatusServiceUnavailable},
		{"once, with a saved one", true, true, 1, http.StatusOK},
		{"twice, with a saved one", true, true, 2, http.StatusOK},
		{"always, with a saved one", true, true, 1000, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				use := true
				var none, fails atomic.Int32
				h := newHomeBuildFixture(t, func(d *testServerDeps) {
					setDepsConfig(d, func() config.Config {
						c := config.Config{}
						c.Plex.Claimed, c.Plex.UsePlexMetadata = true, &use
						return c
					})
				})
				defer h.srv.Close()
				key := core.MovieKey(1)
				overlay := frontend.CachedMetadataOverlay{GUID: "plex://movie/1", FetchedAt: time.Now()}
				overlay.ContentRating, overlay.Summary = "G", "A film."
				h.srv.setPlexGUID(failingGUIDs{of: map[frontend.RatingKey]string{key: "plex://movie/1"}, fails: &none})
				h.srv.setPlexMeta(failingMetadata{of: map[frontend.RatingKey]frontend.CachedMetadataOverlay{key: overlay}, fails: &fails})
				get := func() *httptest.ResponseRecorder {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					ctx = withRequest(ctx, &Request{User: &friend, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"})
					w := httptest.NewRecorder()
					h.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
						mc := &model.MediaContainer{}
						for _, title := range h.srv.visibleTitles(ctx, &friend, []frontend.Title{h.catalog.titles[key]}) {
							mc.Hub = append(mc.Hub, model.Hub{HubIdentifier: "row", Metadata: []model.Metadata{{RatingKey: title.Key.String(), Title: "The film"}}})
						}
						return homeBuild{mc: mc}
					})
					return w
				}
				if tc.before {
					get()
					if c := h.srv.homeCache(); tc.saved {
						c.mu.Lock()
						for _, e := range c.entries {
							e.saved, e.opened, e.hard.titles = true, &homeOpened{}, "saved"
						}
						c.mu.Unlock()
					}
					h.changeRev(func(r *experience.HomeRevision) { r.Policy++; r.MovieHubs.Visibility++ })
				}
				fails.Store(tc.fails)
				if w := get(); w.Code != tc.code || (w.Code == http.StatusOK) != strings.Contains(w.Body.String(), "The film") {
					t.Errorf("HTTP %d: %s", w.Code, w.Body)
				}
				time.Sleep(20 * time.Second)
				fails.Store(0)
				if w := get(); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "The film") {
					t.Errorf("afterwards HTTP %d: %s", w.Code, w.Body)
				}
			})
		})
	}
}

// A row that was cut while cards could not be read is not kept, or its later pages would
// lack them for as long as the cut lives.
func TestRowIsNotKeptWithoutCardsThatCouldNotBeRead(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	pr := &Request{User: &ownerUser}
	hub := frontend.Hub{ID: "row"}
	film := func(id int64) frontend.Title { return frontend.Title{Key: core.MovieKey(id), Type: core.TypeMovie} }
	cut := func(ctx context.Context, titles ...frontend.Title) (int, string) {
		kept, generation := f.srv.shelfSnapshot(withRequest(ctx, pr), pr, hub, hubCtx{}, func(context.Context) ([]frontend.Title, []model.Metadata) {
			return titles, shelfIdentities(titles)
		})
		return len(kept), generation
	}
	if n, generation := cut(context.WithValue(t.Context(), plexMetaCtxKey{}, plexMetaBatch{rowsUnread: true}), film(1)); n != 1 || generation != "" {
		t.Errorf("%d cards, kept as %q", n, generation)
	}
	if n, generation := cut(t.Context(), film(1), film(2)); n != 2 || generation == "" {
		t.Errorf("then %d cards, kept as %q", n, generation)
	}
}
