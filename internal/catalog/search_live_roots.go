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
	if limit <= 0 {
		return nil
	}
	movie := slices.Contains(types, core.TypeMovie)
	show := slices.Contains(types, core.TypeShow)
	if !movie && !show {
		return nil
	}
	sq := parseSearchQuery(query)
	tail, tailScores := c.searchTail(sq, movie, show, limit)
	out := make([]core.Title, 0, len(tail))
	tailAt := make(map[core.RatingKey]int, len(tail))
	for _, entry := range tail {
		row := entry.Title
		if c.inLibrary(row.Key) || !entry.DateUnknown && !row.IsReleased(c.now()) {
			continue
		}
		row.SearchScore = outsideScore(tailScores[row.Key])
		tailAt[row.Key] = len(out)
		out = append(out, row)
	}
	if !c.TMDBConfigured() || core.IsShortSearch(query) || core.SearchLocalOnly(ctx) {
		return c.FilterVisibility(ctx, out)
	}
	key := fmt.Sprintf("explicit-title:%t%t:%s:%q", movie, show, c.config().Language, strings.ToLower(query))
	wait := 250 * time.Millisecond
	if noReadWait(ctx) || tailAnswers(tail, tailScores) {
		wait = 0
	}
	rows, _ := c.cachedExplicitTMDBSearch(ctx, key, wait, func(work context.Context) ([]core.Title, error) {
		return c.fetchTitleSearch(work, query, movie, show, limit, 1)
	})
	remoteCount := 0
	for _, row := range c.reloadSearchRows(ctx, rows) {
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
		if at, fromTail := tailAt[row.Key]; fromTail {
			row.SearchScore = max(row.SearchScore, out[at].SearchScore)
			out[at] = row
		} else {
			out = append(out, row)
		}
		remoteCount++
		if remoteCount == limit {
			break
		}
	}
	return c.FilterVisibility(ctx, out)
}
