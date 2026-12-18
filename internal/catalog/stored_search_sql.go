package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type storedLexemeSourceKey struct{}

type storedLexemeRankSource struct {
	sql  string
	args []any
}

type lexemeRankQuery struct {
	Words                     []string
	WordsText                 string
	Edits                     []int
	Join, NoArticle, Last     string
	WholeEdits, Year, Content int
	Whole, Relax, Substring   bool
	LowerText                 string
	ChildAnchors              []string
	Yearless                  *lexemeRankQuery
}

func newLexemeRankQuery(text string, q searchQuery) lexemeRankQuery {
	data := lexemeRankQuery{
		Words: q.words, WordsText: strings.Join(q.words, " "), Join: q.join, NoArticle: q.noArticle,
		Edits: make([]int, len(q.words)), WholeEdits: spellDistance(q.join), Year: q.year,
		Relax: q.relax() != nil, LowerText: strings.ToLower(text),
		ChildAnchors: append([]string{}, childSearchAnchors(q.words)...),
		Substring:    len(q.words) == 1 && slices.ContainsFunc(q.runes, isUnspacedSearchRune),
	}
	if len(q.words) > 0 {
		data.Last = q.words[len(q.words)-1]
		data.Whole = len(q.words) == 1 || len(data.Last) >= 3
	}
	for i, word := range q.words {
		data.Edits[i] = q.spell(word)
		if !isSearchFiller(word) {
			data.Content++
		}
	}
	if q.yearless != nil {
		yearless := newLexemeRankQuery(text, *q.yearless)
		data.Yearless = &yearless
	}
	return data
}

// storedLexemeRanks supplies a relational rank source so the catalogue
// count and page see matching keys without returning the vocabulary rows to Go.
func (c *Catalog) storedLexemeRanks(ctx context.Context, query string, types []core.MediaType) (storedLexemeRankSource, error) {
	scoped := core.ScopedSearch(ctx)
	parsed := parseSearchQuery(query)
	source, args := storedLexemeSource(parsed, types, scoped)
	if source == "" {
		return storedLexemeRankSource{}, nil
	}
	query = strings.TrimSpace(query)
	rankData := "rank_data"
	queryArg := "CAST(? AS TEXT)"
	topLexemes := `SELECT field,name,words,id FROM (
		SELECT n.field,n.name,n.words,n.id,ROW_NUMBER() OVER (PARTITION BY n.words ORDER BY n.field,n.id) AS pick
		FROM catalog_search_lexemes n WHERE n.key=t.key AND n.field<4
	) distinct_names WHERE pick=1 ORDER BY field,id LIMIT ` + fmt.Sprint(searchMaxNames)
	names := "(SELECT json_group_array(json_object('Field',field,'Name',name,'Words',words)) FROM (" + topLexemes + ") names)"
	joinNames := ""
	if store.DialectOf(c.db) == store.Postgres {
		rankData = "CAST(rank_data AS JSONB)"
		data := newLexemeRankQuery(query, parsed)
		encoded, err := json.Marshal(data)
		if err != nil {
			return storedLexemeRankSource{}, err
		}
		query = string(encoded)
		queryArg += postgresLexemeCollation
		names = "lexemes.names"
		joinNames = ` CROSS JOIN LATERAL (
			SELECT COALESCE(json_agg(json_build_object('Field',field,'Name',name,'Words',words COLLATE "C")
				ORDER BY field,id)::text,'[]') AS names
			FROM (` + topLexemes + `) title_names
		) lexemes`
	}
	args = append(args, query, flagInt(scoped))
	return storedLexemeRankSource{
		sql: `WITH found AS MATERIALIZED (` + source + `),
		scores AS MATERIALIZED (
			SELECT t.key,t.type,t.vote_count,ether_stored_title_rank(` + queryArg + `,t.type,CAST(t.year AS INTEGER),CAST(t.popularity AS DOUBLE PRECISION),CAST(t.vote_count AS INTEGER),
				CASE WHEN f.collection_id IS NOT NULL THEN COALESCE(NULLIF(t.collection_name,''),f.name) ELSE '' END,
				` + names + `, CAST(? AS INTEGER)) AS rank_data
			FROM found JOIN catalog_titles t ON t.key=found.key` + joinNames + `
			LEFT JOIN catalog_franchises f ON f.collection_id=t.collection_id AND t.type='movie' AND f.member_count>=2
			WHERE t.adult=0 AND ` + searchWithoutAlias("t.key") + `
		), decoded AS MATERIALIZED (
			SELECT key,type,vote_count,CAST(` + rankData + `->>0 AS DOUBLE PRECISION) AS native_score,
				CAST(` + rankData + `->>1 AS DOUBLE PRECISION) AS relaxed_score,CAST(` + rankData + `->>2 AS INTEGER) AS name_rank,
				CAST(` + rankData + `->>3 AS INTEGER) AS child_match,CAST(` + rankData + `->>4 AS DOUBLE PRECISION) AS primary_name,
				CAST(` + rankData + `->>5 AS INTEGER) AS begins,CAST(` + rankData + `->>6 AS DOUBLE PRECISION) AS substring_score FROM scores
		), coverage AS (
			SELECT MAX(CASE WHEN child_match=0 THEN native_score ELSE 0 END) AS strict_root,
				MAX(CASE WHEN child_match<>1 AND name_rank>0 AND (native_score>0 OR child_match=2) THEN 1 ELSE 0 END) AS named,
				MAX(CASE WHEN primary_name>=0.96 THEN vote_count ELSE 0 END) AS exact_votes,
				MAX(CASE WHEN primary_name>=0.96 THEN native_score ELSE 0 END) AS exact_score
			FROM decoded
		), scored AS (
			SELECT key,name_rank,child_match,coverage.named,
				CASE WHEN child_match>0 THEN native_score
					WHEN native_score>0 AND begins<>0 AND exact_score>native_score
						AND vote_count>=1000 AND vote_count>=10*exact_votes THEN exact_score+0.001+native_score*0.001
					WHEN native_score>0 THEN native_score
					WHEN strict_root=0 AND relaxed_score>0 THEN relaxed_score
					ELSE substring_score END AS score
			FROM decoded CROSS JOIN coverage
			WHERE (type IN ('season','episode') AND child_match>0) OR type IN ('movie','show')
		)
		SELECT key,CAST(name_rank AS INTEGER) AS name_rank,score FROM scored
		WHERE (child_match=0 AND score>0) OR child_match=2 OR (child_match=1 AND named=0)`,
		args: args,
	}, nil
}

