package safety

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// fakeTags is an owner-tag index keyed by title.
type fakeTags struct {
	byKey  map[core.RatingKey][]string
	broken bool
}

func (f fakeTags) OwnerTagsOf(key, showKey core.RatingKey) ([]string, bool) {
	if f.broken {
		return nil, false
	}
	out := slices.Clone(f.byKey[key])
	if showKey != 0 && showKey != key {
		out = append(out, f.byKey[showKey]...)
	}
	return out, true
}

func (f fakeTags) OwnerTagInUse(tag string) bool {
	for _, tags := range f.byKey {
		for _, have := range tags {
			if strings.EqualFold(have, strings.TrimSpace(tag)) {
				return true
			}
		}
	}
	return false
}

func TestViewerTagListsAllowAndExclude(t *testing.T) {
	kidsMovie, plainMovie, kidsShow, scaryKids := core.MovieKey(1), core.MovieKey(2), core.ShowKey(3), core.MovieKey(4)
	tags := fakeTags{byKey: map[core.RatingKey][]string{
		kidsMovie: {"kids"},
		kidsShow:  {"kids"},
		scaryKids: {"kids", "scary"},
	}}
	s := shareService(t, PlexShare{})
	s.SetOwnerTags(tags)
	u := &core.User{ID: 5}
	if err := s.Put(context.Background(), u.ID, Policy{AllowedTags: []string{" Kids "}, ExcludedTags: []string{"SCARY"}}); err != nil {
		t.Fatal(err)
	}
	if p := s.Get(u.ID); !slices.Equal(p.AllowedTags, []string{"kids"}) || !slices.Equal(p.ExcludedTags, []string{"scary"}) {
		t.Fatalf("stored lists %+v %+v", p.AllowedTags, p.ExcludedTags)
	}
	if !s.Restricted(u) {
		t.Fatal("a viewer with tag lists is restricted")
	}
	episode := &core.Title{Key: core.EpisodeKey(3, 1, 1), ShowKey: kidsShow, Type: core.TypeEpisode}
	for _, tc := range []struct {
		name  string
		title *core.Title
		want  bool
	}{
		{"tagged movie", &core.Title{Key: kidsMovie, Type: core.TypeMovie}, true},
		{"untagged movie", &core.Title{Key: plainMovie, Type: core.TypeMovie}, false},
		{"episode of a tagged show", episode, true},
		{"excluded tag wins", &core.Title{Key: scaryKids, Type: core.TypeMovie}, false},
	} {
		if got := s.Allowed(u, tc.title); got != tc.want {
			t.Errorf("%s: allowed=%v want %v", tc.name, got, tc.want)
		}
	}
	// The rating limit still applies to a tagged title.
	capped := &core.User{ID: u.ID, MaxContentRating: "G"}
	if s.Allowed(capped, &core.Title{Key: kidsMovie, Type: core.TypeMovie, ContentRating: "R"}) {
		t.Fatal("an allowed tag lifted the rating limit")
	}
	// Without a readable index a policy with tag lists refuses.
	s.SetOwnerTags(fakeTags{broken: true})
	if s.Allowed(u, &core.Title{Key: kidsMovie, Type: core.TypeMovie}) {
		t.Fatal("unreadable tags must fail closed")
	}
	if AllowedWithPolicy(u, &core.Title{Key: kidsMovie, Type: core.TypeMovie}, s.Get(u.ID)) {
		t.Fatal("AllowedWithPolicy without a tag source must refuse a tag policy")
	}
	s.SetOwnerTags(tags)
	f := s.BrowseShareFilter(u, core.TypeMovie)
	if !slices.Equal(f.RequireAnyTags, []string{"kids"}) || !slices.Equal(f.ExcludeTags, []string{"scary"}) {
		t.Fatalf("share filter tags: %+v %+v", f.RequireAnyTags, f.ExcludeTags)
	}
	// An unrestricted viewer is unaffected.
	if !s.Allowed(&core.User{ID: 6}, &core.Title{Key: plainMovie, Type: core.TypeMovie}) {
		t.Fatal("unrestricted viewer")
	}
}

func TestViewerTagListValidation(t *testing.T) {
	for _, p := range []Policy{
		{AllowedTags: []string{""}},
		{ExcludedTags: []string{strings.Repeat("x", 65)}},
		{AllowedTags: make([]string, 33)},
	} {
		if err := p.Validate(); err == nil {
			t.Fatalf("accepted %+v", p)
		}
	}
	if err := (Policy{AllowedTags: []string{"kids"}, ExcludedTags: []string{"scary"}}).Validate(); err != nil {
		t.Fatal(err)
	}
}

// A plex.tv share label also matches owner tags: an allowed label the owner
// tags titles with is strict, and a denied label hides tagged titles.
func TestPlexShareLabelsMatchOwnerTags(t *testing.T) {
	tagged, plain := core.MovieKey(1), core.MovieKey(2)
	tags := fakeTags{byKey: map[core.RatingKey][]string{tagged: {"kids"}}}
	allow := shareService(t, PlexShare{FilterMovies: "label=Kids"})
	allow.SetOwnerTags(tags)
	u := &core.User{ID: 7}
	if !allow.Allowed(u, &core.Title{Key: tagged, Type: core.TypeMovie}) {
		t.Fatal("tagged title passes an allow label")
	}
	if allow.Allowed(u, &core.Title{Key: plain, Type: core.TypeMovie}) {
		t.Fatal("an allow label that is a tag hides untagged titles")
	}
	if !allow.Allowed(u, &core.Title{Key: plain, Type: core.TypeMovie, CollectionName: "Kids"}) {
		t.Fatal("the collection name still matches")
	}
	if f := allow.BrowseShareFilter(u, core.TypeMovie); !slices.Equal(f.IncludeLabelTags, []string{"Kids"}) {
		t.Fatalf("label tags in SQL filter: %+v", f.IncludeLabelTags)
	}
	deny := shareService(t, PlexShare{FilterMovies: "label!=Kids"})
	deny.SetOwnerTags(tags)
	if deny.Allowed(u, &core.Title{Key: tagged, Type: core.TypeMovie}) {
		t.Fatal("a denied label hides a tagged title")
	}
	if !deny.Allowed(u, &core.Title{Key: plain, Type: core.TypeMovie}) {
		t.Fatal("a denied label keeps untagged titles")
	}
	if f := deny.BrowseShareFilter(u, core.TypeMovie); !slices.Equal(f.ExcludeTags, []string{"Kids"}) {
		t.Fatalf("denied label tags in SQL filter: %+v", f.ExcludeTags)
	}
}
