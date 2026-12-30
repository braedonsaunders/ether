package catalog

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// AllowsLocalTitleRanks reports whether catalogue rules can use the complete
// admitted local membership ordered by the persisted title key.
func (c *Catalog) AllowsLocalTitleRanks(ctx context.Context, f core.Filter, viewer int64) bool {
	if localLibrarySource(f) == "" || !c.libraryViewerPolicy(ctx, f, viewer, false).Passive() {
		return false
	}
	if len(f.ExtraRules) == 0 && (f.ExtraFallback == "" || f.ExtraFallback == "show") {
		return true
	}
	extra, err := c.compileLibraryRulesModeForViewer(ctx, f.ExtraRules, f.ExtraFallback, false, viewer)
	return err == nil && c.libraryBrowsePolicy(ctx, f, extra).Passive()
}

// CachedAdmittedLocalTitles hydrates catalogue keys already selected by local
// membership and policy. A matched file supplies release admission; cached
// titles still go through the adult and season checks.
func (c *Catalog) CachedAdmittedLocalTitles(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	return c.cachedProjectedTitles(ctx, keys, func(t *core.Title) bool { return c.visibleLocalTitle(ctx, t) })
}

// LocalLibraryTitles checks local membership and browse policy for a set of
// keys, then hydrates the admitted keys from title snapshots.
func (c *Catalog) LocalLibraryTitles(ctx context.Context, f core.Filter, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	if len(keys) == 0 || localLibrarySource(f) == "" {
		return map[core.RatingKey]core.Title{}, nil
	}
	if f.Type == core.TypeMovie || f.Type == core.TypeShow {
		// Every page asks this for all its titles, and an own folder mostly
		// holds none of them. The members answer from their key alone; only
		// theirs are read from the catalogue.
		where, args := c.keyMembership("key", false, keys)
		members, err := querySourceMembers(ctx, c.metadataReader(ctx), `SELECT key,source_id FROM libraries_catalogue_members WHERE source_id=? AND `+where,
			append([]any{localLibrarySource(f)}, args...)...)
		if err != nil {
			return nil, err
		}
		if keys = keys[:0:0]; len(members) == 0 {
			return map[core.RatingKey]core.Title{}, nil
		}
		for _, member := range members {
			keys = append(keys, member.key)
		}
	}
	f.IncludeKeys = keys
	// Not viewerPaging: a file that is here opens for a viewer with a list of libraries
	// also while its details are missing and a rule cannot judge it. A page leaves it out.
	matched, err := c.matchTitleKeys(ctx, c.metadataReader(ctx), c.viewerScope(ctx, f))
	if err != nil {
		return nil, err
	}
	admitted := make([]core.RatingKey, 0, len(matched))
	for key := range matched {
		admitted = append(admitted, key)
	}
	return c.CachedAdmittedLocalTitles(ctx, admitted)
}

// LocalSearchMemberships finds local matches in the bounded title search
// window. The caller must apply each library's viewer policy before exposing
// the titles. Membership probes use the key-first partial index from localmedia.
func (c *Catalog) LocalSearchMemberships(ctx context.Context, query string, sources []string, limit int) (map[string]map[core.RatingKey]float64, error) {
	return c.localSearchMemberships(ctx, query, sources, limit, false)
}

// LocalMovieSearchMemberships adds stored ID matches and the trailing-year
// retry for Vela's movie search. Neither path needs a provider lookup.
func (c *Catalog) LocalMovieSearchMemberships(ctx context.Context, query string, sources []string, limit int) (map[string]map[core.RatingKey]float64, error) {
	return c.localSearchMemberships(ctx, query, sources, limit, true)
}

func (c *Catalog) localSearchMemberships(ctx context.Context, query string, sources []string, limit int, movieOnly bool) (map[string]map[core.RatingKey]float64, error) {
	if len(sources) == 0 || limit <= 0 || strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if movieOnly {
		id := parseSearchTitleID(query)
		if id.valid() || id.rejectedLink {
			source, value := "", ""
			switch {
			case id.imdb != "":
				source, value = "imdb", id.imdb
			case id.tmdb != 0 && id.typ != core.TypeShow:
				source, value = "tmdb", strconv.FormatInt(id.tmdb, 10)
			default:
				return nil, nil
			}
			keys, err := c.KeysByProviderID(ctx, source, value, []core.MediaType{core.TypeMovie})
			if err != nil {
				return nil, err
			}
			scores := make(map[core.RatingKey]float64, len(keys))
			for _, key := range keys {
				scores[key] = 1
			}
			return c.localSearchKeyMemberships(ctx, sources, keys, scores)
		}
	}
	keys, scores, err := c.localSearchNameKeys(ctx, query, limit, movieOnly)
	if err != nil {
		return nil, err
	}
	hits, err := c.localSearchKeyMemberships(ctx, sources, keys, scores)
	if err != nil || len(hits) > 0 || !movieOnly {
		return hits, err
	}
	if title, year := searchTitleYear(query); year != 0 {
		keys, scores, err = c.localSearchNameKeys(ctx, title, limit, true)
		if err != nil {
			return nil, err
		}
		return c.localSearchKeyMemberships(ctx, sources, keys, scores)
	}
	return hits, nil
}

// localSourceFew is how many own titles are read by their keys to see whether
// one of them has the name. More are looked up from the matches of the whole
// catalogue.
const localSourceFew = 2000

