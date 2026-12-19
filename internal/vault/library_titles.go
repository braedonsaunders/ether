package vault

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Keep episode coordinates even when a catalogue binding identifies the series.
// Unmatched descriptors without a parsed title retain their individual identity.
const titleKeyExpression = `(CASE
 WHEN @library_catalog_key<>0 THEN 'playable:' || CAST(@library_catalog_key AS TEXT)
 WHEN @catalog_key<>0 THEN 'catalog:' || CAST(@catalog_key AS TEXT)
 WHEN @tmdb<>0 THEN 'tmdb:' || CAST(@tmdb AS TEXT)
 WHEN @tvdb<>0 THEN 'tvdb:' || CAST(@tvdb AS TEXT)
 WHEN @imdb<>'' THEN 'imdb:' || @imdb
 WHEN @title_key<>'' THEN 'name:' || @title_key || ':' || CAST(@year AS TEXT)
 ELSE 'release:' || @key END
 || CASE WHEN @library_catalog_key<>0 THEN '' ELSE ':' || CAST(@season AS TEXT) || ':' || CAST(@episode AS TEXT) END)`

var libraryTitleKey = strings.ReplaceAll(titleKeyExpression, "@", "")

func init() {
	sql := `
ALTER TABLE vault_releases ADD COLUMN library_catalog_key BIGINT NOT NULL DEFAULT 0;
ALTER TABLE vault_releases ADD COLUMN library_name TEXT NOT NULL DEFAULT '';
CREATE INDEX vault_library_title ON vault_releases(` + libraryTitleKey + `, last_used, key) WHERE dead=0;
CREATE INDEX vault_library_members ON vault_releases(` + libraryTitleKey + `, key) WHERE dead=0;
`
	for _, sortBy := range []ListSort{SortLastUsed, SortName, SortKind, SortSize, SortAdded, SortUses, SortHealth} {
		order := libraryOrder(sortBy)
		sql += "CREATE INDEX vault_library_order_" + strings.ToLower(string(sortBy)) +
			" ON vault_releases((" + order + "), " + libraryTitleKey + ") WHERE dead=0;\n"
	}
	store.Register("vault", 11, sql)
	store.Register("vault", 19, "SELECT 1;")
	store.RegisterDialect("vault", 19, store.Postgres, postgresLibraryOrderIndexes())
}

func postgresLibraryOrderIndexes() string {
	var sql strings.Builder
	for _, sortBy := range []ListSort{SortLastUsed, SortKind, SortSize, SortAdded, SortUses, SortHealth} {
		index := "vault_library_order_" + strings.ToLower(string(sortBy))
		// The first column is NOT NULL. Distinguish the grouped and release
		// pathkeys so a release page cannot choose a grouped prefix scan
		// followed by an incremental sort on the release key.
		sql.WriteString("DROP INDEX " + index + ";\n")
		sql.WriteString("CREATE INDEX " + index + " ON vault_releases((" +
			libraryOrder(sortBy) + ") NULLS FIRST, " + libraryTitleKey + ") WHERE dead=0;\n")
	}
	return sql.String()
}

// SetLibraryTitle records a verified playable identity without changing the
// release's search binding, file selection, or episode pack metadata.
func (v *library) SetLibraryTitle(ctx context.Context, k Key, title core.RatingKey, name string) error {
	_, err := v.DB.ExecContext(ctx, `UPDATE vault_releases SET library_catalog_key=?,library_name=?
WHERE key=? AND dead=0 AND owner_match=0 AND (library_catalog_key=0 OR library_catalog_key=?)`, title, name, k, title)
	return err
}

func libraryOrder(sortBy ListSort) string {
	switch sortBy {
	case SortName:
		return "CASE WHEN library_name<>'' THEN lower(library_name) WHEN title_key='' THEN name_sort ELSE title_key END"
	case SortKind:
		return "kind"
	case SortSize:
		return "size"
	case SortAdded:
		return "added"
	case SortUses:
		return "uses"
	case SortHealth:
		return "health"
	default:
		return "last_used"
	}
}

func libraryFilters(q ListQuery) (string, []any) {
	where := "dead=0"
	var args []any
	if q.Kind != "" {
		where += " AND kind=?"
		args = append(args, q.Kind)
	}
	if q.Health != nil {
		where += " AND health=?"
		args = append(args, *q.Health)
	}
	return where, args
}

