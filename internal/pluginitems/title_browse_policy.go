package pluginitems

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plexmeta"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

type TitleRankPolicy struct {
	Viewer            libraryfilter.PluginTitlePolicy
	ViewerID          int64
	LibraryPolicy     *libraryfilter.Filter
	ScopePolicy       *libraryfilter.Filter
	CollectionID      int64
	Decl              plugins.MediaKindMeta
	LevelTypes        map[core.MediaType][]string
	MusicLevels       map[core.MediaRole][]string
	SearchFlatAudio   bool
	SearchFilter      *core.Filter
	SearchCredits     []core.CreditFilter
	SearchCollection  int64
	SearchSeason      *int
	SearchRegular     bool
	FirstChildLevels  []string
	SeasonLevels      []string
	MusicTrackLevels  []string
	ProbeGenreByItem  bool
	CollectionCard    bool
	IndexedGenreFacts bool
	// TitleGenresIndexed says plugin_title_genres holds every item's
	// genres (titleGenreBackfill); until then they are read from the fields.
	TitleGenresIndexed bool
	GenresUnknown      UnknownGenres
	SaferPlexRating    bool
}

// DurationFields returns the plugin fields used by title runtime projection.
func (p TitleRankPolicy) DurationFields() []string {
	var fields []string
	for _, f := range p.Decl.Fields {
		if f.Type == "duration" {
			fields = append(fields, f.Key)
		}
	}
	return append(fields, "duration", "runtime", "length")
}

// ProjectedListingVisibility builds a shared predicate for the ordered
// page and its count, using the identities exposed by each listing source.
func (s *Service) ProjectedListingVisibility(ctx context.Context, rank TitleRankPolicy, collection bool) (string, []any) {
	rank.IndexedGenreFacts = true
	dialect := store.DialectOf(s.db)
	isPG := dialect == store.Postgres
	// An upgrade fills the facts after the server listens. Apply the
	// equivalent projected policy until every fact is indexed.
	rank.IndexedGenreFacts, _ = s.catalogueApplied(ctx, projectedTextSeek, 1)
	rank.TitleGenresIndexed, rank.GenresUnknown = s.titleGenresIndexed(ctx), s.genresUnknownIn(ctx, rank.Decl.Key)
	// Use the collection-card level mapping for listings of non-video kinds.
	rank.CollectionCard = true
	key := memberKeySQL(collection)
	popularity := positiveRankField(isPG, []string{"popularity", "fans", "listeners"}, false)
	duration := positiveRankField(isPG, rank.DurationFields(), true)
	predicate, args := rank.predicate(dialect, key, popularity, duration)
	passive := rank
	passive.Viewer = libraryfilter.PluginTitlePolicy{}
	levels, bind := passive.predicate(dialect, key, popularity, duration)
	if predicate != "0=1" && predicate == levels && reflect.DeepEqual(args, bind) {
		// The store already selects these levels. Keep the trigger tallies
		// available when the viewer adds no further admission predicate.
		return "", nil
	}
	return predicate, args
}

