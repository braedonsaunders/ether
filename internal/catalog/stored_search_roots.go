package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A list is sought for its films and shows when it holds more seasons and
// episodes than rootSeekChildren, and rootSeekShare for each film or show.
const (
	rootSeekChildren = 5000
	rootSeekShare    = 8
)

// rootPostings are the postings of one list (its gram, three times) that are
// no season or episode. The list is ordered by tier, rank and key, and a key
// tells the kind of its title, so each rank of each tier is entered
// before the seasons' keys, behind the episodes', and behind those of episodes
// without a TMDB number.
var rootPostings = fmt.Sprintf(`SELECT p.* FROM (WITH RECURSIVE level(tier,impact) AS (
 SELECT t.value,(SELECT l.impact FROM catalog_search_postings l WHERE l.gram=? AND l.tier=t.value ORDER BY l.impact DESC LIMIT 1) FROM json_each('[0,1,2,3,4,5]') t
 UNION ALL
 SELECT level.tier,(SELECT l.impact FROM catalog_search_postings l WHERE l.gram=? AND l.tier=level.tier AND l.impact<level.impact ORDER BY l.impact DESC LIMIT 1)
 FROM level WHERE level.impact IS NOT NULL) SELECT tier,impact FROM level WHERE impact IS NOT NULL) level
 CROSS JOIN (SELECT 0 AS low,%d AS high UNION ALL SELECT %d,%d UNION ALL SELECT %d,%d) keys
 CROSS JOIN catalog_search_postings p ON p.gram=? AND p.tier=level.tier AND p.impact=level.impact AND p.key>=keys.low AND p.key<keys.high`,
	int64(core.SeasonKey(0, 0)), int64(core.CollectionKey(0)), core.AllocatedEpisodeBase,
	core.AllocatedEpisodeBase+core.AllocatedKeyMaxSeq, int64(1)<<62)

// seekRootPostings marks the arms of a search for films and shows whose list
// is nearly all seasons and episodes. "Episode 5" would read the names of
// every episode there is to find the few films that hold both words.
func (c *Catalog) seekRootPostings(ctx context.Context, page, count []storedPostingArm) ([]storedPostingArm, []storedPostingArm, error) {
	if store.DialectOf(c.db) != store.SQLite || !c.storedRankReady(ctx) {
		return page, count, nil
	}
	eligible := func(arm storedPostingArm) bool {
		return !arm.franchise && storedPostingDriver(arm) != "" && !strings.Contains(arm.kinds, "'season'") && !strings.Contains(arm.kinds, "'episode'")
	}
	var lists []any
	for _, arm := range slices.Concat(page, count) {
		if list := storedPostingDriver(arm); eligible(arm) && !slices.Contains(lists, any(list)) {
			lists = append(lists, list)
		}
	}
	if len(lists) == 0 {
		return page, count, nil
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), fmt.Sprintf("SELECT gram FROM catalog_search_frequency WHERE gram IN (%s) AND seasons+episodes>%d AND seasons+episodes>%d*(movies+shows)",
		placeholders(len(lists)), rootSeekChildren, rootSeekShare), lists...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	seek := map[string]bool{}
	for rows.Next() {
		var list string
		if err := rows.Scan(&list); err != nil {
			return nil, nil, err
		}
		seek[list] = true
	}
	if len(seek) == 0 {
		return page, count, rows.Err()
	}
	mark := func(arms []storedPostingArm) []storedPostingArm {
		arms = slices.Clone(arms)
		for i := range arms {
			arms[i].roots = eligible(arms[i]) && seek[storedPostingDriver(arms[i])]
		}
		return arms
	}
	return mark(page), mark(count), rows.Err()
}
