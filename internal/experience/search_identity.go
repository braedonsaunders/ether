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
