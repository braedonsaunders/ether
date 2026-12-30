package livetv

// Each test puts a viewer on a channel, runs a writer that is not about that
// viewer's stream, and expects the viewer to still be there.

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func huntViewer(t *testing.T, s *Service, channelID string) {
	t.Helper()
	s.mu.Lock()
	if s.sessions == nil {
		s.sessions = map[string]*session{}
	}
	s.sessions["hunt-viewer"] = &session{
		ctx: t.Context(), cancel: func() {},
		info: SessionInfo{ID: "hunt-viewer", Channel: Channel{ID: channelID, Kind: "virtual"}},
	}
	s.mu.Unlock()
}

func huntWatching(s *Service) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions["hunt-viewer"] != nil
}

// huntCatalog is the smallest catalogue a showcase refresh can expand from:
// a mutable list of shows (with one season of episodes) and films.
type huntCatalog struct {
	shows  []core.Title
	movies []core.Title
}

var huntIDs = map[string]int64{}

func huntShow(id int64, title string) core.Title {
	huntIDs[title] = id
	return core.Title{
		Key: core.ShowKey(id), Type: core.TypeShow, Title: title, Year: 1985,
		Genres: []string{"Comedy"}, ContentRating: "TV-PG", Runtime: 22 * time.Minute,
		VoteCount: 5000, Popularity: 100, Countries: []string{"US"}, Language: "en",
	}
}

func huntFilm(id int64, title string) core.Title {
	return core.Title{
		Key: core.MovieKey(id), Type: core.TypeMovie, Title: title, Year: 1985,
		Genres: []string{"Action", "Adventure"}, ContentRating: "PG", Runtime: 100 * time.Minute,
		VoteCount: 5000, Popularity: 100, Countries: []string{"US"}, Language: "en",
	}
}

func (c *huntCatalog) all() []core.Title {
	return append(append([]core.Title(nil), c.shows...), c.movies...)
}

func (c *huntCatalog) Get(_ context.Context, key core.RatingKey) (*core.Title, error) {
	for _, t := range c.all() {
		if t.Key == key {
			got := t
			return &got, nil
		}
	}
	return nil, core.ErrNotFound
}

func (c *huntCatalog) huntSeasons(key core.RatingKey) []core.Title {
	for _, sh := range c.shows {
		if sh.Key == key {
			id := huntIDs[sh.Title]
			return []core.Title{{Key: core.SeasonKey(id, 1), Type: core.TypeSeason, ShowKey: key, Season: 1, Title: "Season 1"}}
		}
	}
	return nil
}

func (c *huntCatalog) Children(_ context.Context, key core.RatingKey) ([]core.Title, error) {
	if seasons := c.huntSeasons(key); seasons != nil {
		return seasons, nil
	}
	for _, sh := range c.shows {
		id := huntIDs[sh.Title]
		if core.SeasonKey(id, 1) == key {
			var out []core.Title
			for ep := 1; ep <= 6; ep++ {
				out = append(out, core.Title{
					Key: core.EpisodeKey(id, 1, ep), Type: core.TypeEpisode,
					ShowKey: sh.Key, Season: 1, Episode: ep,
					Title: "Episode", Year: 1985, Genres: []string{"Comedy"},
					ContentRating: "TV-PG", Runtime: 22 * time.Minute,
				})
			}
			return out, nil
		}
	}
	return nil, nil
}

func (c *huntCatalog) Grandchildren(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	seasons, err := c.Children(ctx, key)
	if err != nil || len(seasons) == 0 {
		return nil, err
	}
	return c.Children(ctx, seasons[0].Key)
}

