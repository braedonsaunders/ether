package catalog

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A title that is only judged has all that a rule can ask for, as the whole one has it. No
// cast is read for it, and nobody gets it later in place of the whole one.
func TestJudgedTitlesHaveWhatRulesAskFor(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := core.WithCatalogViewer(context.Background(), &core.User{ID: 10, MaxContentRating: "TV-14"})
	aired := c.now().AddDate(-1, 0, 0)
	film := core.Title{Key: core.MovieKey(1), IDs: core.IDs{TMDB: 1}, Type: core.TypeMovie, Title: "Film", Released: aired, ContentRating: "PG",
		Genres: []string{"Drama"}, Studios: []string{"Studio"}, Countries: []string{"Canada"}, Keywords: []string{"heist"},
		Cast: []core.Person{{Name: "Somebody", TMDB: 5, Role: "Lead"}}}
	show := core.Title{Key: core.ShowKey(7), IDs: core.IDs{TMDB: 7}, Type: core.TypeShow, Title: "Series", Released: aired, ContentRating: "TV-MA", Keywords: []string{"war"}}
	episode := core.Title{Key: core.EpisodeKey(7, 1, 1), Type: core.TypeEpisode, Title: "Pilot", ShowKey: show.Key, ShowIDs: core.IDs{TMDB: 7},
		Season: 1, Episode: 1, Released: aired, Runtime: 43 * time.Minute}
	keys := []core.RatingKey{film.Key, show.Key, episode.Key}
	for _, item := range []core.Title{film, show, episode} {
		if err := c.upsert(ctx, item, upsertOpts{browsable: true, detail: true}); err != nil {
			t.Fatal(err)
		}
	}
	counted, stats := store.WithQueryStats(ctx)
	stats.TrackAllStatements()
	judged, err := c.JudgedTitles(counted, keys)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range stats.Statements() {
		if strings.Contains(statement.SQL, "catalog_credits") || strings.Contains(statement.SQL, "catalog_people") {
			t.Errorf("the cast is read: %s", statement.SQL)
		}
	}
	whole, err := c.CachedGetMany(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}
	if len(whole[film.Key].Cast) != 1 {
		t.Errorf("the judged film came back in place of the whole one: %+v", whole[film.Key])
	}
	if len(judged) != len(keys) || len(whole) != len(keys) {
		t.Fatalf("%d judged titles, %d whole ones", len(judged), len(whole))
	}
	facts := func(t core.Title) []any {
		return []any{t.Key, t.Type, t.ShowKey, t.Released.Unix(), t.Adult, t.ContentRating, t.EnforcementRating, t.ContentRatings, t.Genres, t.Studios, t.Countries, t.Keywords,
			t.HomeReleased.Unix(), t.HomeReleaseChecked, t.HomeReleaseFallbackAdmitted, t.LibraryID, t.CollectionName, t.Language, t.Status, t.Year}
	}
	for _, key := range keys {
		if got, want := facts(judged[key]), facts(whole[key]); !reflect.DeepEqual(got, want) {
			t.Errorf("%s judged\n%v\nwhole\n%v", key, got, want)
		}
	}
	if judged[episode.Key].ContentRating != "TV-MA" {
		t.Errorf("the episode has the rating %q, not that of its series", judged[episode.Key].ContentRating)
	}
}
