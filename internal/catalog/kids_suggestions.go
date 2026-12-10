package catalog

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

// KidsSuggestionGenres are the TMDB genres a kids suggestion carries at
// least one of. "Kids" is TMDB's TV genre; movies use Family and Animation.
var KidsSuggestionGenres = []string{"Family", "Animation", "Kids"}

// MaxKidsSuggestions is the most suggestions one call returns.
const MaxKidsSuggestions = 500

// KidsSuggestionQuery asks for titles the owner may want to tag for kids.
type KidsSuggestionQuery struct {
	// Type is core.TypeMovie or core.TypeShow.
	Type core.MediaType
	// MaxRating is the highest content rating suggested (an age group's
	// rating limit, such as "PG"). Unrated titles are never suggested.
	MaxRating string
	// Tag is the owner tag that marks titles for kids; titles that carry
	// it already are left out.
	Tag string
	// Offset and Limit page the list, most popular first. Limit is 1 to
	// MaxKidsSuggestions; 0 is 100.
	Offset, Limit int
}

// KidsSuggestions lists catalogue titles that look made for children and
// do not carry q.Tag yet: one of KidsSuggestionGenres, a known rating no
// higher than q.MaxRating, and nothing for adults (an adult title, or a
// strong adult keyword). It reads the same browse query as the console's
// library browser, sorted by popularity like its "Most popular". It only
// suggests: tagging is the owner's choice.
func (c *Catalog) KidsSuggestions(ctx context.Context, q KidsSuggestionQuery) (core.Page, error) {
	if q.Type != core.TypeMovie && q.Type != core.TypeShow {
		return core.Page{}, errors.New("choose movies or shows")
	}
	if contentrating.EnforceLevelOf(q.MaxRating) == contentrating.Unrated {
		return core.Page{}, errors.New("choose a rating limit")
	}
	tag, ok := NormalizeTag(q.Tag)
	if !ok {
		return core.Page{}, errors.New("invalid tag")
	}
	if q.Offset < 0 || q.Limit < 0 || q.Limit > MaxKidsSuggestions {
		return core.Page{}, errors.New("invalid page bounds")
	}
	if q.Limit == 0 {
		q.Limit = 100
	}
	return c.Browse(ctx, core.BrowseQuery{
		Filter: core.Filter{
			Type:             q.Type,
			Genres:           KidsSuggestionGenres,
			MaxContentRating: q.MaxRating,
			ExcludeTags:      []string{tag},
			ExcludeKeywords:  contentrating.StrongAdultKeywords(),
			LocalOnly:        true,
		},
		Sort:   core.SortPopularity,
		Desc:   true,
		Offset: q.Offset,
		Limit:  q.Limit,
	})
}
