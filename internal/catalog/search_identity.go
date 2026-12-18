package catalog

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ResolveSearchIdentities resolves search rows against the catalogue's indexed
// provider IDs. It returns only mappings away from the row's own stable key.
// An explicit TMDB ID takes priority over an IMDb or TVDB match. Ambiguous
// external IDs without a TMDB ID cannot safely identify a catalogue title.
func (c *Catalog) ResolveSearchIdentities(ctx context.Context, titles []core.Title) (map[core.RatingKey]core.RatingKey, error) {
	type identity [9]any
	wanted := make([]identity, 0, len(titles))
	seen := make(map[core.RatingKey]bool, len(titles))
	for _, title := range titles {
		if title.Key == 0 || seen[title.Key] {
			continue
		}
		seen[title.Key] = true
		var packed core.RatingKey
		kind := sourceTitleKind(title.Type)
		switch title.Type {
		case core.TypeMovie:
			packed = core.MovieKey(title.IDs.TMDB)
		case core.TypeShow:
			packed = core.ShowKey(title.IDs.TMDB)
		}
		if packed == 0 || title.IDs.TMDB <= 0 {
			packed = 0
		}
		// Native titles already carry their canonical key. The indexed
		// catalogue search excludes superseded rows before returning them.
		if packed == title.Key || (kind == 0 && !title.Key.IsTitleKey()) ||
			(packed == 0 && title.IDs.IMDB == "" && title.IDs.TVDB <= 0 && !title.Key.Allocated()) {
			continue
		}
		wanted = append(wanted, identity{
			title.Key, title.Type, title.IDs.TMDB, strings.ToLower(strings.TrimSpace(title.IDs.IMDB)),
			title.IDs.TVDB, packed, kind, strconv.FormatInt(title.IDs.TMDB, 10), strconv.FormatInt(title.IDs.TVDB, 10),
		})
	}
	resolved := make(map[core.RatingKey]core.RatingKey)
	if len(wanted) == 0 {
		return resolved, nil
	}
	data, err := json.Marshal(wanted)
	if err != nil {
		return nil, err
	}
	source := `SELECT value->>0,value->>1,value->>2,value->>3,value->>4,value->>5,value->>6,value->>7,value->>8 FROM json_each(?)`
	if store.DialectOf(c.db) == store.Postgres {
		source = `SELECT CAST(value->>0 AS BIGINT),value->>1,CAST(value->>2 AS BIGINT),
			value->>3,CAST(value->>4 AS BIGINT),CAST(value->>5 AS BIGINT),
			CAST(value->>6 AS INTEGER),value->>7,value->>8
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
	external := func(column, value string) string {
		return `(SELECT CASE WHEN COUNT(*)=1 THEN MIN(key) END FROM (
			SELECT t.key FROM catalog_titles t
			WHERE t.type=w.type AND t.manual_type='' AND t.` + column + `=` + value + `
			AND ` + searchWithoutAlias("t.key") + ` LIMIT 2
		) AS matches)`
	}
	query := `WITH wanted(source_key,type,tmdb,imdb,tvdb,packed,kind,tmdb_text,tvdb_text) AS (` + source + `),
		picked AS MATERIALIZED (
			SELECT w.source_key, COALESCE(a.canonical_key,
				CASE WHEN w.type IN ('movie','show') AND w.tmdb>0 THEN
					COALESCE((SELECT t.key FROM catalog_titles t
						WHERE t.key=w.packed AND t.type=w.type AND t.tmdb_id=w.tmdb
						AND t.manual_type='' AND ` + searchWithoutAlias("t.key") + `),
						` + registered("tmdb", "w.tmdb_text", "t.tmdb_id=w.tmdb") + `,
						` + external("tmdb_id", "w.tmdb") + `)
				END, w.source_key) AS primary_key,
				CASE WHEN w.type IN ('movie','show') AND w.tmdb<=0 AND w.imdb<>''
					THEN COALESCE(` + registered("@imdb", "w.imdb", "t.imdb=w.imdb") + `,` + external("imdb", "w.imdb") + `) END AS imdb_key,
				CASE WHEN w.type IN ('movie','show') AND w.tmdb<=0 AND w.tvdb>0
					THEN COALESCE(` + registered("@tvdb", "w.tvdb_text", "t.tvdb=w.tvdb") + `,` + external("tvdb", "w.tvdb") + `) END AS tvdb_key
			FROM wanted w LEFT JOIN catalog_identity_alias a ON a.old_key=w.source_key
		), canonical AS (
			SELECT source_key, CASE
				WHEN primary_key<>source_key THEN primary_key
				WHEN imdb_key IS NOT NULL AND tvdb_key IS NOT NULL AND imdb_key<>tvdb_key THEN source_key
				ELSE COALESCE(imdb_key,tvdb_key,source_key) END AS canonical_key
			FROM picked
		)
		SELECT source_key,canonical_key FROM canonical WHERE canonical_key<>source_key`
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, string(data))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sourceKey, canonicalKey core.RatingKey
		if err := rows.Scan(&sourceKey, &canonicalKey); err != nil {
			return nil, err
		}
		resolved[sourceKey] = canonicalKey
	}
	return resolved, rows.Err()
}
