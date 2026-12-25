package pluginitems

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A word this many items hold is read from the best item down.
const (
	commonWordItems = 5000
	commonWordRunes = 3
	// The items one statement judges, and the statements a word may take
	// before the whole list is read after all: few of the popular items hold
	// the word, or the viewer may see few of them.
	commonWordChunk  = 128
	commonWordChunks = 24
)

type searchRankRow struct {
	key               core.RatingKey
	name              int
	score, popularity float64
}

// commonWordRanks is StoredSearchRanks for q.Best results of a short word that
// very many items hold ("the"), without scoring each of them. It returns the
// best q.Best items and all whose name is the word; ok is false where the whole
// list has to be read.
//
// An item whose name isn't the word scores 0.90 at most, plus what its
// popularity adds, and equal scores go by popularity and key. So the library is
// read by popularity, most first, until q.Best items are found that no later
// one can pass. Each group of items is judged and scored by the statement that
// reads the whole list.
func (s *Service) commonWordRanks(ctx context.Context, q SearchQuery, policy TitleRankPolicy, resumable, global bool) (rank core.StoredPluginSearchRank, ok bool, err error) {
	words := core.FoldSearchWords(q.Query)
	if q.Best <= 0 || global || q.MemberRefs != nil || q.CollectionID != 0 || store.DialectOf(s.db) != store.SQLite ||
		len(words) != 1 || !store.IsASCII(words[0]) || utf8.RuneCountInString(words[0]) > commonWordRunes {
		return rank, false, nil
	}
	word, tokens := words[0], tokenizeSearchQuery(q.Query)
	if len(tokens) != 1 || tokens[0] != word {
		return rank, false, nil
	}
	if ready, err := s.catalogueApplied(ctx, titleRankPopularityMigration, titleRankPopularityVersion); err != nil || !ready {
		return rank, false, nil
	}
	reader := s.catalogueReader(ctx)
	var held int
	if err := reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM plugin_item_fts WHERE plugin_item_fts MATCH ? LIMIT ?)",
		buildSQLiteFTSMatch(tokens), commonWordItems).Scan(&held); err != nil || held < commonWordItems {
		return rank, false, err
	}

	named, err := s.wordNamedItems(ctx, q.LibraryID, word, core.TitleSortKey(q.Query))
	if err != nil {
		return rank, false, err
	}
	found := map[core.RatingKey]searchRankRow{}
	var best []searchRankRow // the items not named like the word, best first
	judge := func(refs []core.ItemRef) error {
		for chunk := range slices.Chunk(refs, commonWordChunk) {
			rows, err := s.judgeSearchItems(ctx, q, policy, resumable, chunk)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if _, had := found[row.key]; !had {
					found[row.key] = row
					if row.name == 0 {
						best = append(best, row)
					}
				}
			}
		}
		slices.SortFunc(best, func(a, b searchRankRow) int {
			return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(b.popularity, a.popularity), cmp.Compare(a.key, b.key))
		})
		return nil
	}
	if err := judge(named); err != nil {
		return rank, false, err
	}
	// complete reports whether an unread item of popularity next can't pass
	// the best ones. Items of one popularity are read in the order of keys.
	complete := func(next float64) bool {
		if len(best) < q.Best {
			return false
		}
		last := best[q.Best-1]
		bound := titleStartScore
		if next > 0 {
			bound += popularityScore(next)
		}
		return last.score > bound || last.score == bound && last.popularity >= next
	}
	done, err := s.walkByPopularity(ctx, q.LibraryID, judge, complete)
	if err != nil || !done {
		return rank, false, err
	}
	rows := make([][4]any, 0, len(found))
	for _, row := range found {
		rows = append(rows, [4]any{row.key, row.name, row.score, row.popularity})
	}
	raw, err := json.Marshal(rows)
	return core.StoredPluginSearchRank{
		SQL:  "SELECT value->>0 AS key,value->>1 AS name_rank,value->>2 AS score,CAST(value->>3 AS DOUBLE PRECISION) AS popularity FROM json_each(?)",
		Args: []any{string(raw)},
	}, true, err
}