// LocalSourcesNamed returns those of sources, libraries of own files, that hold
// a title a browse of the library with this query would list. A search asks it
// once and leaves the other libraries out, so an own folder with a few films
// costs nothing on a large catalogue.
func (c *Catalog) LocalSourcesNamed(ctx context.Context, sources []string, query string) (map[string]bool, error) {
	named := make(map[string]bool)
	if len(sources) == 0 || query == "" {
		return named, nil
	}
	reader := c.metadataReader(ctx)
	sourceArgs := make([]any, len(sources))
	for i, source := range sources {
		sourceArgs[i] = source
	}
	in := "source_id IN (" + placeholders(len(sources)) + ")"
	members, err := querySourceMembers(ctx, reader, `SELECT key,source_id FROM libraries_catalogue_members WHERE `+in+` LIMIT ?`,
		append(slices.Clone(sourceArgs), localSourceFew+1)...)
	if err != nil || len(members) == 0 {
		return named, err
	}
	dialect, folded := store.DialectOf(c.db), c.pgSearchReady.Load()
	if len(members) > localSourceFew {
		match, args := c.titleMatch("t.", query)
		rows, err := querySourceMembers(ctx, reader, `SELECT DISTINCT 0,m.source_id FROM catalog_titles t
			JOIN libraries_catalogue_members m ON m.key=t.key WHERE m.`+in+` AND `+match, append(sourceArgs, args...)...)
		for _, row := range rows {
			named[row.source] = true
		}
		return named, err
	}
	keys := make([]core.RatingKey, len(members))
	for i, member := range members {
		keys[i] = member.key
	}
	where, args := c.keyMembership("t.key", false, uniqueRatingKeys(keys))
	match, matchArgs := titleMatchRow(dialect, "t.", query, folded)
	rows, err := querySourceMembers(ctx, reader, `SELECT t.key,'' FROM catalog_titles t WHERE `+where+` AND `+match, append(args, matchArgs...)...)
	if err != nil {
		return nil, err
	}
	hits := make(map[core.RatingKey]bool, len(rows))
	for _, row := range rows {
		hits[row.key] = true
	}
	for _, member := range members {
		if hits[member.key] {
			named[member.source] = true
		}
	}
	return named, nil
}

type sourceMember struct {
	key    core.RatingKey
	source string
}

func querySourceMembers(ctx context.Context, reader Queryer, query string, args ...any) ([]sourceMember, error) {
	rows, err := reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceMember
	for rows.Next() {
		var member sourceMember
		if err := rows.Scan(&member.key, &member.source); err != nil {
			return nil, err
		}
		out = append(out, member)
	}
	return out, rows.Err()
}

func (c *Catalog) localSearchNameKeys(ctx context.Context, query string, limit int, movieOnly bool) ([]core.RatingKey, map[core.RatingKey]float64, error) {
	sq := parseSearchQuery(query)
	var keys []core.RatingKey
	var scores map[core.RatingKey]float64
	if c.searchIndex(ctx, !noReadWait(ctx)) != nil {
		keys, scores, _ = c.searchKeys(sq, true, !movieOnly, limit, true)
	} else {
		// The normal cold-search fallback is shared across all libraries.
		types := "'movie','show'"
		if movieOnly {
			types = "'movie'"
		}
		items, err := c.searchLiteral(ctx, query, types, 0, limit*2, true, true, true, false, nil, false)
		if err != nil {
			return nil, nil, err
		}
		scores = make(map[core.RatingKey]float64, len(items))
		for i := range items {
			keys = append(keys, items[i].Key)
			scores[items[i].Key] = scoreSearchText(sq, &items[i])
		}
	}
	return keys, scores, nil
}

func (c *Catalog) localSearchKeyMemberships(ctx context.Context, sources []string, keys []core.RatingKey, scores map[core.RatingKey]float64) (map[string]map[core.RatingKey]float64, error) {
	out := make(map[string]map[core.RatingKey]float64)
	if len(keys) == 0 {
		return out, nil
	}
	membership, args := c.keyMembership("m.canonical_key", false, keys)
	for _, source := range sources {
		args = append(args, source)
	}
	rows, err := c.db.QueryContext(ctx, `SELECT m.canonical_key, m.source_id FROM libraries_search_local_titles m
		WHERE `+searchWithoutAlias("m.canonical_key")+` AND `+membership+`
		AND source_id IN (`+placeholders(len(sources))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var source string
		if err := rows.Scan(&key, &source); err != nil {
			return nil, err
		}
		if out[source] == nil {
			out[source] = make(map[core.RatingKey]float64)
		}
		out[source][key] = scores[key]
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// localSearchScope limits the release exemption to an explicitly scoped
// Local folders library. A stored catalogue row alone does not imply a file.
func localSearchScope(ctx context.Context) (core.Filter, bool) {
	f, ok := core.LibraryVisibilityScope(ctx)
	return f, ok && localLibrarySource(f) != ""
}

// filterLocalSearchTitles checks the bounded candidate window against the same
// SQL as browse, including the local child membership and library rules.
func (c *Catalog) filterLocalSearchTitles(ctx context.Context, f core.Filter, items []core.Title) ([]core.Title, error) {
	byType := make(map[core.MediaType][]core.RatingKey)
	for _, title := range items {
		byType[title.Type] = append(byType[title.Type], title.Key)
	}
	admitted := make(map[core.RatingKey]bool, len(items))
	for typ, keys := range byType {
		f.Type = typ
		f.IncludeKeys = keys
		matched, err := c.matchTitleKeys(ctx, c.metadataReader(ctx), c.viewerPaging(ctx, f))
		if err != nil {
			return nil, err
		}
		for key := range matched {
			admitted[key] = true
		}
	}
	return slices.DeleteFunc(items, func(t core.Title) bool { return !admitted[t.Key] }), nil
}
