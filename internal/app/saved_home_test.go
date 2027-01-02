package app

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

// The first Plex Home after a start is the one of before, for the owner, a viewer and one
// with limits, and nobody sees a title on it that they may not see any more: not when the
// limits, the labels or the libraries were changed before the server ended, and not when
// they were changed after it had started again and before the first Home.
func TestFirstPlexHomeAfterAStartHoldsTheLimitsOfNow(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := perfharness.Generate(ctx, db, perfharness.Scale{Movies: 200, Shows: 10, SeasonsPerShow: 1, EpisodesPerSeason: 2, Viewers: 5}, now); err != nil {
		t.Fatal(err)
	}
	minted, err := perfharness.MintCredentials(ctx, db, 5)
	if err != nil {
		t.Fatal(err)
	}
	// Twelve films that anybody may see at first.
	const on = 120
	for i := range 12 {
		if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET content_rating='G',enforcement_rating='',adult=0 WHERE key=?`, int64(core.MovieKey(int64(on+i)))); err != nil {
			t.Fatal(err)
		}
	}
	who := map[string]perfharness.Viewer{}
	for _, v := range minted {
		switch {
		case v.Owner:
			who["owner"] = v
		case who["viewer"].ID == 0 && !v.Restricted:
			who["viewer"] = v
		case who["limited"].ID == 0 && !v.Restricted:
			who["limited"] = v
		case who["shared"].ID == 0 && !v.Restricted:
			who["shared"] = v
		}
	}
	// What plex.tv says of somebody the server is shared with.
	share := func(t *testing.T, db *sql.DB, labels string) {
		t.Helper()
		payload := fmt.Sprintf(`{"filterMovies":"label!=%s","filterTelevision":"","hasSettings":true}`, labels)
		if _, err := db.ExecContext(ctx, `INSERT INTO auth_plex_defaults(user_id,plex_id,payload,updated_at) VALUES(?,?,?,?) ON CONFLICT(user_id) DO UPDATE SET payload=excluded.payload`,
			who["shared"].ID, 9000, payload, now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	share(t, db, "A")
	db.Close()
	film := func(i int) core.RatingKey { return core.MovieKey(int64(on + i)) }
	logs := &countingLog{}
	start := func(t *testing.T) *App {
		return setupTestAppIn(t, dir, true, Options{CatalogNow: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}, func(c *config.Config) {
			c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}}
		})
	}
	type card struct {
		RatingKey string `json:"ratingKey"`
		ViewCount int    `json:"viewCount"`
	}
	home := func(t *testing.T, a *App, name string) (cards []card, rows int) {
		t.Helper()
		inst, mounted := a.frontends.registry.Instance("plex")
		if !mounted {
			if inst, err = a.frontends.registry.Mount(ctx, "plex"); err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequest(http.MethodGet, "/hubs/promoted?count=20", nil).WithContext(ctx)
		for k, v := range map[string]string{"X-Plex-Token": who[name].PlexToken, "X-Plex-Client-Identifier": "tv-" + name, "X-Plex-Product": "Plex Web", "X-Plex-Platform": "Chrome", "Accept": "application/json"} {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		var page struct {
			MediaContainer struct {
				Hub []struct {
					Title    string `json:"title"`
					Metadata []card `json:"Metadata"`
				} `json:"Hub"`
			} `json:"MediaContainer"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatalf("%s: %d %.300s", name, w.Code, w.Body)
		}
		for _, row := range page.MediaContainer.Hub {
			if row.Title == "Twelve films" {
				cards = append(cards, row.Metadata...)
			}
		}
		return cards, len(page.MediaContainer.Hub)
	}
	has := func(cards []card, key core.RatingKey) bool {
		return slices.ContainsFunc(cards, func(c card) bool { return c.RatingKey == key.String() })
	}
	limit := func(t *testing.T, a *App, name, rating string) {
		t.Helper()
		u, err := a.users.User(ctx, who[name].ID)
		if err == nil {
			err = a.users.SetManagedViewerMaxRating(ctx, u.ID, u.MaxContentRating, rating)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	names := []string{"owner", "viewer", "limited", "shared"}
	t.Run("before", func(t *testing.T) {
		a := start(t)
		limit(t, a, "limited", "PG")
		var keys []string
		for i := range 12 {
			keys = append(keys, film(i).String())
		}
		c, err := a.collections.CreateSpec(ctx, core.CollectionSpec{Name: "Twelve films", MediaType: "movie", Sources: []core.CollectionSource{{Kind: "titles", Keys: keys}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, ListOrder: true, Rows: []core.Row{{ID: "raaaaaaaa", Source: core.RowSource{Kind: "collection", Params: map[string]string{"collection": fmt.Sprint(c.ID)}},
			Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}}}}}); err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			deadline := time.Now().Add(5 * time.Minute)
			for {
				if cards, _ := home(t, a, name); len(cards) == 12 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s has no whole Home", name)
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
	})
	watched := map[string]bool{}                                                            // by the owner
	gone := map[string]map[int]bool{"owner": {}, "viewer": {}, "limited": {}, "shared": {}} // which films they may not see any more
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, a *App, i int)
		film   int
		theirs []string // for whom the film is gone
		marked string   // who has watched it
		saved  []string // who gets the Home of before
	}{
		{name: "nothing", change: func(*testing.T, *App, int) {}, film: -1, saved: names},
		{name: "a higher rating", film: 1, change: func(t *testing.T, a *App, i int) {
			title, err := a.catalog.Get(ctx, film(i))
			if err != nil {
				t.Fatal(err)
			}
			title.ContentRating, title.EnforcementRating = "R", ""
			if err := a.catalog.UpsertTitle(ctx, *title, true); err != nil {
				t.Fatal(err)
			}
		}, theirs: []string{"limited"}, saved: names},
		{name: "a label the viewer may not see", film: 2, change: func(t *testing.T, a *App, i int) {
			label := fmt.Sprint("grown-ups ", i)
			if err := a.catalog.SetTitleTags(ctx, film(i), []string{label}); err != nil {
				t.Fatal(err)
			}
			policy := a.safety.Get(who["viewer"].ID)
			policy.ExcludedTags = append(slices.Clone(policy.ExcludedTags), label)
			if err := a.safety.Put(ctx, who["viewer"].ID, policy); err != nil {
				t.Fatal(err)
			}
		}, theirs: []string{"viewer"}, saved: []string{"owner", "limited", "shared"}},
		{name: "another label on a film", film: 3, change: func(t *testing.T, a *App, i int) {
			if err := a.catalog.SetTitleTags(ctx, film(i), []string{"grown-ups 2"}); err != nil {
				t.Fatal(err)
			}
		}, theirs: []string{"viewer"}, saved: names},
		{name: "another label in the share", film: 0, change: func(t *testing.T, a *App, i int) {
			label := map[bool]string{true: "B", false: "C"}[i < 6]
			if err := a.catalog.SetTitleTags(ctx, film(i), []string{label}); err != nil {
				t.Fatal(err)
			}
			share(t, a.db, map[string]string{"B": "A%2CB", "C": "A%2CB%2CC"}[label])
			limit(t, a, "shared", "") // reads what plex.tv says again
		}, theirs: []string{"shared"}, saved: names},
		{name: "a film was watched", film: 4, change: func(t *testing.T, a *App, i int) {
			if err := a.state.Scrobble(ctx, who["owner"].ID, film(i)); err != nil {
				t.Fatal(err)
			}
		}, marked: "owner", saved: []string{"viewer", "limited", "shared"}},
		{name: "a lower limit", film: 1, change: func(t *testing.T, a *App, i int) {
			limit(t, a, "viewer", map[bool]string{true: "PG", false: "G"}[i < 6])
			gone["viewer"][1], gone["viewer"][7] = true, true
		}, saved: []string{"owner", "limited", "shared"}},
		{name: "the viewer hid a film", film: 5, change: func(t *testing.T, a *App, i int) {
			if _, err := a.notInterested.Set(ctx, &core.User{ID: who["viewer"].ID}, film(i), true); err != nil {
				t.Fatal(err)
			}
		}, saved: []string{"owner", "limited", "shared"}},
	} {
		// Once before the server ends, and once after it has started again.
		for n, when := range []string{"before the end", "after the start"} {
			t.Run(tc.name+" "+when, func(t *testing.T) {
				i := tc.film + 6*n
				if n == 0 {
					t.Run("change", func(t *testing.T) { tc.change(t, start(t), i) })
				}
				a := start(t)
				if n == 1 {
					tc.change(t, a, i)
				}
				for _, name := range tc.theirs {
					gone[name][i] = true
				}
				if tc.marked != "" {
					watched[film(i).String()] = true
				}
				for _, name := range names {
					logs.count("")
					cards, _ := home(t, a, name)
					if checked := logs.count("stored Plex Home was checked"); slices.Contains(tc.saved, name) && checked == 0 {
						t.Errorf("%s waits for a new Home", name)
					}
					for i := range gone[name] {
						if has(cards, film(i)) {
							t.Errorf("%s sees film %d", name, i)
						}
					}
					if want := 12 - len(gone[name]); len(cards) != want {
						t.Errorf("%s has %d films, want %d", name, len(cards), want)
					}
					for _, c := range cards {
						if c.ViewCount > 0 && (name != "owner" || !watched[c.RatingKey]) {
							t.Errorf("%s has a tick on %s, which they have not watched", name, c.RatingKey)
						}
					}
					if name == tc.marked {
						// The tick is on the new Home, which the first opening has begun.
						if !a.quiesce(ctx, time.Minute) {
							t.Fatal("the new Home does not get done")
						}
						cards, _ = home(t, a, name)
					}
					if name == tc.marked && !slices.ContainsFunc(cards, func(c card) bool { return c.RatingKey == film(i).String() && c.ViewCount == 1 }) {
						t.Errorf("%s does not see that film %d was watched", name, i)
					}
				}
			})
		}
	}
	// The films stay theirs, but the collection is the owner's alone now: its row goes, for
	// everybody else.
	t.Run("the collection was taken from them", func(t *testing.T) {
		t.Run("ready", func(t *testing.T) {
			a := start(t)
			for _, name := range names {
				if cards, _ := home(t, a, name); len(cards) == 0 {
					t.Fatalf("%s has no row to begin with", name)
				}
			}
			if !a.quiesce(ctx, time.Minute) {
				t.Fatal("the new Homes do not get done")
			}
		})
		db, err := store.Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET owner_user_id=? WHERE owner_user_id=0`, who["owner"].ID); err != nil {
			t.Fatal(err)
		}
		db.Close()
		a := start(t)
		for _, name := range names {
			logs.count("")
			cards, _ := home(t, a, name)
			if checked := logs.count("stored Plex Home was checked"); checked == 0 {
				t.Errorf("%s: the stored Home was not asked for", name)
			}
			if (len(cards) > 0) != (name == "owner") {
				t.Errorf("%s has %d cards of it", name, len(cards))
			}
		}
	})
}
