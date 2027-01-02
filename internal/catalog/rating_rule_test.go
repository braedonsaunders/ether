package catalog

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/sharefilter/ratingcases"
	"github.com/braedonsaunders/ether/internal/store"
)

// What a share says about ratings is decided twice: in SQL for a page, a total
// or a picture wall, and in Go for one title. Both have to say the same about
// every rating, and what ratingcases says is right, for films, series, seasons
// and episodes, whatever level is stored with it.
func TestShareRatingsAreOneRuleInSQLAndGo(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	policy, err := safety.New(ctx, c.db)
	if err != nil {
		t.Fatal(err)
	}
	released := c.now().Add(-240 * time.Hour)
	ratings := ratingcases.Stored()
	var titles []core.Title
	// One series without limits has an episode of every rating; the episodes and
	// seasons of the others have none and inherit it.
	open := core.Title{Key: core.ShowKey(7), Type: core.TypeShow, Title: "Series", Released: released, ContentRating: "G"}
	titles = append(titles, open)
	for i, rating := range ratings {
		for n, enforced := range []string{"", "PG", "NC-17"} {
			if enforced != "" && ratingcases.Level(rating) != 0 {
				continue // a level beside a rating that has none
			}
			id := int64(1000 + i*3 + n)
			title := core.Title{Title: "Title", Released: released, ContentRating: rating, EnforcementRating: enforced, ContentRatingSource: "mdblist"}
			title.Key, title.Type = core.MovieKey(id), core.TypeMovie
			titles = append(titles, title)
			title.Key, title.Type = core.ShowKey(id), core.TypeShow
			titles = append(titles, title)
			child := core.Title{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, ShowKey: title.Key, Season: 1, Episode: 1, Title: "Episode", Released: released}
			titles = append(titles, child)
			child.Key, child.Type, child.Episode = core.SeasonKey(id, 1), core.TypeSeason, 0
			titles = append(titles, child)
			child.Key, child.Type, child.ShowKey, child.Season, child.Episode = core.EpisodeKey(7, n+1, i+1), core.TypeEpisode, open.Key, n+1, i+1
			child.ContentRating, child.EnforcementRating = rating, enforced
			titles = append(titles, child)
		}
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	// What the catalogue hands to the check in Go, as every reader gets it.
	stored := make(map[core.RatingKey]*core.Title, len(titles))
	for i := range titles {
		if stored[titles[i].Key], err = c.CachedTitle(ctx, titles[i].Key); err != nil {
			t.Fatal(err)
		}
	}
	type spec struct {
		filter, not string
	}
	var specs []spec
	for _, value := range ratingcases.Values {
		specs = append(specs, spec{"contentRating!=" + value, value}, spec{"contentRating=" + value, ""})
	}
	for _, list := range ratingcases.Lists {
		specs = append(specs, spec{"contentRating!=" + list, ""}, spec{"contentRating=" + list, ""})
	}
	for i, spec := range specs {
		viewer := &core.User{ID: int64(1000 + i)}
		policy.SetPlexShare(func(*core.User) safety.PlexShare {
			return safety.PlexShare{FilterMovies: spec.filter, FilterTelevision: spec.filter}
		})
		inSQL := map[core.RatingKey]bool{}
		read := func(query string, args []any) {
			t.Helper()
			rows, err := c.db.QueryContext(ctx, query, args...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var key core.RatingKey
				if err := rows.Scan(&key); err != nil {
					t.Fatal(err)
				}
				inSQL[key] = true
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
		}
		for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
			f := policy.BrowseShareFilter(viewer, typ)
			f.Type = typ
			where, args, err := c.browseWhere(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			read("SELECT t.key FROM catalog_titles t WHERE "+where, args)
		}
		f := policy.BrowseShareFilter(viewer, core.TypeShow)
		child := f
		f.ChildVisibility = &child
		f.Type = core.TypeEpisode
		where, args, err := c.storedEpisodesProbeWhere(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		read("SELECT e.key FROM catalog_titles e WHERE "+where, args)
		f.Type = core.TypeSeason
		if where, args, err = c.storedSeasonsWhere(ctx, f, true); err != nil {
			t.Fatal(err)
		}
		read("SELECT s.key FROM catalog_titles s WHERE "+where, args)
		wrong := map[core.MediaType]int{}
		for i := range titles {
			title := stored[titles[i].Key]
			// Children inherit what they don't have.
			rating := titles[i]
			inGo := policy.Allowed(viewer, title)
			if title.ShowKey != 0 {
				inGo = inGo && policy.Allowed(viewer, stored[title.ShowKey])
				if rating.ContentRating == "" && rating.EnforcementRating == "" {
					rating = *stored[title.ShowKey]
				}
			}
			// An episode that says it has no rating takes its series' level. A page
			// is stricter where that would let it in.
			inherits := title.ShowKey == open.Key && contentrating.EnforceLevelOf(rating.ContentRating) == contentrating.Unrated
			stricter := inGo && inherits
			if inGo != inSQL[title.Key] && !stricter {
				if wrong[title.Type]++; wrong[title.Type] <= 5 {
					t.Errorf("%s, %s: %q (enforced %q): SQL shows it %t, Go %t", spec.filter, title.Type, rating.ContentRating, rating.EnforcementRating, inSQL[title.Key], inGo)
				}
				continue
			}
			if spec.not == "" || title.ShowKey == open.Key && ratingcases.LeftOut(spec.not, open.ContentRating) {
				continue
			}
			right := !ratingcases.LeftOutAt(spec.not, rating.ContentRating, ratingcases.Level(rating.EnforcementRating)) &&
				rating.ContentRating != contentrating.UncertifiedAdult && rating.EnforcementRating != contentrating.UncertifiedAdult
			if inherits {
				right = inSQL[title.Key]
			}
			if right != inSQL[title.Key] {
				if wrong[title.Type]++; wrong[title.Type] <= 5 {
					t.Errorf("%s, %s: %q (enforced %q) is shown %t, want %t", spec.filter, title.Type, rating.ContentRating, rating.EnforcementRating, inSQL[title.Key], right)
				}
			}
		}
		for typ, n := range wrong {
			if n > 5 {
				t.Errorf("%s, %s: %d wrong", spec.filter, typ, n)
			}
		}
	}
	if store.DialectOf(c.db) == store.SQLite && len(ratings) < 500 {
		t.Fatalf("only %d ratings in the table", len(ratings))
	}
}