// judgeSearchItems asks the search statement about these items alone.
func (s *Service) judgeSearchItems(ctx context.Context, q SearchQuery, policy TitleRankPolicy, resumable bool, refs []core.ItemRef) ([]searchRankRow, error) {
	q.MemberRefs, q.Best = refs, 0
	rank, _, err := s.StoredSearchRanks(ctx, q, policy, resumable, false)
	if err != nil || rank.SQL == "" {
		return nil, err
	}
	rows, err := store.QueryRead(ctx, s.catalogueReader(ctx), "SELECT key,name_rank,score,popularity FROM ("+rank.SQL+")", rank.Args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []searchRankRow
	for rows.Next() {
		var row searchRankRow
		if err := rows.Scan(&row.key, &row.name, &row.score, &row.popularity); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// wordNamedItems are the items of a library whose name may be word: its
// letters, in one or several words, after an article or not. One more word is
// allowed for what the full-text index takes for a word and a name does not.
// An item that sorts as word may be named so too.
func (s *Service) wordNamedItems(ctx context.Context, library core.LibraryID, word, sort string) ([]core.ItemRef, error) {
	phrases := map[int][]string{}
	for _, article := range []string{"", "the", "a", "an"} {
		for split := range 1 << (len(word) - 1) {
			parts := []string{}
			if article != "" {
				parts = append(parts, article)
			}
			from := 0
			for i := 1; i <= len(word); i++ {
				if i == len(word) || split&(1<<(i-1)) != 0 {
					parts = append(parts, word[from:i])
					from = i
				}
			}
			phrases[len(parts)] = append(phrases[len(parts)], `^ "`+strings.Join(parts, " ")+`"`)
		}
	}
	var arms []string
	var args []any
	for _, size := range slices.Sorted(maps.Keys(phrases)) {
		// The index keeps the words of each of its columns per item; the
		// title is the third, and a shorter one has a smaller first byte.
		arms = append(arms, "SELECT i.item_ref,i.title,0 FROM plugin_item_fts f CROSS JOIN plugin_item_fts_docsize d ON d.id=f.rowid CROSS JOIN plugin_items i ON i.seq=f.rowid"+
			" WHERE f.plugin_item_fts MATCH ? AND substr(d.sz,3,1)<=CAST(char(?) AS BLOB) AND i.library_id=?")
		args = append(args, "{title} : ("+strings.Join(phrases[size], " OR ")+")", size+1, int64(library))
	}
	arms = append(arms, "SELECT i.item_ref,i.title,1 FROM plugin_items i WHERE i.library_id=? AND i.sort_title=?")
	args = append(args, int64(library), sort)
	rows, err := store.QueryRead(ctx, s.catalogueReader(ctx), strings.Join(arms, " UNION "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []core.ItemRef
	for rows.Next() {
		var ref core.ItemRef
		var title string
		var sorts bool
		if err := rows.Scan(&ref, &title, &sorts); err != nil {
			return nil, err
		}
		// "The Wall" is one word more, too, and no name of "the".
		letters := 0
		for _, r := range norm.NFD.String(title) {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				letters++
			}
		}
		if sorts || letters <= len(word)+len("the") {
			refs = append(refs, ref)
		}
	}
	return refs, rows.Err()
}

// walkByPopularity hands a library's items to judge, most popular first and
// those of one popularity in the order of their keys, until complete says that
// the next popularity can add nothing. done is false after too many chunks.
func (s *Service) walkByPopularity(ctx context.Context, library core.LibraryID, judge func([]core.ItemRef) error, complete func(next float64) bool) (done bool, err error) {
	value, key := "("+titleRankPopularitySQL(false, "i.fields")+")", "("+pluginRatingKeySQL("i.seq")+")"
	from := "SELECT COALESCE(" + value + ",0)," + key + ",i.item_ref FROM plugin_items i INDEXED BY " + titleRankPopularityIndex(false) + " WHERE i.library_id=? AND "
	type item struct {
		popularity float64
		key        int64
		ref        core.ItemRef
	}
	chunks := 0
	read := func(where, order string, args ...any) ([]item, error) {
		chunks++
		rows, err := store.QueryRead(ctx, s.catalogueReader(ctx), from+where+" ORDER BY "+order+" LIMIT ?", append(append([]any{int64(library)}, args...), commonWordChunk)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var items []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.popularity, &it.key, &it.ref); err != nil {
				return nil, err
			}
			items = append(items, it)
		}
		return items, rows.Err()
	}
	hand := func(items []item) error {
		refs := make([]core.ItemRef, len(items))
		for i, it := range items {
			refs[i] = it.ref
		}
		return judge(refs)
	}
	// group reads the items of one popularity to their end, or until done.
	group := func(where string, popularity float64, args ...any) (done bool, err error) {
		after := int64(0)
		for !complete(popularity) {
			if chunks >= commonWordChunks {
				return false, errTooManyChunks
			}
			items, err := read(where+" AND "+key+">?", key, append(slices.Clone(args), after)...)
			if err != nil {
				return false, err
			}
			if err := hand(items); err != nil {
				return false, err
			}
			if len(items) < commonWordChunk {
				return false, nil
			}
			after = items[len(items)-1].key
		}
		return true, nil
	}
	finish := func(done bool, err error) (bool, error) {
		if err == errTooManyChunks {
			return false, nil
		}
		return done, err
	}
	next, within := math.MaxFloat64, "<=?"
	for {
		if complete(next) {
			return true, nil
		}
		if chunks >= commonWordChunks {
			return false, nil
		}
		items, err := read(value+within, value+" DESC", next)
		if err != nil {
			return false, err
		}
		if len(items) < commonWordChunk {
			if err := hand(items); err != nil {
				return false, err
			}
			break
		}
		last := items[len(items)-1].popularity
		if items[0].popularity == last {
			done, err := group(value+"=?", last, last)
			if err != nil || done {
				return finish(done, err)
			}
			next, within = last, "<?"
			continue
		}
		// More items of the last popularity may follow.
		whole := slices.IndexFunc(items, func(it item) bool { return it.popularity == last })
		if err := hand(items[:whole]); err != nil {
			return false, err
		}
		next, within = last, "<=?"
	}
	// The items without a popularity.
	if _, err := group(value+" IS NULL", 0); err != nil {
		return finish(false, err)
	}
	return true, nil
}

var errTooManyChunks = errors.New("pluginitems: too few of the popular items hold the word")
