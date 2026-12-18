package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Index entries contain the catalogue key that search can carry into a
	// canonical match. PostgreSQL can build these covering indexes after
	// readiness because the existing external-ID indexes also serve the lookup.
	store.RegisterAfter("catalog_search_identity", "catalog")
	store.Register("catalog_search_identity", 1, `
CREATE INDEX IF NOT EXISTS catalog_search_imdb_identity ON catalog_titles(imdb,type,key)
 WHERE manual_type='' AND imdb<>'' AND type IN ('movie','show');
CREATE INDEX IF NOT EXISTS catalog_search_tvdb_identity ON catalog_titles(tvdb,type,key)
 WHERE manual_type='' AND tvdb>0 AND type IN ('movie','show');`)
}

// ReadCanonicalSearchPage resolves already-authorized results using the
// catalogue's indexed provider IDs and returns a page in their input order.
func (c *Catalog) ReadCanonicalSearchPage(ctx context.Context, term string, titles []core.Title, window, offset, limit int) (core.CanonicalSearchPage, error) {
	var page core.CanonicalSearchPage
	if len(titles) == 0 || window <= 0 {
		return page, nil
	}
	exactTitle := ExactTitleMatcher(term)
	type input [12]any
	wanted := make([]input, 0, len(titles))
	for i, title := range titles {
		kind := sourceTitleKind(title.Type)
		var packed core.RatingKey
		if title.IDs.TMDB > 0 && kind != 0 {
			packed = packedTitleKey(title.Type, title.IDs.TMDB)
		}
		// Native rows already have their canonical key. Search excludes
		// superseded native titles before constructing its ranked inputs.
		lookup := packed != title.Key && (title.Key.Allocated() ||
			kind != 0 && (title.IDs.TMDB > 0 || title.IDs.IMDB != "" || title.IDs.TVDB > 0))
		wanted = append(wanted, input{
			title.Key, title.Type, title.IDs.TMDB, strings.ToLower(strings.TrimSpace(title.IDs.IMDB)),
			title.IDs.TVDB, packed, kind, strconv.FormatInt(title.IDs.TMDB, 10), strconv.FormatInt(title.IDs.TVDB, 10),
			i, flagInt(exactTitle(title)), flagInt(lookup),
		})
	}
	data, err := json.Marshal(wanted)
	if err != nil {
		return page, err
	}
	source := `SELECT value->>0,value->>1,value->>2,value->>3,value->>4,value->>5,value->>6,value->>7,value->>8,value->>9,value->>10,value->>11 FROM json_each(?)`
	if store.DialectOf(c.db) == store.Postgres {
		source = `SELECT CAST(value->>0 AS BIGINT),value->>1,CAST(value->>2 AS BIGINT),
			value->>3,CAST(value->>4 AS BIGINT),CAST(value->>5 AS BIGINT),
			CAST(value->>6 AS INTEGER),value->>7,value->>8,
			CAST(value->>9 AS INTEGER),CAST(value->>10 AS INTEGER),CAST(value->>11 AS INTEGER)
			FROM json_array_elements(CAST(? AS JSON))`
	}
	// Source publication maintains catalog_identity and aliases together.
	// Accept the stored mapping only when its canonical row is still present
	// and agrees with the requested external ID.
	registered := func(provider, id, matches string) string {
		return `(SELECT t.key FROM catalog_identity i
			LEFT JOIN catalog_identity_alias a ON a.old_key=i.key
			JOIN catalog_titles t ON t.key=COALESCE(a.canonical_key,i.key)
			WHERE i.kind=w.kind AND i.provider='` + provider + `' AND i.provider_id=` + id + `
			AND t.type=w.type AND t.manual_type='' AND ` + matches + `)`
	}
	// Restrict each external probe to two rows: one can be a match, two
	// are ambiguous. When two external IDs give different matches, leave
	// the source key in place. Do not link to a superseded catalogue row.
	external := func(column, value, valid string) string {
		return `(SELECT CASE WHEN COUNT(*)=1 THEN MIN(key) END FROM (
			SELECT t.key FROM catalog_titles t
			WHERE t.type=w.type AND t.type IN ('movie','show') AND t.manual_type=''
			AND ` + valid + ` AND t.` + column + `=` + value + `
			AND ` + searchWithoutAlias("t.key") + ` LIMIT 2
		) AS matches)`
	}
	query := `WITH wanted(source_key,type,tmdb,imdb,tvdb,packed,kind,tmdb_text,tvdb_text,ordinal,exact,lookup) AS (` + source + `),
		picked AS MATERIALIZED (
			SELECT w.source_key,w.ordinal,w.exact, COALESCE(a.canonical_key,
				CASE WHEN w.lookup=1 AND w.type IN ('movie','show') AND w.tmdb>0 THEN
					COALESCE((SELECT t.key FROM catalog_titles t
						WHERE t.key=w.packed AND t.type=w.type AND t.tmdb_id=w.tmdb
						AND t.manual_type='' AND ` + searchWithoutAlias("t.key") + `),
						` + registered("tmdb", "w.tmdb_text", "t.tmdb_id=w.tmdb") + `,
						` + external("tmdb_id", "w.tmdb", "t.tmdb_id>0") + `)
				END, w.source_key) AS primary_key,
				CASE WHEN w.lookup=1 AND w.type IN ('movie','show') AND w.tmdb<=0 AND w.imdb<>''
					THEN COALESCE(` + registered("@imdb", "w.imdb", "t.imdb=w.imdb") + `,` + external("imdb", "w.imdb", "t.imdb<>''") + `) END AS imdb_key,
				CASE WHEN w.lookup=1 AND w.type IN ('movie','show') AND w.tmdb<=0 AND w.tvdb>0
					THEN COALESCE(` + registered("@tvdb", "w.tvdb_text", "t.tvdb=w.tvdb") + `,` + external("tvdb", "w.tvdb", "t.tvdb>0") + `) END AS tvdb_key
			FROM wanted w LEFT JOIN catalog_identity_alias a ON w.lookup=1 AND a.old_key=w.source_key
		), matches AS MATERIALIZED (
			SELECT ordinal,exact, CASE
				WHEN primary_key<>source_key THEN primary_key
				WHEN imdb_key IS NOT NULL AND tvdb_key IS NOT NULL AND imdb_key<>tvdb_key THEN source_key
				ELSE COALESCE(imdb_key,tvdb_key,source_key) END AS canonical_key
			FROM picked
		), total AS (
			SELECT CASE WHEN n>? THEN ? ELSE n END AS total FROM (
				SELECT COUNT(DISTINCT NULLIF(canonical_key,0)) +
					COUNT(CASE WHEN canonical_key=0 THEN 1 END) AS n
				FROM matches
			) AS count_matches
		), winners AS MATERIALIZED (
			SELECT MIN(ordinal) AS ordinal FROM matches
			GROUP BY canonical_key,CASE WHEN canonical_key=0 THEN ordinal ELSE 0 END
		), first_inexact AS (
			SELECT MIN(w.ordinal) AS ordinal FROM winners w
			JOIN matches m ON m.ordinal=w.ordinal WHERE m.exact=0
		), response AS (
			SELECT ordinal FROM winners ORDER BY ordinal LIMIT ? OFFSET ?
		)
		SELECT total,CASE WHEN n>total THEN total ELSE n END AS exact_prefix,
			CAST(NULL AS INTEGER) AS ordinal
		FROM total CROSS JOIN (
			SELECT COUNT(*) AS n FROM winners w CROSS JOIN first_inexact b
			WHERE b.ordinal IS NULL OR w.ordinal<b.ordinal
		) AS exact_matches
		UNION ALL SELECT CAST(NULL AS BIGINT),0,ordinal FROM response
		ORDER BY ordinal NULLS FIRST`
	if offset >= window {
		limit = 0
	} else {
		limit = min(limit, window-offset)
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, string(data), window, window, limit, offset)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var total, ordinal sql.NullInt64
		var exactPrefix int
		if err := rows.Scan(&total, &exactPrefix, &ordinal); err != nil {
			return page, err
		}
		if total.Valid {
			page.Total = int(total.Int64)
			page.ExactTitlePrefix = exactPrefix
		}
		if ordinal.Valid {
			page.Items = append(page.Items, titles[ordinal.Int64])
		}
	}
	return page, rows.Err()
}
