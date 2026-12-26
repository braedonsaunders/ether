package pluginitems

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"modernc.org/sqlite"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_plugin_title_score", 4, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		title, _ := args[0].(string)
		sortTitle, _ := args[1].(string)
		query, _ := args[2].(string)
		popularity, _ := args[3].(float64)
		score, _ := preparedTitleQuery.Get(query).score(title, sortTitle, popularity)
		return score, nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("ether_plugin_popularity", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		values, _ := args[0].(string)
		return storedPopularity(values), nil
	})
}

var preparedTitleQuery = core.LastValue[titleQuery]{Make: newTitleQuery}

// titleQuery is a query as TitleSearchScore compares it.
type titleQuery struct {
	text, sort string
	words      []string
	phrase     string // the words between spaces
}

func newTitleQuery(query string) titleQuery {
	words := core.FoldSearchWords(query)
	return titleQuery{text: core.FoldSearchText(query), sort: core.TitleSortKey(query), words: words, phrase: " " + strings.Join(words, " ") + " "}
}

// TitleSearchScore is the common stored and live plugin title relevance
// before any release-type or person expansion preference.
func TitleSearchScore(title, sortTitle, query string, popularity float64) (score float64, exact bool) {
	return newTitleQuery(query).score(title, sortTitle, popularity)
}

func (q titleQuery) score(title, sortTitle string, popularity float64) (score float64, exact bool) {
	text, sort := core.FoldSearchText(title), core.EffectiveSortTitle(title, sortTitle)
	switch {
	case q.text != "" && (text == q.text || (q.sort != "" && sort == q.sort)):
		score, exact = 1, true
	case q.text != "" && (strings.HasPrefix(text, q.text) || (q.sort != "" && strings.HasPrefix(sort, q.sort))):
		score = titleStartScore
	default:
		words := core.FoldSearchWords(title)
		switch {
		case len(q.words) > 1 && strings.Contains(" "+strings.Join(words, " ")+" ", q.phrase):
			score = 0.89
		case len(q.words) > 0 && !slices.ContainsFunc(q.words, func(term string) bool {
			return !slices.ContainsFunc(words, func(word string) bool { return strings.HasPrefix(word, term) })
		}):
			score = 0.85
		case len(q.words) > 1:
			score = 0.35
		default:
			score = 0.60
		}
	}
	if popularity > 0 {
		score += popularityScore(popularity)
	}
	return score, exact
}

// titleStartScore is the best score of a name that isn't the query.
const titleStartScore = 0.90

func popularityScore(popularity float64) float64 {
	return 0.08 * min(1, math.Log10(1+popularity)/6)
}

// storedPopularity is COALESCE(positiveRankField(popularity, fans, listeners),0)
// on SQLite, of the values as storedPopularityFields lists them: the first
// that is a number above zero, or the text of one.
func storedPopularity(values string) float64 {
	var stored []json.RawMessage
	if json.Unmarshal([]byte(values), &stored) != nil {
		return 0
	}
	for _, raw := range stored {
		text := string(raw)
		if text == "true" {
			text = "1"
		} else if text[0] == '"' && json.Unmarshal(raw, &text) != nil {
			continue
		}
		text = strings.Trim(text, " \t\r\n")
		if text == "" || text[0] != '-' && (text[0] < '0' || text[0] > '9') || !json.Valid([]byte(text)) {
			continue
		}
		value, err := strconv.ParseFloat(text, 64)
		if err != nil && raw[0] != '"' {
			// SQLite writes a number beyond a double as "Inf", which is no number.
			continue
		}
		if (err == nil || math.IsInf(value, 1)) && value > 0 {
			return value
		}
	}
	return 0
}

// SQLite finds the fields, so that names compare as in positiveRankField.
const storedPopularityFields = `json_extract(i.fields,'$."popularity"','$."fans"','$."listeners"')`

