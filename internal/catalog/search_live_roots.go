package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (c *Catalog) liveSearchRoots(ctx context.Context, query string, types []core.MediaType) ([]core.Title, error) {
	const limit = core.SearchProviderLimit
	movie := slices.Contains(types, core.TypeMovie)
	show := slices.Contains(types, core.TypeShow)
	if !movie && !show {
		return nil, nil
	}
	sq := parseSearchQuery(query)
	tail, tailScores := c.searchTail(sq, movie, show, limit)
	out := make([]core.Title, 0, len(tail))
	for _, entry := range tail {
		row := entry.Title
		if !entry.DateUnknown && !row.IsReleased(c.now()) {
			continue
		}
		row.SearchScore = outsideScore(tailScores[row.Key])
		out = append(out, row)
	}
	var rows []core.Title
	language := c.config().Language
	if core.SearchLocalOnly(ctx) && core.WantsSearchOffers(ctx) && !core.IsShortSearch(query) {
		c.collectTitleSearchOffers(ctx, query, language, movie, show, c.TMDBConfigured())
	}
	if !core.IsShortSearch(query) && !core.SearchLocalOnly(ctx) {
		if c.TMDBConfigured() {
			key := fmt.Sprintf("indexed-tmdb-title:%t%t:%s:%q", movie, show, language, strings.ToLower(query))
			wait := 250 * time.Millisecond
			if tailAnswers(out, tailScores) {
				wait = 0
			} else if core.ColdSearch(ctx) {
				wait = 75 * time.Millisecond
			} else if noReadWait(ctx) {
				wait = 0
			}
			rows, _ = c.cachedExplicitTMDBSearch(ctx, key, wait, func(work context.Context) ([]core.Title, error) {
				return c.fetchTitleSearch(work, query, movie, show, limit, 1)
			})
		}
		if sources := c.sourceSearches(movie, show); len(sources) > 0 {
			var sourceIDs []string
			for _, source := range sources {
				sourceIDs = append(sourceIDs, string(source.ID()))
			}
			key := fmt.Sprintf("indexed-live:%t%t:%s:%q:%s", movie, show, language, strings.ToLower(query), strings.Join(sourceIDs, "|"))
			found, _ := c.cachedExplicitTMDBSearch(ctx, key, 0, func(work context.Context) ([]core.Title, error) {
				return c.searchSourceRows(work, sources, core.MetadataSearch{Title: query, Language: language}, movie, show, limit), nil
			})
			rows = append(slices.Clone(rows), found...)
		}
	}
	rows = c.reloadSearchRows(ctx, rows)
	keys := make([]core.RatingKey, 0, len(out)+len(rows))
	for _, group := range [][]core.Title{out, rows} {
		for _, title := range group {
			keys = append(keys, title.Key)
		}
	}
	local, err := c.storedSearchLibraryKeys(ctx, keys)
	if err != nil {
		return nil, err
	}
	out = slices.DeleteFunc(out, func(title core.Title) bool { return local[title.Key] })
	tailAt := make(map[core.RatingKey]int, len(out))
	for i, title := range out {
		tailAt[title.Key] = i
	}
	remoteCount := 0
	for _, row := range rows {
		if row.Key == 0 || row.Adult || !row.IsReleased(c.now()) && !c.upcomingMovie(&row) {
			continue
		}
		row.SearchScore = scoreSearchText(sq, &row)
		if row.SearchScore == 0 {
			row.SearchScore = searchRemoteOnly + popularityPrior(row.Popularity, row.VoteCount)
		}
		if !local[row.Key] {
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
	return c.FilterVisibility(ctx, out), nil
}

// This is bounded by the provider contributions. It avoids using the old
// heap lexicon's membership when ranking a live reply after a restart.
func (c *Catalog) storedSearchLibraryKeys(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	where, args := c.keyMembership("t.key", false, keys)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), "SELECT t.key FROM catalog_titles t WHERE "+where+
		" AND t.adult=0 AND t.type IN ('movie','show') AND "+searchWithoutAlias("t.key"), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	local := make(map[core.RatingKey]bool, len(keys))
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		local[key] = true
	}
	return local, rows.Err()
}

// Local typeahead advertises providers without starting their lookups.
func (c *Catalog) collectTitleSearchOffers(ctx context.Context, query, language string, movie, show, tmdb bool) {
	if tmdb {
		core.CollectSearchOffer(ctx, core.SearchOffer{
			ID: "metadata:tmdb", Kind: "metadata", Label: "More from TMDB",
			Find: func(work context.Context) ([]core.Title, error) {
				titles, err := c.fetchTitleSearch(work, query, movie, show, core.SearchProviderLimit, 1)
				if err != nil {
					return nil, err
				}
				c.rememberListSummaries(titles)
				return c.FilterVisibility(work, titles), nil
			},
		})
	}
	for _, source := range c.sourceSearches(movie, show) {
		core.CollectSearchOffer(ctx, core.SearchOffer{
			ID: "metadata:" + string(source.ID()), Kind: "metadata", Label: "More from the catalogue",
			Find: func(work context.Context) ([]core.Title, error) {
				hits := c.searchSourceRows(work, []core.MetadataSource{source},
					core.MetadataSearch{Title: query, Language: language}, movie, show, 12)
				return c.FilterVisibility(work, hits), work.Err()
			},
		})
	}
}