func (p TitleRankPolicy) predicate(d store.Dialect, key, popularity, duration string) (string, []any) {
	viewer := p.Viewer
	extraGenres := extraTitleGenreFields(p.Decl)
	genreList := "SELECT g.genre AS value FROM plugin_title_genres g WHERE " + titleGenresOfItem(d)
	if !p.TitleGenresIndexed {
		genreList = projectedTextValues(d, titleGenreAliases)
	}
	if p.IndexedGenreFacts {
		var names []string
		for _, name := range projectedGenreFields(p.Decl) {
			names = append(names, sqlString(name))
		}
		genreList = "SELECT value FROM plugin_projected_text_facts g WHERE g.item_ref=i.item_ref AND g.field IN (" + strings.Join(names, ",") + ")"
	} else if len(extraGenres) > 0 {
		genreList += " UNION ALL " + projectedTextValues(d, extraGenres)
	}
	fields := libraryfilter.PluginTitleProjection{
		Key: key, Viewer: p.ViewerID,
		Numbers: map[string]string{
			"year": "i.year", "rating": "i.rating", "contentRating": "i.browse_display_level",
			"popularity": "COALESCE(" + popularity + ",0)", "runtime": "COALESCE(" + duration + ",0)",
		},
		Lists: map[string]string{
			"genre":  genreList,
			"studio": projectedTextValues(d, []string{"studio", "studios", "channel", "publisher", "author"}),
		},
	}
	fields.Numbers["year"] = projectedTitleYear(d)
	var common, groups []string
	var args []any
	if p.SearchFlatAudio {
		common = append(common, "i.playable<>0 AND i.unavailable=''")
	}
	if p.SearchFilter != nil {
		if where, bind := pluginTitleRequestPredicate(d, BrowseQuery{TitleFilter: p.SearchFilter, CollectionID: p.SearchCollection}, p.Decl, p.TitleGenresIndexed); where != "" {
			common = append(common, where)
			args = append(args, bind...)
		}
	}
	for _, credit := range p.SearchCredits {
		where, bind := pluginSearchCreditCondition(d, p.Decl, credit)
		if where == "0=1" {
			return where, nil
		}
		if where != "" {
			common = append(common, where)
			args = append(args, bind...)
		}
	}
	if viewer.RatingCap != "" {
		maxRank := int(contentrating.EnforceLevelOf(viewer.RatingCap))
		common = append(common, "i.rating_level>0 AND i.rating_level<=?")
		args = append(args, maxRank)
		if p.SaferPlexRating {
			overlay, bind := (plexmeta.RatingSQL{}).HideExceeding(key, maxRank)
			common = append(common, overlay)
			args = append(args, bind...)
		}
	}
	if viewer.RecordingViewer > 0 {
		common = append(common, shelfRecordingPredicate(key))
		args = append(args, viewer.RecordingViewer)
	}
	if len(viewer.HiddenKeys) > 0 {
		keys, _ := json.Marshal(viewer.HiddenKeys)
		excluded := "SELECT value FROM json_each(?)"
		if d == store.Postgres {
			excluded = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
		}
		common = append(common, key+" NOT IN ("+excluded+")")
		args = append(args, string(keys))
	}
	if len(viewer.BlockedGenres) > 0 {
		var match string
		var bind []any
		if p.IndexedGenreFacts {
			match, bind = store.FoldInSQL(d, "genres.value", foldProjectionValues(viewer.BlockedGenres))
			match = "EXISTS (SELECT 1 FROM (" + genreList + ") genres WHERE " + match + ")"
		} else {
			match, bind = titleGenrePredicate(d, p.TitleGenresIndexed, extraGenres, viewer.BlockedGenres, p.ProbeGenreByItem)
		}
		match, bind = orAncestor(match, bind, p.Decl)
		match = p.GenresUnknown.or(match)
		common = append(common, "NOT ("+match+")")
		args = append(args, bind...)
	}
	types := []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode}
	if p.CollectionCard {
		var additional []core.MediaType
		for typ := range p.LevelTypes {
			if !slices.Contains(types, typ) {
				additional = append(additional, typ)
			}
		}
		slices.Sort(additional)
		types = append(types, additional...)
	}
	for _, typ := range types {
		levels := p.LevelTypes[typ]
		if len(levels) == 0 {
			continue
		}
		share := viewer.Movie
		if typ != core.TypeMovie && !p.CollectionCard || typ == core.TypeShow || typ == core.TypeSeason || typ == core.TypeEpisode {
			share = viewer.Show
		}
		var group []string
		if !slices.Contains(levels, "") {
			group = append(group, "i.level IN ("+store.Placeholders(len(levels))+")")
			for _, level := range levels {
				args = append(args, level)
			}
		}
		season, positionArgs := p.searchSeasonPredicate(typ)
		if season != "" {
			group = append(group, season)
			args = append(args, positionArgs...)
		}
		rules, bind := viewer.Rules.ProjectedPluginShownSQL(typ, fields, d)
		if rules != "1=1" && viewer.AllowOwnerIncludes {
			rules = "(" + rules + " OR EXISTS (SELECT 1 FROM catalog_owner_includes oi WHERE oi.key=" + key + "))"
		}
		group = append(group, rules)
		args = append(args, bind...)
		if viewer.DigitalOnly && typ == core.TypeMovie {
			release := "(i.released>0 AND i.released<?)"
			args = append(args, viewer.ReleaseCutoff)
			if viewer.AllowUpcoming {
				release = "(" + release + " OR i.released>?)"
				args = append(args, viewer.Now)
			}
			group = append(group, release)
		}
		topKey := ""
		if typ == core.TypeSeason || typ == core.TypeEpisode {
			topKey = topItemKeySQL(key)
		}
		restrictions, bind := pluginSharePredicates(d, viewer, share, key, topKey)
		group = append(group, restrictions...)
		args = append(args, bind...)
		groups = append(groups, "("+strings.Join(group, " AND ")+")")
	}
	if len(groups) == 0 {
		return "0=1", nil
	}
	common = append(common, "("+strings.Join(groups, " OR ")+")")
	return strings.Join(common, " AND "), args
}

