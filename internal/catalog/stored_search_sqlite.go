package catalog

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"slices"
	"strings"

	"modernc.org/sqlite"

	"github.com/braedonsaunders/ether/internal/core"
)

type sqliteLexemeSourceKey struct{}

type sqliteLexemeSource struct {
	sql  string
	args []any
}

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_stored_title_rank", 8, sqliteStoredTitleRank)
}

func sqliteStoredTitleRank(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	term, _ := args[0].(string)
	kind, _ := args[1].(string)
	year, _ := args[2].(int64)
	pop, _ := args[3].(float64)
	votes, _ := args[4].(int64)
	franchise, _ := args[5].(string)
	raw, _ := args[6].(string)
	scoped, _ := args[7].(int64)
	var rawNames []struct {
		Field int
		Name  string
	}
	if err := json.Unmarshal([]byte(raw), &rawNames); err != nil {
		return nil, err
	}
	lexeme := core.Title{Year: int(year), Popularity: pop, VoteCount: int(votes)}
	for _, item := range rawNames {
		switch item.Field {
		case 0:
			lexeme.Title = item.Name
		case 1:
			lexeme.OriginalTitle = item.Name
		case 2:
			lexeme.EnglishTitle = item.Name
		default:
			lexeme.AlternativeTitles = append(lexeme.AlternativeTitles, item.Name)
		}
	}
	names := searchNames(lexeme.Title, lexeme.OriginalTitle, lexeme.EnglishTitle, lexeme.AlternativeTitles)
	result := make([]float64, 7)
	match := TitleNameMatcher(term)
	nameRank := match(lexeme)
	result[2] = float64(nameRank)
	q := parseSearchQuery(term)
	if kind == string(core.TypeSeason) || kind == string(core.TypeEpisode) {
		contains := func(needle string) bool {
			needle = strings.ToLower(needle)
			return slices.ContainsFunc(names, func(name string) bool { return strings.Contains(strings.ToLower(name), needle) })
		}
		if contains(term) {
			result[3] = 2
		} else if nameRank != UnmatchedTitleName && slices.ContainsFunc(childSearchAnchors(q.words), contains) {
			result[3] = 1
		}
		result[0] = scoreSearchText(q, &lexeme)
		if nameRank == UnmatchedTitleName {
			result[0] *= searchChildDiscount
		}
	} else {
		q.literalSequels = true
		if q.yearless != nil {
			q.yearless.literalSequels = true
		}
		var scratch []int
		prior := popularityPrior(float64(float32(pop)), int(votes))
		nameScores := func(q searchQuery) (float64, float64) {
			var best, primary float64
			for i, name := range names[:min(len(names), searchMaxNames)] {
				words := searchWords(name)
				score := scoreName(q, words, &scratch)
				if score == 1 {
					result[2] = float64(ExactTitleName)
				}
				if i == 0 {
					primary = score
				} else {
					score = altNameScore(score)
				}
				best = max(best, score)
				if q.yearless != nil {
					if alternate := scoreName(*q.yearless, words, &scratch); alternate > 0 {
						if int(year) == q.year {
							alternate += 0.03
						} else {
							alternate -= 0.15
						}
						best = max(best, alternate)
					}
				}
			}
			if q.relaxed {
				best = min(best, searchRelaxedMax)
			} else if franchise != "" {
				score := scoreName(q, searchWords(franchiseSearchName(franchise)), &scratch)
				if score >= searchConfident {
					best = max(best, searchFranchiseScore-(1-min(score, 1))*0.1)
				} else if score >= 0.86 {
					best = max(best, score*0.97)
				}
			}
			if best > 0 {
				best += prior
			}
			return best, primary
		}
		result[0], result[4] = nameScores(q)
		if result[0] == 0 {
			if relaxed := q.relax(); relaxed != nil {
				result[1], _ = nameScores(*relaxed)
			}
		}
		content := 0
		for _, word := range q.words {
			if !isSearchFiller(word) {
				content++
			}
		}
		if content >= 2 && titleBegins(q, searchWords(names[0])) {
			result[5] = 1
		}
		if scoped != 0 && len(q.words) == 1 && slices.ContainsFunc(q.runes, isUnspacedSearchRune) &&
			slices.ContainsFunc(names, func(name string) bool {
				return slices.ContainsFunc(searchWords(name), func(word string) bool { return strings.Contains(word, q.join) })
			}) {
			result[6] = 0.50 + prior
		}
	}
	data, err := json.Marshal(result)
	return string(data), err
}

// sqliteStoredLexemeRanks supplies a relational rank source so the catalogue
// count and page see matching keys without returning the vocabulary rows to Go.
func sqliteStoredLexemeRanks(ctx context.Context, query string, types []core.MediaType) sqliteLexemeSource {
	scoped := core.ScopedSearch(ctx)
	source, args := storedLexemeSource(parseSearchQuery(query), types, scoped)
	if source == "" {
		return sqliteLexemeSource{}
	}
	args = append(args, strings.TrimSpace(query), flagInt(scoped))
	return sqliteLexemeSource{
		sql: `WITH found AS MATERIALIZED (` + source + `),
		scores AS MATERIALIZED (
			SELECT t.key,t.type,t.vote_count,ether_stored_title_rank(?,t.type,t.year,CAST(t.popularity AS REAL),t.vote_count,
				CASE WHEN f.member_count>=2 THEN COALESCE(NULLIF(t.collection_name,''),f.name) ELSE '' END,
				(SELECT json_group_array(json_object('Field',field,'Name',name)) FROM (
					SELECT n.field,n.name FROM catalog_search_lexemes n
					WHERE n.key=t.key AND n.field<4 ORDER BY n.field,n.id LIMIT 24
				) names), ?) AS rank_data
			FROM found JOIN catalog_titles t ON t.key=found.key
			LEFT JOIN catalog_franchises f ON f.collection_id=t.collection_id AND t.type='movie'
			WHERE t.adult=0 AND ` + searchWithoutAlias("t.key") + `
		), decoded AS MATERIALIZED (
			SELECT key,type,vote_count,rank_data->>0 AS native_score,rank_data->>1 AS relaxed_score,
				rank_data->>2 AS name_rank,rank_data->>3 AS child_match,rank_data->>4 AS primary_name,
				rank_data->>5 AS begins,rank_data->>6 AS substring_score FROM scores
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
	}
}
