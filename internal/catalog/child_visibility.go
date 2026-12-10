package catalog

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// childVisibilityConds matches the policy applied to a hydrated episode.
// An episode inherits its show's rating and keywords only when its own are absent.
func (c *Catalog) childVisibilityConds(p *core.Filter) ([]string, []any) {
	return c.childVisibilityCondsOn(p, episodeVisibilityCols)
}

// childCols names the episode facts childVisibilityConds reads: the stored
// episode (e) or a series' episode rating histogram (h). key is empty where
// per-episode rows are not at hand.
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
	return len(p.ExcludeGenres) == 0 && len(p.ExcludeKeywords) == 0 &&
		len(p.RequireAnyTags) == 0 && len(p.ExcludeTags) == 0 && !p.AnyOwnerTag && len(p.IncludeLabelTags) == 0
}

func (c *Catalog) childVisibilityCondsOn(p *core.Filter, e childCols) ([]string, []any) {
	if p == nil {
		return nil, nil
	}
	var conds []string
	var args []any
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
			if p.SaferPlexRating && c.saferRating != nil {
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
		if e.key == "e.key" {
			conds = append(conds, sqlBlockUncertifiedAdult("e"))
		}
	}
	if len(p.ContentRatings) > 0 {
		sql, vals := sqlMatchRatings(rating, rank, p.ContentRatings)
		conds = append(conds, sql)
		args = append(args, vals...)
	}
	if len(p.ExcludeContentRatings) > 0 {
		sql, vals := sqlMatchRatings(rating, rank, p.ExcludeContentRatings)
		conds = append(conds, "NOT "+sql)
		args = append(args, vals...)
	}
	d := store.DialectOf(c.db)
	// Owner tags live on the show (t) and, rarely, on the episode itself.
	tagKeys := []string{"t.key"}
	if e.key != "" {
		tagKeys = append(tagKeys, e.key)
	}
	tagConds, tagArgs := ownerTagConds(p, tagKeys...)
	conds = append(conds, tagConds...)
	args = append(args, tagArgs...)
	for _, part := range []struct {
		values []string
		negate bool
	}{{p.IncludeCollectionNames, false}, {p.ExcludeCollectionNames, true}} {
		if len(part.values) == 0 {
			continue
		}
		folded := make([]string, len(part.values))
		for i, v := range part.values {
			folded[i] = strings.ToLower(strings.TrimSpace(v))
		}
		pred, fArgs := store.FoldInSQL(d, "TRIM("+e.collection+")", folded)
		if part.negate {
			pred = "NOT (" + pred + ")"
		}
		if !part.negate && len(p.IncludeLabelTags) > 0 {
			// A share label that names owner tags is strict: the episode,
			// its show's collection or a tag must carry it.
			show, sArgs := store.FoldInSQL(d, "TRIM(t.collection_name)", folded)
			tagged, tArgs := ownerTagMatch(p.IncludeLabelTags, tagKeys...)
			conds = append(conds, "("+pred+" OR "+show+" OR "+tagged+")")
			args = append(append(append(args, fArgs...), sArgs...), tArgs...)
			continue
		}
		conds = append(conds, "(TRIM("+e.collection+")='' OR "+pred+")")
		args = append(args, fArgs...)
	}
	for _, part := range []struct {
		table, column string
		values        []string
	}{{"catalog_genres", "genre", p.ExcludeGenres}, {"catalog_keywords", "keyword", p.ExcludeKeywords}} {
		if len(part.values) == 0 {
			continue
		}
		folded := make([]string, len(part.values))
		for i, v := range part.values {
			folded[i] = strings.ToLower(strings.TrimSpace(v))
		}
		pred, fArgs := store.FoldInSQL(d, "TRIM(cv."+part.column+")", folded)
		conds = append(conds, "NOT EXISTS (SELECT 1 FROM "+part.table+" cv WHERE cv.key="+e.key+" AND "+pred+")")
		args = append(args, fArgs...)
	}
	return conds, args
}
