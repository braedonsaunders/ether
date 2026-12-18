package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type canonicalSearchKey struct{}

func usesCanonicalSearch(ctx context.Context) bool {
	on, _ := ctx.Value(canonicalSearchKey{}).(bool)
	return on
}

// mergeSearchSources preserves cross-source identity candidates until all
// sources have applied their own visibility rules.
func mergeSearchSources(ctx context.Context, leading, rest []core.Title) ([]core.Title, int) {
	if !usesCanonicalSearch(ctx) {
		return frontend.MergeSearchTitleIdentities(leading, rest)
	}
	return mergeCanonicalSearchTitles(leading, rest, nil)
}

// Use the first position for each identity, keeping the strongest row in
// that group. A descriptive result retains precedence over a keyword hit.
func mergeCanonicalSearchTitles(leading, rest []core.Title, canonical map[core.RatingKey]core.RatingKey) ([]core.Title, int) {
	out := make([]core.Title, 0, len(leading)+len(rest))
	positions := make(map[core.RatingKey]int, len(leading)+len(rest))
	for group, titles := range [][]core.Title{leading, rest} {
		leadingCount := len(out)
		for _, title := range titles {
			key := canonical[title.Key]
			if key == 0 {
				key = title.Key
			}
			if i, found := positions[key]; key != 0 && found {
				if (group == 0 || i >= leadingCount) && title.SearchScore > out[i].SearchScore {
					out[i] = title
				}
				continue
			}
			positions[key] = len(out)
			out = append(out, title)
		}
		if group == 1 {
			return out, leadingCount
		}
	}
	return out, 0
}