func (p TitleRankPolicy) searchSeasonPredicate(typ core.MediaType) (string, []any) {
	if p.SearchSeason == nil && !(p.SearchRegular && typ == core.TypeEpisode) {
		return "", nil
	}
	position, args := p.pluginSeasonPosition(typ)
	if p.SearchSeason == nil {
		return "(i.idx<=0 OR (" + position + ")<>0)", args
	}
	predicate := "(" + position + ")=?"
	if p.SearchRegular && typ == core.TypeEpisode && *p.SearchSeason == 0 {
		predicate = "i.idx<=0 AND " + predicate
	}
	return predicate, append(args, *p.SearchSeason)
}

func (p TitleRankPolicy) pluginSeasonPosition(typ core.MediaType) (string, []any) {
	position := "0"
	var args []any
	switch typ {
	case core.TypeSeason:
		position = "i.idx"
	case core.TypeEpisode:
		var branches []string
		in := func(column string, values []string) string {
			for _, value := range values {
				args = append(args, value)
			}
			return column + " IN (" + store.Placeholders(len(values)) + ")"
		}
		if len(p.FirstChildLevels) > 0 {
			branches = append(branches, "WHEN "+in("i.level", p.FirstChildLevels)+" THEN 1")
		}
		if tracks := p.MusicTrackLevels; len(tracks) > 0 {
			branches = append(branches, "WHEN "+in("i.level", tracks)+" THEN 0")
		}
		if seasons := p.SeasonLevels; len(seasons) > 0 {
			lookup := "(SELECT parent.idx FROM plugin_items parent WHERE parent.item_ref=i.parent_ref AND parent.parent_ref<>'' AND " +
				in("parent.level", seasons) + " LIMIT 1)"
			position = "COALESCE(" + lookup + ",0)"
		}
		if len(branches) > 0 {
			position = "CASE " + strings.Join(branches, " ") + " ELSE " + position + " END"
		}
	}
	return position, args
}

// topItemKeySQL is the key of the topmost stored item above i, as projected titles have
// it for their show, or key without one. The share's labels follow the show.
func topItemKeySQL(key string) string {
	return "COALESCE((SELECT COALESCE(" + pluginRatingKeySQL("p4.seq") + "," + pluginRatingKeySQL("p3.seq") + "," +
		pluginRatingKeySQL("p2.seq") + "," + pluginRatingKeySQL("p1.seq") + `) FROM plugin_items p1
		LEFT JOIN plugin_items p2 ON p2.item_ref=p1.parent_ref LEFT JOIN plugin_items p3 ON p3.item_ref=p2.parent_ref
		LEFT JOIN plugin_items p4 ON p4.item_ref=p3.parent_ref WHERE p1.item_ref=i.parent_ref),` + key + ")"
}

// pluginSharePredicates are the conditions of a share. topKey is the key of the item's
// show, or empty where it has none.
func pluginSharePredicates(d store.Dialect, viewer libraryfilter.PluginTitlePolicy, f core.Filter, key, topKey string) ([]string, []any) {
	var conds []string
	var args []any
	if f.MaxContentRating != "" {
		conds = append(conds, "i.rating_level>0 AND i.rating_level<=?")
		args = append(args, int(contentrating.EnforceLevelOf(f.MaxContentRating)))
	}
	if f.MinContentRating != "" {
		minimum := contentrating.EnforceLevelOf(f.MinContentRating)
		if minimum == contentrating.Unrated {
			conds = append(conds, "0=1")
		} else {
			conds = append(conds, "i.rating_level>=?")
			args = append(args, int(minimum))
		}
	}
	if len(f.ContentRatings) > 0 || len(f.ExcludeContentRatings) > 0 {
		conds = append(conds, projectedRatingText(d)+"<>'"+contentrating.UncertifiedAdult+"'")
	}
	for _, part := range []struct {
		values []string
		deny   bool
	}{
		{f.ContentRatings, false}, {f.ExcludeContentRatings, true},
	} {
		if len(part.values) == 0 {
			continue
		}
		match, bind := sharefilter.RatingsInSQL(projectedRating(d), "i.rating_level", part.values)
		if part.deny {
			match, bind = sharefilter.RatingsOutSQL(projectedRating(d), "i.rating_level", part.values)
			match = "NOT " + match
		}
		conds = append(conds, match)
		args = append(args, bind...)
	}
	// A plugin projection has no TMDB collection name. Plex labels can
	// still resolve through owner tags and shared owner collections.
	if viewer.UseOwnerTags {
		// A label counts on the title and on its show.
		label := func(labels []string, collections bool, match func(ownerKey string, keys []string) (string, []any)) {
			ownerKey, keys := key, []string{key}
			if topKey != "" {
				ownerKey, keys = "shown.top", append(keys, "shown.top")
			}
			if !collections {
				ownerKey = ""
			}
			cond, bind := match(ownerKey, keys)
			if topKey != "" {
				// The way up to the show is read once for an item, and only where a
				// plugin's title has the label at all.
				used, usedArgs := sharefilter.LabelUsedSQL(d, core.PluginKeyOffset, labels, collections)
				cond = "(SELECT " + cond + " FROM (SELECT CASE WHEN " + key + "<" + strconv.FormatInt(core.PluginKeyOffset, 10) + " OR " + used +
					" THEN " + topKey + " ELSE " + key + " END AS top LIMIT 1 OFFSET 0) shown)"
				bind = append(bind, usedArgs...)
			}
			conds, args = append(conds, cond), append(args, bind...)
		}
		for _, part := range []struct {
			values []string
			deny   bool
		}{
			{f.IncludeCollectionNames, false}, {f.ExcludeCollectionNames, true},
		} {
			if len(part.values) > 0 {
				label(part.values, viewer.UseOwnerCollectionLabels, func(ownerKey string, keys []string) (string, []any) {
					return sharefilter.CollectionLabelPredicateSQL(d, "''", ownerKey, part.values, part.deny, keys...)
				})
			}
		}
		for _, part := range []struct {
			values []string
			deny   bool
		}{
			{f.RequireViewerTags, false}, {f.ExcludeTags, true},
		} {
			if len(part.values) > 0 {
				label(part.values, false, func(_ string, keys []string) (string, []any) {
					match, bind := sharefilter.OwnerTagMatchSQL(keys, part.values)
					if part.deny {
						match = "NOT " + match
					}
					return match, bind
				})
			}
		}
	} else if len(f.RequireViewerTags)+len(f.ExcludeTags)+len(f.IncludeCollectionNames) > 0 {
		conds = append(conds, "0=1")
	}
	return conds, args
}

