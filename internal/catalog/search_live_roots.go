package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (c *Catalog) liveSearchRoots(ctx context.Context, query string, types []core.MediaType, limit int) []core.Title {
	if limit <= 0 || !c.TMDBConfigured() || core.IsShortSearch(query) || core.SearchLocalOnly(ctx) {
		return nil
	}
	movie := slices.Contains(types, core.TypeMovie)
	show := slices.Contains(types, core.TypeShow)
	if !movie && !show {
		return nil
	}
	key := fmt.Sprintf("explicit-title:%t%t:%s:%q", movie, show, c.config().Language, strings.ToLower(query))
	wait := 250 * time.Millisecond
	if noReadWait(ctx) {
		wait = 0
	}
	rows, _ := c.cachedExplicitTMDBSearch(ctx, key, wait, func(work context.Context) ([]core.Title, error) {
		return c.fetchTitleSearch(work, query, movie, show, limit, 1)
	})
	sq := parseSearchQuery(query)
	out := make([]core.Title, 0, min(limit, len(rows)))
	for _, row := range rows {
		if row.Key == 0 || row.Adult || !row.IsReleased(c.now()) && !c.upcomingMovie(&row) {
			continue
		}
		row.SearchScore = scoreSearchText(sq, &row)
		if row.SearchScore == 0 {
			row.SearchScore = searchRemoteOnly + popularityPrior(row.Popularity, row.VoteCount)
		}
		if !c.inLibrary(row.Key) {
			row.SearchScore = outsideScore(row.SearchScore)
		}
		out = append(out, row)
		if len(out) == limit {
			break
		}
	}
	return c.FilterVisibility(ctx, out)
}
