package livetv

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type scheduleRatingCatalog struct {
	core.Catalog
	requested []core.RatingKey
}

func (c *scheduleRatingCatalog) CachedPolicyRows(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	c.requested = append(c.requested, keys...)
	rows := make(map[core.RatingKey]core.Title, len(keys))
	for _, key := range keys {
		rows[key] = core.Title{Key: key, Type: core.TypeMovie, ContentRating: "PG"}
	}
	return rows, nil
}

func TestColdScheduleBoundsOnlyReadEligibleRatedChannels(t *testing.T) {
	source := &scheduleRatingCatalog{}
	service := &Service{o: Options{Catalog: source}}
	channel := testChannel()
	channel.Items = []Item{{Key: core.MovieKey(1), Title: "First", DurationMS: 12000, Rating: "PG"}}
	pinned := channel
	pinned.ID = "pinned"
	pinned.PINLockedTitles = []string{"Second"}
	pinned.Items = []Item{{Key: core.MovieKey(2), Title: "Second", DurationMS: 12000, Rating: "PG"}}
	warm := channel
	warm.ID = "warm"
	warm.Items = []Item{{Key: core.MovieKey(3), Title: "Third", DurationMS: 12000, Rating: "PG"}}
	channels := []Channel{channel, pinned, warm}
	ready := map[string]bool{warm.ID: true}
	viewer := &core.User{ID: 1, IsOwner: true}

	cold, err := service.coldScheduleBounds(t.Context(), viewer, Policy{}, channels, ready)
	if err != nil || len(source.requested) != 0 || len(cold) != 2 ||
		service.unknownProgrammeHides(viewer, channel, cold) || !service.unknownProgrammeHides(viewer, pinned, cold) {
		t.Fatalf("unrestricted cold lineup: bounds=%v title reads=%v error=%v", cold, source.requested, err)
	}
	cold, err = service.coldScheduleBounds(t.Context(), viewer, Policy{MaxRating: "PG"}, channels, ready)
	if err != nil || !slices.Equal(source.requested, []core.RatingKey{channel.Items[0].Key}) ||
		cold[channel.ID] != "PG" || !service.unknownProgrammeHides(viewer, pinned, cold) {
		t.Fatalf("rated cold lineup: bounds=%v title reads=%v error=%v", cold, source.requested, err)
	}

	restricted := &core.User{ID: 2, MaxContentRating: "PG", AllowedLibraries: []core.LibraryID{core.LibraryMovies}}
	source.requested = nil
	cold, err = service.coldScheduleBounds(t.Context(), restricted, Policy{}, channels, ready)
	if err != nil || len(source.requested) != 0 || !service.unknownProgrammeHides(restricted, channel, cold) {
		t.Fatalf("library-restricted cold lineup: bounds=%v title reads=%v error=%v", cold, source.requested, err)
	}
}