// projectedRating is ItemContentRating in SQL, in lower case.
func projectedRating(d store.Dialect) string { return "LOWER(" + projectedRatingText(d) + ")" }

func projectedRatingText(d store.Dialect) string {
	return "COALESCE(NULLIF(trim(" + projectedTextField(d, "contentRating") + "),''),NULLIF(trim(" + projectedTextField(d, "certification") + "),''),NULLIF(trim(" + projectedTextField(d, "mpaa") + "),''),'')"
}

func foldProjectionValues(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = strings.ToLower(strings.TrimSpace(v))
	}
	return out
}

func projectedTextField(d store.Dialect, field string) string {
	if d == store.Postgres {
		key := sqlString(field)
		return "CASE WHEN jsonb_typeof(i.fields::jsonb -> " + key + ")='string' THEN i.fields::jsonb ->> " + key + " END"
	}
	path := sqlString("$." + strconv.Quote(field))
	return "CASE WHEN json_type(i.fields," + path + ")='text' THEN json_extract(i.fields," + path + ") END"
}

func sqlString(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }

func projectedTextValues(d store.Dialect, fields []string) string {
	names := make([]string, 0, len(fields))
	for _, field := range fields {
		if !slices.Contains(names, sqlString(field)) {
			names = append(names, sqlString(field))
		}
	}
	keys := strings.Join(names, ",")
	if d == store.Postgres {
		return "SELECT trim(v#>>'{}') AS value FROM jsonb_each(i.fields::jsonb) f CROSS JOIN LATERAL jsonb_array_elements(CASE jsonb_typeof(f.value) WHEN 'array' THEN f.value WHEN 'string' THEN jsonb_build_array(f.value) ELSE '[]'::jsonb END) vals(v) WHERE f.key IN (" + keys + ") AND jsonb_typeof(v)='string' AND trim(v#>>'{}')<>''"
	}
	return "SELECT trim(v.value) AS value FROM json_each(i.fields) f CROSS JOIN json_each(CASE f.type WHEN 'array' THEN f.value WHEN 'text' THEN json_array(f.value) ELSE '[]' END) v WHERE f.key IN (" + keys + ") AND v.type='text' AND trim(v.value)<>''"
}

// CollectionCardRank applies a live browse policy to an indexed plugin item
// reference even when this viewer has no published shelf generation yet.
func (s *Service) CollectionCardRank(ctx context.Context, rank TitleRankPolicy) (string, []any, error) {
	d := store.DialectOf(s.db)
	rank.TitleGenresIndexed, rank.GenresUnknown = s.titleGenresIndexed(ctx), s.genresUnknownIn(ctx, rank.Decl.Key)
	rank.ProbeGenreByItem = true
	rank.CollectionCard = true
	predicate, args := rank.predicate(d, pluginRatingKeySQL("i.seq"),
		positiveRankField(d == store.Postgres, []string{"popularity", "fans", "listeners"}, false),
		positiveRankField(d == store.Postgres, rank.DurationFields(), true))
	return predicate, args, nil
}
