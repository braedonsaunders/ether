package plex

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type provenGUIDs struct {
	frontend.LibraryGUIDs
	of map[frontend.RatingKey]string
}

func (p provenGUIDs) CachedMany(context.Context, []frontend.RatingKey) map[frontend.RatingKey]string {
	return p.of
}

type askedMetadata struct {
	frontend.LibraryMetadata
	asked []frontend.RatingKey
}

func (a *askedMetadata) CachedMany(_ context.Context, keys []frontend.RatingKey) map[frontend.RatingKey]frontend.CachedMetadataOverlay {
	a.asked = append(a.asked, keys...)
	return nil
}

// What Plex says of a title is only used once its identity is proven, so it is not read of
// any other. A viewer with a rating limit has it read once for the limit and the cards.
func TestPlexMetadataIsReadOfProvenTitlesOnly(t *testing.T) {
	f := newFixture(func(d *testServerDeps) {
		use := true
		setDepsConfig(d, func() config.Config {
			c := config.Config{}
			c.Plex.Claimed, c.Plex.UsePlexMetadata = true, &use
			return c
		})
	})
	defer f.srv.Close()
	proven, other := core.MovieKey(1), core.MovieKey(2)
	metadata := &askedMetadata{}
	f.srv.setPlexGUID(provenGUIDs{of: map[frontend.RatingKey]string{proven: "plex://movie/1"}})
	f.srv.setPlexMeta(metadata)
	if !f.srv.plexMetaOn() {
		t.Fatal("the metadata of Plex is off")
	}
	titles := []frontend.Title{{Key: proven, Type: core.TypeMovie}, {Key: other, Type: core.TypeMovie}}
	for name, read := range map[string]func(context.Context){
		"for the limits": func(ctx context.Context) { f.srv.withCachedPlexMeta(ctx, titles) },
		"for rows": func(ctx context.Context) {
			f.srv.prepareHubPages(ctx, &Request{User: &ownerUser}, []hubRender{{titles: titles}})
		},
		"for rows with a limit": func(ctx context.Context) {
			kid := frontend.User{ID: 3, MaxContentRating: "PG"}
			_, page := f.srv.prepareHubPages(ctx, &Request{User: &kid}, []hubRender{{titles: titles}})
			if page.guids[proven] == "" || !page.plexMeta.covers([]frontend.RatingKey{proven, other}) {
				t.Error("the cards have nothing of what the limit has read")
			}
		},
	} {
		metadata.asked = nil
		read(withRequest(t.Context(), &Request{User: &ownerUser}))
		if !slices.Equal(metadata.asked, []frontend.RatingKey{proven}) {
			t.Errorf("%s: asked for %v", name, metadata.asked)
		}
	}
}