// Compound recognition can use a bounded prefix of exact name keys without
// transferring the lexicon rows used to score them.
func (c *Catalog) readStoredLexemeRanks(ctx context.Context, query string, types []core.MediaType, minimum core.TitleNameRank, limit int) ([]core.TitleSearchKey, error) {
	source, err := c.storedLexemeRanks(ctx, query, types)
	if err != nil || source.sql == "" {
		return nil, err
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), "SELECT key,name_rank,score FROM ("+source.sql+
		") matches WHERE name_rank>=? ORDER BY name_rank DESC,score DESC,key LIMIT ?", append(source.args, int(minimum), limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []core.TitleSearchKey
	for rows.Next() {
		var hit core.TitleSearchKey
		if err := rows.Scan(&hit.Key, &hit.NameRank, &hit.Score); err != nil {
			return nil, err
		}
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}

// A show-only Vela search can match the exact name of one of its episodes.
// Compile the episode's own admission first. The resulting parent keys then
// pass the ordinary show admission alongside matching show names.
func (c *Catalog) episodeParentSearchRanks(ctx context.Context, query string, filters []core.Filter) (storedLexemeRankSource, error) {
	var episodeFilters []core.Filter
	for _, filter := range filters {
		if filter.Type == core.TypeShow {
			filter.Type = core.TypeEpisode
			episodeFilters = append(episodeFilters, filter)
		}
	}
	if len(episodeFilters) == 0 {
		return storedLexemeRankSource{}, nil
	}
	source, err := c.storedLexemeRanks(ctx, query, []core.MediaType{core.TypeEpisode})
	if err != nil || source.sql == "" {
		return source, err
	}
	where, args, err := c.searchRootAdmission(ctx, episodeFilters)
	if err != nil {
		return storedLexemeRankSource{}, err
	}
	source.sql = "SELECT DISTINCT t.show_key AS key,r.name_rank,CAST(1 AS DOUBLE PRECISION) AS score FROM (" +
		source.sql + ") r JOIN catalog_titles t ON t.key=r.key WHERE t.show_key<>0 AND r.name_rank=" +
		fmt.Sprint(ExactTitleName) + " AND " + where
	source.args = append(source.args, args...)
	return source, nil
}
