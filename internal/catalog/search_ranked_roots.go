package catalog

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// readRankedRoots applies the raw catalogue release and published availability
// predicates before the page cut. Its input scores already include affinity.
func (c *Catalog) readRankedRoots(ctx context.Context, ranked []core.Title, limit int) ([]core.Title, error) {
	if len(ranked) == 0 {
		return nil, nil
	}
	type hit struct {
		Key   core.RatingKey `json:"key"`
		Score float64        `json:"score"`
	}
	input := make([]hit, len(ranked))
	scores := make(map[core.RatingKey]float64, len(ranked))
	for i, title := range ranked {
		input[i] = hit{Key: title.Key, Score: title.SearchScore}
		scores[title.Key] = title.SearchScore
	}
	data, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	source := `SELECT json_extract(value,'$.key') AS key,json_extract(value,'$.score') AS score FROM json_each(?)`
	if store.DialectOf(c.db) == store.Postgres {
		source = `SELECT CAST(value->>'key' AS BIGINT) AS key,CAST(value->>'score' AS DOUBLE PRECISION) AS score
			FROM json_array_elements(CAST(? AS JSON))`
	}
	cols := qualifiedTitleCols("t")
	memoRatings := reqmemo.Active(ctx)
	if memoRatings {
		cols += ", " + storedEnforcementSQL("t")
	}
	gate, gateArgs := c.searchGateConds(ctx, "t")
	where := `t.adult=0 AND ` + searchWithoutAlias("t.key") + `
		AND (((t.released_ts<>0 OR t.release_epoch=1) AND t.released_ts<=?)
			OR (t.released_ts=0 AND t.release_epoch<>1 AND t.manual_type<>''))`
	if gate != "" {
		where += " AND " + gate
	}
	args := append([]any{string(data), c.now().Unix()}, gateArgs...)
	args = append(args, limit)
	gen := c.writeGen.Load()
	titles, err := c.querySearchRows(ctx, false, true,
		memoRatings, `WITH page AS MATERIALIZED (
			SELECT t.canonical_key, ranked.score, t.popularity FROM (`+source+`) ranked
			CROSS JOIN catalog_search_titles t ON t.canonical_key=ranked.key WHERE `+where+`
			ORDER BY ranked.score DESC,t.popularity DESC,t.canonical_key LIMIT ?
		)
		SELECT `+cols+` FROM page CROSS JOIN catalog_titles t ON t.key=page.canonical_key
		ORDER BY page.score DESC,page.popularity DESC,page.canonical_key`, args...)
	if err != nil {
		return nil, err
	}
	c.rememberSearchShowEvidence(ctx, gen, titles)
	for i := range titles {
		titles[i].SearchScore = scores[titles[i].Key]
	}
	return titles, nil
}
