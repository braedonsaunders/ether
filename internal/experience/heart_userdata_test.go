package experience

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// heartPageState answers the batched read and counts every state read.
type heartPageState struct {
	serviceState
	stored      map[core.RatingKey]core.WatchStatus
	pages, many *int
}

func (h heartPageState) PageUserData(_ context.Context, _ int64, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	*h.pages++
	out := make(map[core.RatingKey]core.WatchStatus, len(keys))
	for _, key := range keys {
		status := h.stored[key]
		status.Key = key
		out[key] = status
	}
	return out, nil
}

func (h heartPageState) GetMany(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	*h.many++
	return h.serviceState.GetMany(ctx, userID, keys)
}

// A viewer whose heart means the watchlist keeps the batched read: a film or
// show takes IsFavorite from InWatchlist, and only seasons and episodes are
// looked up, on a listed page and on a ranked library page alike.
func TestUserDataKeepsTheBatchedReadWhenTheHeartIsTheWatchlist(t *testing.T) {
	viewer := &core.User{ID: 1}
	listed := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie}
	liked := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie}
	show := core.Title{Key: core.ShowKey(7), Type: core.TypeShow}
	season := core.Title{Key: core.SeasonKey(7, 1), Type: core.TypeSeason, ShowKey: show.Key, Season: 1}
	episode := core.Title{Key: core.EpisodeKey(7, 1, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: 1}
	titles := []core.Title{listed, liked, show, season, episode}
	byKey := make(map[core.RatingKey]core.Title, len(titles))
	keys := make([]core.RatingKey, len(titles))
	for i, title := range titles {
		byKey[title.Key], keys[i] = title, title.Key
	}
	var pages, many int
	var asked [][]core.RatingKey
	heartOn := true
	s := &Service{d: ServiceDeps{
		Active: func(context.Context, int64) (*core.User, error) { return viewer, nil },
		State: heartPageState{stored: map[core.RatingKey]core.WatchStatus{
			listed.Key:  {InWatchlist: true},
			liked.Key:   {IsFavorite: true},
			show.Key:    {InWatchlist: true},
			episode.Key: {IsFavorite: true, ViewCount: 1},
		}, pages: &pages, many: &many},
		Visibility: Visibility{SectionFor: func(core.MediaType) (int, bool) { return 2, true }},
		CachedGetMany: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			out := make(map[core.RatingKey]core.Title, len(keys))
			for _, key := range keys {
				if title, ok := byKey[key]; ok {
					out[key] = title
				}
			}
			return out, nil
		},
		FavoritesElsewhere: func(context.Context, *core.User) bool { return heartOn },
		// The series is on the watchlist: its season and episodes show it.
		IsFavoriteMany: func(_ context.Context, _ *core.User, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
			asked = append(asked, slices.Clone(keys))
			out := make(map[core.RatingKey]bool, len(keys))
			for _, key := range keys {
				out[key] = true
			}
			return out, nil
		},
		IsWatchlistedMany: func(context.Context, int64, []core.RatingKey) (map[core.RatingKey]bool, error) {
			t.Fatal("the watchlist was read a second time")
			return nil, nil
		},
	}}
	check := func(name string, ctx context.Context) {
		t.Helper()
		pages, many, asked = 0, 0, nil
		data, err := s.UserData(ctx, viewer, keys)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if pages != 1 || many != 0 {
			t.Fatalf("%s: %d batched and %d unbatched reads, want 1 and 0", name, pages, many)
		}
		if len(asked) != 1 || !slices.Equal(asked[0], []core.RatingKey{season.Key, episode.Key}) {
			t.Fatalf("%s: looked up %v, want the season and the episode once", name, asked)
		}
		for key, want := range map[core.RatingKey]bool{listed.Key: true, liked.Key: false, show.Key: true, season.Key: true, episode.Key: true} {
			if data[key].IsFavorite != want {
				t.Errorf("%s: IsFavorite of %s = %t, want %t", name, key, data[key].IsFavorite, want)
			}
		}
		if data[episode.Key].ViewCount != 1 || !data[listed.Key].InWatchlist {
			t.Errorf("%s: the batched read's other fields were lost: %+v", name, data)
		}
	}
	check("listed page", context.Background())
	ranked := frontend.WithLibraryCardPage(context.Background())
	frontend.RememberRankedLibraryCards(ranked, viewer.ID, titles)
	check("ranked library page", ranked)

	// With the switch off the stored favourites stand and nothing is looked up.
	heartOn = false
	pages, many, asked = 0, 0, nil
	data, err := s.UserData(context.Background(), viewer, keys)
	if err != nil || pages != 1 || many != 0 || len(asked) != 0 {
		t.Fatalf("switch off: %d batched, %d unbatched reads, looked up %v (%v)", pages, many, asked, err)
	}
	if data[listed.Key].IsFavorite || !data[liked.Key].IsFavorite || !data[episode.Key].IsFavorite {
		t.Fatalf("switch off: stored favourites changed: %+v", data)
	}
}
