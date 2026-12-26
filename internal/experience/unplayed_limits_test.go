package experience

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// dvdOrder lists a series by its DVDs, with a second episode only it knows.
type dvdOrder struct{ core.MetadataSource }

func (dvdOrder) ID() core.MetadataSourceID { return core.MetadataTVDB }
func (dvdOrder) Configured() bool          { return true }
func (dvdOrder) Capabilities() core.MetadataCaps {
	return core.MetadataCaps{Shows: true, EpisodeOrders: []string{core.OrderAired, core.OrderDVD}}
}

func (dvdOrder) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	return []core.SeasonSummary{{Season: 1, Title: "Season", EpisodeCount: -1}}, nil
}

func (dvdOrder) Episodes(_ context.Context, _ core.ProviderRef, _ core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	return []core.EpisodeDetail{
		{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "301", Type: core.TypeEpisode}, IDs: core.IDs{TMDB: 7001, TVDB: 301}, Season: season, Episode: 2, Title: "Known", AirDate: "2020-01-02"},
		{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "302", Type: core.TypeEpisode}, IDs: core.IDs{TVDB: 302}, Season: season, Episode: 1, Title: "Only there", AirDate: "2020-01-01"},
	}, nil
}

// A viewer with limits sees the same numbers of unwatched episodes whether they
// are counted or every episode is read and judged, and only the shows whose
// episodes the limits treat differently are read. Before, a page of 200 popular
// series was refused after fifteen seconds of reading 150,000 episodes.
func TestUnplayedCountsOfAViewerWithLimitsMatchTheListedEpisodes(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Now().UTC().Truncate(time.Second)
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	old := now.Add(-30 * 24 * time.Hour)
	put := func(title core.Title) {
		t.Helper()
		if err := c.UpsertTitle(ctx, title, title.Type == core.TypeShow); err != nil {
			t.Fatal(err)
		}
	}
	type show struct {
		name     string
		title    core.Title
		episodes []core.Title // ratings and names of their own
	}
	plain := make([]core.Title, 4)
	rated := func(ratings ...string) []core.Title {
		var out []core.Title
		for _, rating := range ratings {
			out = append(out, core.Title{ContentRating: rating}, core.Title{ContentRating: rating})
		}
		return out
	}
	shows := []show{
		{"rating of the show", core.Title{ContentRating: "TV-PG"}, plain},
		{"strict show", core.Title{ContentRating: "TV-MA"}, plain},
		{"no rating at all", core.Title{}, plain},
		{"one rating", core.Title{ContentRating: "TV-PG"}, rated("TV-PG")},
		{"two mild ratings", core.Title{ContentRating: "TV-PG"}, rated("TV-PG", "TV-G", "")},
		{"mixed ratings", core.Title{ContentRating: "TV-14"}, rated("TV-MA", "TV-PG", "18+")},
		{"foreign ratings", core.Title{ContentRating: "de/12"}, rated("de/12", "de/18", "NR")},
		{"level beside the rating", core.Title{ContentRating: "TV-PG"}, []core.Title{{ContentRating: "", EnforcementRating: "NC-17"}, {}}},
		{"level of the show", core.Title{ContentRating: "NR", EnforcementRating: "NC-17"}, plain},
		{"adult keyword of the show", core.Title{Keywords: []string{"softcore"}}, plain},
		{"adult keyword of an episode", core.Title{}, []core.Title{{Keywords: []string{"softcore"}}, {}}},
		{"keyword", core.Title{ContentRating: "TV-PG", Keywords: []string{"zombie"}}, plain},
		{"genre", core.Title{ContentRating: "TV-PG", Genres: []string{"Horror"}}, plain},
		{"genre of an episode", core.Title{ContentRating: "TV-PG"}, []core.Title{{Genres: []string{"Horror"}}, {}}},
		{"genres copied from the show", core.Title{ContentRating: "TV-PG", Genres: []string{"Drama", "War"}}, []core.Title{{Genres: []string{"Drama", "War"}}, {Genres: []string{"Drama"}}}},
		{"blocked genre, copied", core.Title{ContentRating: "TV-PG", Genres: []string{"Horror"}}, []core.Title{{Genres: []string{"Horror"}}, {Genres: []string{"Horror"}}}},
		{"unknown rating beside a level", core.Title{ContentRating: "TV-PG", EnforcementRating: "PG"}, []core.Title{{ContentRating: "??", EnforcementRating: "PG", Keywords: []string{"softcore"}}, {}}},
		{"own genres, rated", core.Title{ContentRating: "TV-PG", Genres: []string{"Horror"}}, []core.Title{{Genres: []string{"Drama"}}, {Genres: []string{"Drama"}}}},
		{"own keywords, rated", core.Title{ContentRating: "TV-PG"}, []core.Title{{Keywords: []string{"softcore"}}, {Keywords: []string{"zombie"}}}},
		{"own clean keywords, unrated", core.Title{Keywords: []string{"softcore"}}, []core.Title{{Keywords: []string{"family"}}, {}}},
		{"tag of the show", core.Title{ContentRating: "TV-PG"}, plain},
		{"tag of an episode", core.Title{ContentRating: "TV-PG"}, plain},
		{"collection names", core.Title{ContentRating: "TV-PG"}, []core.Title{{CollectionID: 5, CollectionName: "Hidden"}, {}}},
		{"another order", core.Title{ContentRating: "TV-PG", IDs: core.IDs{TVDB: 300}}, []core.Title{{IDs: core.IDs{TMDB: 7001}, ContentRating: "TV-PG"}}},
		{"no episodes", core.Title{ContentRating: "TV-PG"}, nil},
	}
	var keys, played []core.RatingKey
	numbers := map[string]core.RatingKey{}
	for i, s := range shows {
		id := int64(i + 1)
		s.title.Key, s.title.Type, s.title.Title, s.title.Released = core.ShowKey(id), core.TypeShow, s.name, old
		put(s.title)
		numbers[s.name] = s.title.Key
		keys = append(keys, s.title.Key, core.SeasonKey(id, 1), core.SeasonKey(id, 2))
		for n, e := range s.episodes {
			e.Key, e.Type, e.ShowKey, e.Title = core.EpisodeKey(id, 1+n%2, n+1), core.TypeEpisode, s.title.Key, fmt.Sprint("Episode ", n)
			e.Season, e.Episode, e.Released = 1+n%2, n+1, old
			if n == 3 {
				e.Released = now.Add(-2 * time.Hour) // still to be judged by availability
			}
			put(e)
			if n == 0 {
				played = append(played, e.Key)
			}
		}
	}
	for name, key := range map[string]core.RatingKey{"tag of the show": numbers["tag of the show"], "tag of an episode": core.EpisodeKey(22, 1, 1)} {
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'hidden')`, key); err != nil {
			t.Fatal(name, err)
		}
	}
	if numbers["tag of an episode"] != core.ShowKey(22) {
		t.Fatal("the tagged episode belongs to another show")
	}
	c.MetadataSources().Register(dvdOrder{})
	other := numbers["another order"]
	if err := c.SetEpisodeOrder(ctx, other, core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}); err != nil {
		t.Fatal(err)
	}
	if layout, err := c.HydrateEpisodeLayout(ctx, other); err != nil || len(layout.Seasons) == 0 {
		t.Fatalf("no other order: %+v %v", layout, err)
	}
	if told, err := c.EpisodeVarieties(ctx, []core.RatingKey{other, numbers["one rating"]}, true); err != nil || len(told) != 1 {
		t.Fatalf("told: %v, want only the series in the usual order (%v)", told, err)
	}
	watch := state.New(db, state.Options{})
	t.Cleanup(func() { watch.Close(ctx) })

	policy, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	policy.SetOwnerTags(c)
	id := int64(100)
	for _, tc := range []struct {
		name   string
		viewer core.User
		share  string
		policy safety.Policy
	}{
		{name: "cap", viewer: core.User{MaxContentRating: "TV-PG"}},
		{name: "high cap", viewer: core.User{MaxContentRating: "TV-MA"}},
		{name: "ratings kept away", share: "contentRating!=TV-MA%2CNC-17"},
		{name: "ratings let in", share: "contentRating=TV-PG%2CTV-G"},
		{name: "no unrated", share: "contentRating!=NR"},
		{name: "label kept away", share: "label!=Hidden"},
		{name: "label wanted", share: "label=Hidden"},
		{name: "rating and label", share: "contentRating!=TV-MA|label!=Hidden"},
		{name: "genre", policy: safety.Policy{BlockedGenres: []string{"Horror"}}},
		{name: "keyword", policy: safety.Policy{BlockedKeywords: []string{"zombie", "softcore"}}},
		{name: "tag kept away", policy: safety.Policy{ExcludedTags: []string{"hidden"}}},
		{name: "tag wanted", policy: safety.Policy{AllowedTags: []string{"hidden"}}},
		{name: "cap and genre", viewer: core.User{MaxContentRating: "TV-14"}, policy: safety.Policy{BlockedGenres: []string{"Horror"}}},
	} {
		id++
		viewer := tc.viewer
		viewer.ID = id
		if err := policy.Put(ctx, id, tc.policy); err != nil {
			t.Fatal(tc.name, err)
		}
		share := tc.share
		policy.SetPlexShare(func(*core.User) safety.PlexShare {
			return safety.PlexShare{FilterMovies: share, FilterTelevision: share}
		})
		if err := watch.ScrobbleMany(ctx, id, played); err != nil {
			t.Fatal(err)
		}
		settled := now.Add(-24 * time.Hour)
		var read int
		s := &Service{d: ServiceDeps{
			Active: func(context.Context, int64) (*core.User, error) { return &viewer, nil },
			Visibility: Visibility{Policy: policy, GetTitle: c.CachedGet, SectionFor: func(core.MediaType) (int, bool) { return 2, true },
				FilterAvailable: func(_ context.Context, titles []core.Title) []core.Title { return titles }},
			AiredEpisodes: c.CachedAiredEpisodes,
			AiredEpisodesMany: func(ctx context.Context, shows []core.RatingKey, limit int) (map[core.RatingKey]core.Page, error) {
				read += len(shows)
				return c.CachedAiredEpisodesMany(ctx, shows, limit)
			},
			CachedGetMany: c.CachedGetMany, AiredEpisodeTallies: c.AiredEpisodeTallies, EpisodeVarieties: c.EpisodeVarieties,
			EpisodesSettledBefore: func(context.Context) time.Time { return settled }, State: pendingBadgeState{State: watch},
		}}
		want, err := s.listedUnplayedCounts(ctx, &viewer, keys)
		if err != nil {
			t.Fatal(err)
		}
		read = 0
		got, err := s.LocalUnplayedCounts(ctx, &viewer, keys)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			for _, key := range keys {
				if a, b := got[key], want[key]; a != b {
					t.Errorf("%s, %q: counted %d, listed %d", tc.name, shows[slices.Index(keys, key)/3].name, a, b)
				}
			}
			t.Errorf("%s: %d badges, want %d", tc.name, len(got), len(want))
		}
		if len(want) == 0 && tc.name != "tag wanted" && tc.name != "label wanted" {
			t.Errorf("%s: no badge at all, the case says nothing", tc.name)
		}
		if read > 12 { // of 25
			t.Errorf("%s: read the episodes of %d shows, want only those that can't be told", tc.name, read)
		}
	}
}
