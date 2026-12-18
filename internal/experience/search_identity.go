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
	return frontend.MergeSearchTitleKeys(leading, rest)
}

// The inputs are in final response order, including exact-name promotion and
// the requested sort. Keep the first row for an identity in that order.
func mergeCanonicalSearchTitles(leading, rest []core.Title, canonical map[core.RatingKey]core.RatingKey) ([]core.Title, int) {
	out := make([]core.Title, 0, len(leading)+len(rest))
	seen := make(map[core.RatingKey]bool, len(leading)+len(rest))
	var prefix int
	for group, titles := range [][]core.Title{leading, rest} {
		for _, title := range titles {
			key := canonical[title.Key]
			if key == 0 {
				key = title.Key
			}
			if key != 0 && seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, title)
		}
		if group == 0 {
			prefix = len(out)
		}
	}
	return out, prefix
}
