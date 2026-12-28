package catalog

import (
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// childVisibilityConds matches the policy applied to a hydrated episode.
// An episode inherits its show's rating and keywords only when its own are absent.
func (c *Catalog) childVisibilityConds(p *core.Filter) ([]string, []any) {
	return c.childVisibilityCondsOn(p, episodeVisibilityCols)
}

// childCols names the episode facts childVisibilityConds reads: the stored
// episode (e) or a series' episode rating histogram (h). key is empty where
// per-episode rows are not at hand: the conditions then read as for an episode
// without a keyword, genre, tag or Plex rating of its own (episodesWithOwnFacts).
type childCols struct{ rating, rank, collection, key string }

var episodeVisibilityCols = childCols{rating: "e.content_rating", rank: "e.content_rating_rank", collection: "e.collection_name", key: "e.key"}

// histogramVisible reports whether childVisibilityConds needs only the
// facts a rating histogram row keeps.
func (c *Catalog) histogramVisible(p *core.Filter) bool {
	if p == nil {
		return true
	}
	if p.SaferPlexRating && c.saferRating != nil && p.MaxContentRating != "" {
		return false
	}
	// Explicit ratings also check each episode's uncertified-adult
	// keywords. The histogram has the rank, but no episode keyword rows.
	return len(p.ContentRatings) == 0 && len(p.ExcludeContentRatings) == 0 &&
		len(p.ExcludeKeys) == 0 && len(p.ExcludeGenres) == 0 && len(p.ExcludeKeywords) == 0 &&
		len(p.RequireViewerTags) == 0 && len(p.ExcludeTags) == 0 &&
		len(p.IncludeCollectionNames) == 0 && len(p.ExcludeCollectionNames) == 0
}

// episodesWithOwnFacts selects the keys of the episodes for which p can decide
// otherwise than a rating histogram row tells: those that have a keyword, genre, tag or
// Plex rating p asks for, and those p names. That an episode has genres says nothing:
// nearly all have those of their series. query is empty when p reads none of that.
func (c *Catalog) episodesWithOwnFacts(p *core.Filter) (query string, args []any) {
	if p == nil {
		return "", nil
	}
	var arms []string
	children := strconv.FormatInt(seasonKeyStart, 10)
	from := func(fact ownFact, matches string, values ...any) {
		arms, args = append(arms, "SELECT cv.key FROM "+fact.table+" cv WHERE cv.key>"+children+" AND "+matches), append(args, values...)
	}
	if len(p.ContentRatings)+len(p.ExcludeContentRatings) > 0 {
		from(ownFacts.keywords, "LOWER(cv.keyword) IN ("+strongAdultSQLList+","+leaningAdultSQLList+")")
	}
	for _, blocked := range childBlocks(p) {
		matches, values := blocked.matches(store.DialectOf(c.db))
		from(blocked.ownFact, matches, values...)
	}
	if tags := slices.Concat(p.RequireViewerTags, p.ExcludeTags, p.IncludeCollectionNames, p.ExcludeCollectionNames); len(tags) > 0 {
		values := make([]any, len(tags))
		for i, tag := range tags {
			values[i] = strings.ToLower(strings.TrimSpace(tag))
		}
		from(ownFacts.tags, "cv.tag IN ("+placeholders(len(tags))+")", values...)
	}
	if len(p.ExcludeKeys) > 0 {
		named, keys := c.keyMembership("key", false, p.ExcludeKeys)
		arms, args = append(arms, "SELECT key FROM catalog_titles WHERE "+named), append(args, keys...)
	}
	if p.SaferPlexRating && c.saferRating != nil && p.MaxContentRating != "" {
		exceeding, bounds := c.saferRating.ExceedingKeys(children, int(contentrating.EnforceLevelOf(p.MaxContentRating)))
		arms, args = append(arms, exceeding), append(args, bounds...)
	}
	return strings.Join(arms, " UNION ALL "), args
}

func (c *Catalog) childVisibilityCondsOn(p *core.Filter, e childCols) ([]string, []any) {
	if p == nil {
		return nil, nil
	}
	var conds []string
	var args []any
	if e.key != "" && len(p.ExcludeKeys) > 0 {
		cond, values := c.keyMembership(e.key, true, p.ExcludeKeys)
		conds = append(conds, cond)
		args = append(args, values...)
	}
	rank := "(CASE WHEN " + e.rating + "='' AND " + e.rank + "=0 THEN t.content_rating_rank ELSE " + e.rank + " END)"
	rating := "LOWER(TRIM(CASE WHEN " + e.rating + "='' THEN t.content_rating ELSE " + e.rating + " END))"
	// Catalogue rules apply to the parent show, not to episodes. Viewer
	// restrictions below still apply to the hydrated episode's own facts.
	if p.MaxContentRating != "" {
		level := contentrating.EnforceLevelOf(p.MaxContentRating)
		if level == contentrating.Unrated {
			conds = append(conds, "1=0")
		} else {
			conds = append(conds, rank+">0 AND "+rank+"<=?")
			args = append(args, int(level))
			if e.key != "" && p.SaferPlexRating && c.saferRating != nil {
				overlaySQL, overlayArgs := c.saferRating.HideExceeding(e.key, int(level))
				conds = append(conds, overlaySQL)
				args = append(args, overlayArgs...)
			}
		}
	}
	if p.MinContentRating != "" {
		level := contentrating.EnforceLevelOf(p.MinContentRating)
		if level == contentrating.Unrated {
			conds = append(conds, "1=0")
		} else {
			conds = append(conds, rank+">0 AND "+rank+">=?")
			args = append(args, int(level))
		}
	}
	if len(p.ContentRatings) > 0 || len(p.ExcludeContentRatings) > 0 {
		conds = append(conds, sqlBlockUncertifiedAdult("t"))
		if e.key == "e.key" || e.key == "s.key" {
			conds = append(conds, sqlBlockUncertifiedAdult(strings.TrimSuffix(e.key, ".key")))
		} else if e.key == "" {
			// The rank says "uncertified adult" for both columns (titleRatingRank).
			conds = append(conds, e.rank+"<>"+strconv.Itoa(uncertifiedAdultRank))
		}
	}
	if len(p.ContentRatings) > 0 {
		sql, vals := sharefilter.RatingsInSQL(rating, rank, p.ContentRatings)
		conds = append(conds, sql)
		args = append(args, vals...)
	}
	if len(p.ExcludeContentRatings) > 0 {
		// A rating without a level takes the series' level here, as the title
		// read by key does, and in no list of what is let in.
		inherited := "(CASE WHEN " + e.rank + "=0 THEN t.content_rating_rank ELSE " + e.rank + " END)"
		sql, vals := sharefilter.RatingsOutSQL(rating, inherited, p.ExcludeContentRatings)
		conds = append(conds, "NOT "+sql)
		args = append(args, vals...)
	}
	keySQL := ""
	if c.ownerCollectionLabels {
		keySQL = "t.key"
	}
	tagConds, tagArgs := safetyTagConds(*p, "t.key", e.key)
	conds = append(conds, tagConds...)
	args = append(args, tagArgs...)
	tagKeys := []string{"t.key"}
	if e.key != "" {
		tagKeys = append(tagKeys, e.key)
	}
	labelConds, labelArgs := c.collectionLabelConds(*p, e.collection, keySQL, tagKeys...)
	conds = append(conds, labelConds...)
	args = append(args, labelArgs...)
	for _, blocked := range childBlocks(p) {
		if e.key == "" {
			break
		}
		matches, values := blocked.matches(store.DialectOf(c.db))
		conds = append(conds, "NOT EXISTS (SELECT 1 FROM "+blocked.table+" cv WHERE cv.key="+e.key+" AND "+matches+" LIMIT 1 OFFSET 0)")
		args = append(args, values...)
	}
	return conds, args
}

// ownFact is a table in which an episode can have rows of its own that a viewer's rules
// read, and the column of what they read.
type ownFact struct{ table, column string }

// ownFacts are all of them. Besides these a rule reads an episode's rating and collection
// (catalog_show_episode_ratings has both), its key, and its Plex rating (SaferRatingSQL).
var ownFacts = struct{ keywords, genres, tags ownFact }{
	ownFact{"catalog_keywords", "keyword"}, ownFact{"catalog_genres", "genre"}, ownFact{"catalog_owner_tags", "tag"},
}

// childBlock is a list of genres or keywords that hides an episode which has one of them.
type childBlock struct {
	ownFact
	values []string
}

func childBlocks(p *core.Filter) (blocks []childBlock) {
	for _, block := range []childBlock{{ownFacts.genres, p.ExcludeGenres}, {ownFacts.keywords, p.ExcludeKeywords}} {
		if len(block.values) > 0 {
			blocks = append(blocks, block)
		}
	}
	return blocks
}

// matches is the condition for a row cv of the block's table.
func (b childBlock) matches(d store.Dialect) (string, []any) {
	folded := make([]string, len(b.values))
	for i, v := range b.values {
		folded[i] = strings.ToLower(strings.TrimSpace(v))
	}
	return store.FoldInSQL(d, "TRIM(cv."+b.column+")", folded)
}