// StoredSearchRanks shares the FTS match and visibility policies with the
// regular plugin reader. It supplies only keys and ordering facts.
func (s *Service) StoredSearchRanks(ctx context.Context, q SearchQuery, policy TitleRankPolicy, resumable, global bool) (core.StoredPluginSearchRank, bool, error) {
	policy.TitleGenresIndexed, policy.GenresUnknown = s.titleGenresIndexed(ctx), s.genresUnknownIn(ctx, policy.Decl.Key)
	if q.CollectionID != 0 {
		return core.StoredPluginSearchRank{}, false, nil
	}
	if rank, ok, err := s.commonWordRanks(ctx, q, policy, resumable, global); err != nil || ok {
		return rank, true, err
	}
	tokens := tokenizeSearchQuery(q.Query)
	if len(tokens) == 0 {
		return core.StoredPluginSearchRank{}, true, nil
	}
	dialect := store.DialectOf(s.db)
	pg := dialect == store.Postgres
	sel, err := s.storedSearchSelection(ctx, q, tokens, pg)
	if err != nil || sel.empty {
		return core.StoredPluginSearchRank{}, true, err
	}
	key := pluginRatingKeySQL("i.seq")
	popularity := "CAST(COALESCE(" + positiveRankField(pg, []string{"popularity", "fans", "listeners"}, false) + ",0) AS DOUBLE PRECISION)"
	predicate, args := policy.predicate(dialect, key, popularity, positiveRankField(pg, policy.DurationFields(), true))
	if predicate == "0=1" {
		return core.StoredPluginSearchRank{}, true, nil
	}
	where := sel.where + " AND (" + predicate + ")"
	bind := append(sel.args, args...)
	if resumable {
		where += " AND EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=" + key + " AND w.view_offset_ns>0)"
		bind = append(bind, sel.viewerID)
	}
	bonus, bonusArgs := musicSearchBonusSQL(dialect, policy.MusicLevels)
	if pg {
		candidates := "SELECT " + key + " AS key,i.title,i.sort_title,i.year," + popularity + " AS popularity," +
			bonus + " AS music_bonus FROM " + sel.from + " WHERE " + where
		return postgresStoredSearchRanks(q, candidates, append(bonusArgs, bind...), global), true, nil
	}
	// Each step reads the columns of the one inside it, which LIMIT keeps
	// apart: a value that two others need is worked out once per item.
	score, bonusColumn := "base", ""
	if len(bonusArgs) > 0 {
		// An exact match is the only base score that can reach 1.
		score, bonusColumn = "(base+CASE WHEN base>=1 THEN bonus ELSE 0 END)", ","+bonus+" AS bonus"
	}
	if global {
		score = fmt.Sprintf("MIN(1,%s)*%v", score, core.PluginSearchDiscount)
	}
	pass := ""
	if bonusColumn != "" {
		pass = ",bonus"
	}
	return core.StoredPluginSearchRank{
		SQL: "SELECT key,ether_search_name_rank(?,title,year) AS name_rank," + score + " AS score,popularity FROM (" +
			"SELECT key,title,year,popularity" + pass + ",ether_plugin_title_score(title,sort_title,?,popularity) AS base FROM (" +
			"SELECT " + key + " AS key,i.title,i.sort_title,i.year,ether_plugin_popularity(" + storedPopularityFields + ") AS popularity" + bonusColumn +
			" FROM " + sel.from + " WHERE " + where + " LIMIT -1 OFFSET 0) LIMIT -1 OFFSET 0)",
		Args: append(append([]any{q.Query, q.Query}, bonusArgs...), bind...),
		CountSQL: "SELECT " + key + " AS key,ether_search_name_rank(?,i.title,i.year) AS name_rank,0.0 AS score,0.0 AS popularity FROM " +
			sel.from + " WHERE " + where,
		CountArgs: append([]any{q.Query}, bind...),
	}, true, nil
}

func musicSearchBonusSQL(dialect store.Dialect, levels map[core.MediaRole][]string) (string, []any) {
	var conditions []string
	var args []any
	if albums := levels[core.MediaRoleAlbum]; len(albums) > 0 {
		textValue := func(key string) string {
			if dialect == store.Postgres {
				return fmt.Sprintf("CASE WHEN jsonb_typeof(i.fields::jsonb -> '%s') = 'string' THEN i.fields::jsonb ->> '%s' END", key, key)
			}
			return fmt.Sprintf("CASE WHEN json_type(i.fields, '$.%s') = 'text' THEN json_extract(i.fields, '$.%s') END", key, key)
		}
		conditions = append(conditions, "WHEN i.level IN ("+store.Placeholders(len(albums))+") THEN CASE "+
			musicReleaseRankSQL(textValue, "i.title")+" WHEN 0 THEN 0.015 WHEN 1 THEN 0.006 ELSE 0 END")
		for _, level := range albums {
			args = append(args, level)
		}
	}
	if tracks := levels[core.MediaRoleTrack]; len(tracks) > 0 {
		conditions = append(conditions, "WHEN i.level IN ("+store.Placeholders(len(tracks))+") THEN 0.012")
		for _, level := range tracks {
			args = append(args, level)
		}
	}
	if len(conditions) == 0 {
		return "0.0", nil
	}
	return "CASE " + strings.Join(conditions, " ") + " ELSE 0.0 END", args
}