func huntMatches(t core.Title, f core.Filter) bool {
	if f.Type != "" && t.Type != f.Type {
		return false
	}
	if f.YearFrom > 0 && t.Year < f.YearFrom {
		return false
	}
	if f.YearTo > 0 && t.Year > f.YearTo {
		return false
	}
	if f.MinVotes > 0 && t.VoteCount < f.MinVotes {
		return false
	}
	if f.MinRuntime > 0 && t.Runtime < f.MinRuntime {
		return false
	}
	if f.MaxRuntime > 0 && t.Runtime > f.MaxRuntime {
		return false
	}
	for _, ex := range f.ExcludeGenres {
		for _, g := range t.Genres {
			if ex == g {
				return false
			}
		}
	}
	if len(f.Genres) > 0 {
		hit := false
		for _, want := range f.Genres {
			for _, g := range t.Genres {
				if want == g {
					hit = true
				}
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

func (c *huntCatalog) Browse(_ context.Context, q core.BrowseQuery) (core.Page, error) {
	var items []core.Title
	for _, t := range c.all() {
		if huntMatches(t, q.Filter) {
			items = append(items, t)
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Popularity > items[j].Popularity })
	total := len(items)
	if q.Offset > 0 {
		if q.Offset >= len(items) {
			items = nil
		} else {
			items = items[q.Offset:]
		}
	}
	if q.Limit > 0 && len(items) > q.Limit {
		items = items[:q.Limit]
	}
	return core.Page{Items: items, Total: total}, nil
}

func (c *huntCatalog) Search(context.Context, string, []core.MediaType, int) ([]core.Title, error) {
	return nil, nil
}
func (c *huntCatalog) List(context.Context, string, core.MediaType, int) ([]core.Title, error) {
	return nil, nil
}
func (c *huntCatalog) Similar(context.Context, core.RatingKey, int) ([]core.Title, error) {
	return nil, nil
}
func (c *huntCatalog) Collection(context.Context, int64) (string, []core.Title, error) {
	return "", nil, nil
}
func (c *huntCatalog) Facet(context.Context, core.MediaType, string) ([]core.FacetValue, error) {
	return nil, nil
}
func (c *huntCatalog) NextEpisode(context.Context, core.RatingKey) (*core.Title, error) {
	return nil, core.ErrNotFound
}
func (c *huntCatalog) ByExternalID(context.Context, string, string) (*core.Title, error) {
	return nil, core.ErrNotFound
}

// The showcase refresh refills the shipped decade channels from the catalogue. A
// sparse library can leave one still filling up for good while people watch what it
// has published so far: the refresh waits until nobody does.
func TestHuntPendingShowcaseRefreshKeepsViewer(t *testing.T) {
	now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	cat := &huntCatalog{
		shows:  []core.Title{huntShow(11, "Only Show")},
		movies: []core.Title{huntFilm(21, "Only Film")},
	}
	s := testService(t, Options{DB: db, Catalog: cat, Now: func() time.Time { return now }})

	recipe := showcaseRecipes()[0]
	id := "showcase-" + recipe.id
	c := recipe.channel(id, "901", "UTC", now)
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO livetv_channels(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, id, string(data)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO livetv_showcase(id,channel_id,version,recipe_hash,state) VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET channel_id=excluded.channel_id,version=excluded.version,recipe_hash=excluded.recipe_hash,state=excluded.state`,
		recipe.id, id, recipe.version, showcaseRecipeHash(c), showcasePending); err != nil {
		t.Fatal(err)
	}
	row := showcaseRow{id: recipe.id, channelID: id, version: recipe.version, hash: showcaseRecipeHash(c), state: showcasePending}

	// First fill: publishes what the small catalogue has; the channel has
	// too few filled blocks to go live and stays pending.
	if err := s.refreshShowcaseChannel(t.Context(), row, recipe); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := db.QueryRowContext(t.Context(), `SELECT state FROM livetv_showcase WHERE id=?`, recipe.id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != showcasePending {
		t.Fatalf("sparse catalogue should leave the channel pending, got %q", state)
	}
	read := func() Channel {
		t.Helper()
		var raw string
		if err := db.QueryRowContext(t.Context(), `SELECT data FROM livetv_channels WHERE id=?`, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var ch Channel
		if err := json.Unmarshal([]byte(raw), &ch); err != nil {
			t.Fatal(err)
		}
		return ch
	}
	filled := read()
	items := len(filled.Items) + len(filled.Filler)
	for _, b := range filled.Blocks {
		items += len(b.Items)
		for _, src := range b.Sources {
			items += len(src.Items)
		}
	}
	if items == 0 {
		t.Fatal("pending channel published nothing; fixture cannot show a watched channel")
	}
	row.hash = showcaseRecipeHash(filled)

	huntViewer(t, s, id)

	// The household adds a series. Another lineup block can now fill, so
	// the next pending refresh rewrites the channel.
	cat.shows = append(cat.shows, huntShow(12, "Just Added"))

	if err := s.refreshShowcaseChannel(t.Context(), row, recipe); err != nil && !errors.Is(err, core.ErrNotAvailable) {
		t.Fatal(err)
	}
	if !huntWatching(s) {
		t.Fatal("the pending showcase refresh threw the viewer off the channel")
	}
}

// A new accent colour is nothing about the stream, the programmes or the breaks.
func TestHuntLookOnlySaveKeepsViewer(t *testing.T) {
	s := testService(t, Options{})
	c := testChannel()
	c.Look = &ChannelLook{LookID: "owner-look", Accent: "#112233", Tagline: "First"}
	saved, err := s.SaveChannel(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	huntViewer(t, s, saved.ID)

	look := *saved.Look
	look.Accent = "#445566"
	look.Tagline = "Second"
	if _, err := s.SaveChannelLook(t.Context(), saved.ID, ChannelRevision(saved.Look), &look); err != nil {
		t.Fatal(err)
	}
	if !huntWatching(s) {
		t.Fatal("a look-only save (accent/tagline) threw the viewer off the channel")
	}
}
