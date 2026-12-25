package catalog

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// minCommonWordTitles is how many films and shows a short word's list must hold
// before its total is worked out from the counters. The exceptions of a
// library are a few thousand titles; a shorter list is quicker to read.
const minCommonWordTitles = 5000

// searchExceptions is U: the films and shows, of the types in filters, for
// which a dated title of the catalogue isn't simply in scope. Every other
// dated title passes one of the filters. ok is false where that can't be told.
//
// It rests on the browse total's own rule (tallyShape, tallyUnsettled). A
// search differs from a browse in that a title needn't be in the mirror, and
// that an undated one can be in scope; those are all in U. An adult title and
// one with another identity are in no word's list.
func (c *Catalog) searchExceptions(ctx context.Context, filters []core.Filter) (types []core.MediaType, keys string, args []any, ok bool) {
	if core.CatalogViewerRestricted(ctx) {
		return nil, "", nil, false
	}
	release, _ := c.searchRootReleaseSQL("t")
	if c.orPlaybackPin(ctx, "t", release) != release {
		return nil, "", nil, false
	}
	var arms []string
	plain := map[core.MediaType]bool{}
	for _, f := range filters {
		if f.Type != core.TypeMovie && f.Type != core.TypeShow {
			return nil, "", nil, false
		}
		if !slices.Contains(types, f.Type) {
			types = append(types, f.Type)
		}
		if plain[f.Type] {
			// Filters of one type add to each other.
			continue
		}
		if f.Type == core.TypeMovie && c.config().ReleaseMode == config.ModeDigital {
			continue
		}
		f = c.viewerPaging(ctx, f)
		if !f.CatalogCandidates {
			if policy := c.libraryViewerPolicy(ctx, f, f.CatalogViewerID, true); policy != nil {
				if hidden, _ := policy.ForDialect(store.DialectOf(c.db)).SQLHidden(); hidden != "0=1" {
					continue
				}
			}
			f.CatalogCandidates = true
		}
		shape, whole := c.tallyShape(f)
		if !whole || shape.genre != "" || shape.country != "" || shape.studioNames != "" || shape.years || shape.yearSet != nil ||
			shape.first != nil || shape.ranked {
			continue
		}
		// The counters of a word know nothing of the tally's own bookkeeping.
		shape.pending, shape.staged, shape.unaired = false, false, false
		unsettled, unsettledArgs := c.tallyUnsettled(shape, f)
		arms, args = append(arms, unsettled), append(args, unsettledArgs...)
		plain[f.Type] = true
	}
	for _, typ := range types {
		if !plain[typ] {
			return nil, "", nil, false
		}
		arms, args = append(arms, "SELECT key FROM catalog_titles WHERE type=? AND released_ts=0"), append(args, string(typ))
	}
	return types, strings.Join(arms, " UNION ALL "), args, len(types) > 0
}

// readCommonWordTotal is the exact total of a short word that very many films
// and shows hold ("the"), without reading its list: the word's counters, less
// the exceptions the filters refuse, more those they admit though the counters
// leave them out. visible is the filters' admission of title t. The caller adds
// what the arms outside the word's own list bring.
func (c *Catalog) readCommonWordTotal(ctx context.Context, arms []storedPostingArm, live []rootSearchRank, filters []core.Filter,
	visible string, visibleArgs []any, page *core.CanonicalSearchPage) (storedFrequencyCount, error) {
	var none, result storedFrequencyCount
	if store.DialectOf(c.db) != store.SQLite || visible == "" {
		return none, nil
	}
	var kinds string
	for _, arm := range arms {
		if arm.coverage {
			result.coverage, kinds = arm.gram, arm.kinds
		} else {
			result.extras = append(result.extras, arm)
		}
	}
	if !strings.HasPrefix(result.coverage, "w:") {
		return none, nil
	}
	types, exceptions, exceptionArgs, ok := c.searchExceptions(ctx, filters)
	if !ok {
		return none, nil
	}
	var dated, typed []string
	for _, typ := range types {
		kind := "'" + string(typ) + "'"
		if !strings.Contains(kinds, kind) {
			return none, nil
		}
		dated = append(dated, string(typ)+"s-undated_"+string(typ)+"s")
		typed = append(typed, kind)
	}
	inTypes := "p.kind IN (" + strings.Join(typed, ",") + ")"
	db := c.metadataReader(ctx)
	var total int
	if err := db.QueryRowContext(ctx, "SELECT COALESCE((SELECT "+strings.Join(dated, "+")+" FROM catalog_search_frequency WHERE gram=?),0)", result.coverage).Scan(&total); err != nil {
		return none, err
	}
	if total < cmp.Or(c.commonWordTitles, minCommonWordTitles) {
		return none, nil
	}

	// Counted by the word's counters, and admitted by the filters, for each
	// exception that holds the word.
	query := "WITH exceptions AS MATERIALIZED (SELECT DISTINCT key FROM (" + exceptions + "))," +
		" held AS MATERIALIZED (SELECT p.key,p.tier,1-p.undated AS counted FROM exceptions u CROSS JOIN catalog_search_postings p ON p.key=u.key AND p.gram=? WHERE " + inTypes + ")," +
		" judged AS (SELECT held.tier,(CASE WHEN " + visible + " THEN 1 ELSE 0 END)-held.counted AS change FROM held CROSS JOIN catalog_titles t ON t.key=held.key)" +
		" SELECT COALESCE(SUM(change),0),COALESCE(SUM(CASE WHEN tier=0 THEN change END),0)," +
		"(SELECT COUNT(*) FROM catalog_search_postings p WHERE p.gram=? AND p.tier=0 AND p.undated=0 AND " + inTypes + ")," +
		"EXISTS(SELECT 1 FROM catalog_search_postings p CROSS JOIN catalog_titles t ON t.key=p.key WHERE p.gram=? AND p.tier<=2 AND " + inTypes + " AND (" + visible + ") LIMIT 1 OFFSET 0)" +
		" FROM judged"
	args := append(slices.Clone(exceptionArgs), result.coverage)
	args = append(append(args, visibleArgs...), result.coverage, result.coverage)
	args = append(args, visibleArgs...)
	var change, exactChange, exact int
	var named bool
	if err := db.QueryRowContext(ctx, store.PlanOnce(db, query), args...).Scan(&change, &exactChange, &exact, &named); err != nil {
		return none, err
	}
	page.Total, page.ExactTitlePrefix, page.Named = total+change, exact+exactChange, named
	if len(live) == 0 {
		return result, nil
	}

	keys := make([]core.RatingKey, len(live))
	for i, row := range live {
		keys[i] = row.key
	}
	in, bind := c.keyMembership("p.key", false, keys)
	liveArgs := append(append([]any{result.coverage}, bind...), visibleArgs...)
	rows, err := store.QueryRead(ctx, db, "SELECT p.key,CASE WHEN p.tier=0 THEN 2 WHEN p.tier=1 THEN 1 ELSE 0 END FROM catalog_search_postings p CROSS JOIN catalog_titles t ON t.key=p.key WHERE p.gram=? AND "+
		inTypes+" AND "+in+" AND ("+visible+")", liveArgs...)
	if err != nil {
		return none, err
	}
	defer rows.Close()
	result.live = make(map[core.RatingKey]core.TitleNameRank, len(live))
	for rows.Next() {
		var key core.RatingKey
		var rank core.TitleNameRank
		if err := rows.Scan(&key, &rank); err != nil {
			return none, err
		}
		result.live[key] = rank
	}
	return result, rows.Err()
}