// ListLibraryTitles returns one matching representative per title using an
// indexed lookup for the best release in the same group. The cursor uses the
// display order and title identity, so sibling releases never occupy page slots.
func (v *library) ListLibraryTitles(ctx context.Context, q ListQuery) (ListPageResult, error) {
	sortBy, cur, limit, err := parseListPageParams(q)
	if err != nil {
		return ListPageResult{}, err
	}
	if strings.TrimSpace(q.Q) != "" {
		return v.listLibrarySearch(ctx, q, sortBy, cur, limit)
	}
	if sortBy == SortLastUsed && q.Kind == "" && q.Health == nil {
		return v.listRecentLibraryTitles(ctx, cur, q.Desc, limit)
	}
	if sortBy == SortSource {
		return v.listLibraryBySource(ctx, q, cur, limit)
	}
	order := libraryOrder(sortBy)
	where, filterArgs := libraryFilters(q)
	dir, cmp := "ASC", ">"
	if q.Desc {
		dir, cmp = "DESC", "<"
	}
	groupOrder := dir
	if store.DialectOf(v.DB) == store.Postgres && sortBy != SortName {
		groupOrder = "ASC NULLS FIRST"
		if q.Desc {
			groupOrder = "DESC NULLS LAST"
		}
	}
	groupAlias := "title_group"
	cursor, cursorArgs := libraryTitleCursor(cur, sortBy, cmp)
	args := append(append([]any{}, filterArgs...), filterArgs...)
	args = append(args, cursorArgs...)
	args = append(args, limit+1)
	query := "SELECT " + columns + ", title_group, sort_value, library_name FROM (SELECT " + columns + ", library_name, " +
		libraryTitleKey + " AS " + groupAlias + ", " + order + " AS sort_value FROM vault_releases outer_release WHERE " +
		where + " AND key=(SELECT key FROM vault_releases WHERE " + where + " AND " + libraryTitleKey +
		"=" + strings.ReplaceAll(titleKeyExpression, "@", "outer_release.") + " ORDER BY " + order + " " + dir + ", key " + dir + " LIMIT 1)) grouped" +
		" WHERE 1=1" + cursor + " ORDER BY sort_value " + groupOrder + ", title_group " + dir + " LIMIT ?"
	return v.queryLibraryTitles(ctx, q, sortBy, limit, query, args...)
}

func libraryTitleCursor(cur *listCursor, sortBy ListSort, cmp string) (string, []any) {
	if cur == nil {
		return "", nil
	}
	var value any = cur.Str
	switch sortBy {
	case SortLastUsed, SortAdded, SortSize, SortUses, SortHealth:
		value = cur.Int
	}
	return " AND (sort_value,title_group) " + cmp + " (?,?)", []any{value, cur.Key}
}

func (v *library) queryLibraryTitles(ctx context.Context, q ListQuery, sortBy ListSort, limit int, query string, args ...any) (ListPageResult, error) {
	rows, err := v.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return ListPageResult{}, err
	}
	defer rows.Close()
	var result ListPageResult
	var next listCursor
	for rows.Next() {
		if len(result.Entries) == limit {
			result.NextCursor, err = encodeListCursor(next)
			break
		}
		var group Key
		var value, titleName string
		entry, scanErr := scanEntry(rows, &group, &value, &titleName)
		if scanErr != nil {
			return ListPageResult{}, scanErr
		}
		entry.LibraryTitle = string(group)
		entry.LibraryName = titleName
		result.Entries = append(result.Entries, entry)
		next = listCursor{Sort: sortBy, Desc: q.Desc, Key: group, Str: value}
		next.Int, _ = strconv.ParseInt(value, 10, 64)
	}
	if err != nil {
		return ListPageResult{}, err
	}
	return result, rows.Err()
}

func (v *library) listRecentLibraryTitles(ctx context.Context, cur *listCursor, desc bool, limit int) (ListPageResult, error) {
	dir, cmp := "ASC", ">"
	if desc {
		dir, cmp = "DESC", "<"
	}
	var where string
	var args []any
	if cur != nil {
		where = "WHERE (last_used,title_key) " + cmp + " (?,?) "
		args = append(args, cur.Int, cur.Key)
	}
	releaseColumns := "r." + strings.ReplaceAll(columns, ",", ",r.")
	query := "SELECT " + releaseColumns + ",t.title_key,t.last_used,r.library_name FROM (" +
		"SELECT title_key,last_used,latest_release FROM vault_library_counts " + where +
		"ORDER BY last_used " + dir + ",title_key " + dir + " LIMIT ?) t " +
		"JOIN vault_releases r ON r.key=t.latest_release WHERE r.dead=0 " +
		"ORDER BY t.last_used " + dir + ",t.title_key " + dir
	rows, err := v.DB.QueryContext(ctx, query, append(args, limit+1)...)
	if err != nil {
		return ListPageResult{}, err
	}
	defer rows.Close()
	var result ListPageResult
	var next listCursor
	for rows.Next() {
		if len(result.Entries) == limit {
			result.NextCursor, err = encodeListCursor(next)
			break
		}
		var group Key
		var used int64
		var name string
		entry, scanErr := scanEntry(rows, &group, &used, &name)
		if scanErr != nil {
			return ListPageResult{}, scanErr
		}
		entry.LibraryTitle, entry.LibraryName = string(group), name
		result.Entries = append(result.Entries, entry)
		next = listCursor{Sort: SortLastUsed, Desc: desc, Key: group, Int: used}
	}
	if err != nil {
		return ListPageResult{}, err
	}
	if err := rows.Err(); err != nil {
		return ListPageResult{}, err
	}
	return result, nil
}

func (v *library) ListLibraryReleases(ctx context.Context, title, cursor string, limit int) (ListPageResult, error) {
	entries, err := v.entries(ctx, "dead=0 AND "+libraryTitleKey+"=? AND key>? ORDER BY key LIMIT ?", title, cursor, limit+1)
	if err != nil {
		return ListPageResult{}, err
	}
	result := ListPageResult{Entries: entries}
	if len(entries) > limit {
		result.NextCursor = string(entries[limit-1].Key)
		result.Entries = entries[:limit]
	}
	return result, nil
}
