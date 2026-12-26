package catalog

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// releaseAliasLimit bounds the rows read for one name. A name with more is too
// common to say which series it is.
const releaseAliasLimit = 256

// releaseShowByOtherName finds the series of a release that no stored title names:
// by another title of it, by its title with the mark of its country, or, for a daily
// broadcast, by a shorter name of the one series that has an episode on that day.
// Zero means none or more than one.
func (c *Catalog) releaseShowByOtherName(ctx context.Context, r core.Release) (core.RatingKey, error) {
	found, err := c.showsByAlternativeTitle(ctx, r.Info.Title)
	if err != nil {
		return 0, err
	}
	if len(found) == 0 {
		if found, err = c.showsByCountryMark(ctx, r.Info.Title); err != nil {
			return 0, err
		}
	}
	if date, dated := releaseparse.SingleBroadcastDate(r.Info); len(found) == 0 && dated {
		if found, err = c.showsByBroadcast(ctx, r.Info, date); err != nil {
			return 0, err
		}
	}
	var match core.RatingKey
	for _, show := range found {
		if match == show.Key {
			continue
		}
		if _, conflict := releaseparse.CompareTitleIDs(r.TitleIDs, show.IDs); conflict || !releaseparse.YearMatches(r.Info.Year, show.Year) {
			continue
		}
		if match != 0 {
			return 0, nil
		}
		match = show.Key
	}
	return match, nil
}

const releaseShowCols = `t.key,t.tmdb_id,t.imdb,t.tvdb,t.title,t.year`

func (c *Catalog) releaseShows(ctx context.Context, keep func(core.Title, string) bool, query string, args ...any) ([]core.Title, error) {
	rows, err := c.db.QueryContext(ctx, query+` LIMIT ?`, append(args, releaseAliasLimit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Title
	n := 0
	for rows.Next() {
		t := core.Title{Type: core.TypeShow}
		var name string
		if err := rows.Scan(&t.Key, &t.IDs.TMDB, &t.IDs.IMDB, &t.IDs.TVDB, &t.Title, &t.Year, &name); err != nil {
			return nil, err
		}
		if n++; n > releaseAliasLimit {
			return nil, rows.Err()
		}
		if keep(t, name) {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

func (c *Catalog) showsByAlternativeTitle(ctx context.Context, name string) ([]core.Title, error) {
	words := slices.DeleteFunc(strings.Fields(releaseparse.NormalizeTitle(name)), func(word string) bool { return len([]rune(word)) < 3 })
	if len(words) == 0 {
		return nil, nil // the index knows no shorter word
	}
	known, ok, last, err := c.otherTitles.known(ctx, c, name)
	if err != nil || ok {
		return known, err
	}
	keep := func(_ core.Title, title string) bool { return releaseparse.TitlesMatch(name, title) }
	if store.DialectOf(c.db) == store.Postgres {
		like := "%" + strings.Join(words, "%") + "%"
		return c.releaseShows(ctx, keep, `SELECT `+releaseShowCols+`,a.title FROM catalog_alt_titles a JOIN catalog_titles t ON t.key=a.key
 WHERE a.title ILIKE ? AND t.type='show' AND t.adult=0`, like)
	}
	var grams []string
	for _, word := range words {
		// Enough to cover the word. The title itself is compared below.
		runes := []rune(word)
		for i := 0; i < len(runes); i += 3 {
			i := min(i, len(runes)-3)
			if gram := `"` + string(runes[i:i+3]) + `"`; !slices.Contains(grams, gram) {
				grams = append(grams, gram)
			}
		}
	}
	shows, err := c.releaseShows(ctx, keep, `SELECT `+releaseShowCols+`,a.title FROM catalog_alt_titles_fts f
 CROSS JOIN catalog_alt_titles a ON a.rowid=f.rowid CROSS JOIN catalog_titles t ON t.key=a.key
 WHERE catalog_alt_titles_fts MATCH ? AND t.type='show' AND t.adult=0`, strings.Join(grams, " AND "))
	if err == nil {
		longest := slices.MaxFunc(words, func(a, b string) int { return len(a) - len(b) })
		c.otherTitles.remember(c, name, string([]rune(longest)[:3]), shows, last)
	}
	return shows, err
}

func (c *Catalog) showsByCountryMark(ctx context.Context, name string) ([]core.Title, error) {
	stem, _, ok := releaseparse.CountryMark(name)
	if !ok {
		return nil, nil
	}
	shows, err := c.releaseShows(ctx, func(core.Title, string) bool { return true }, `SELECT `+releaseShowCols+`,n.name
 FROM catalog_release_names n JOIN catalog_titles t ON t.key=n.key WHERE n.name=? AND t.type='show' AND t.adult=0`, releaseparse.NormalizeTitle(stem))
	if err != nil {
		return nil, err
	}
	var out []core.Title
	for _, show := range shows {
		stored, err := c.StoredTitle(ctx, show.Key)
		if err != nil {
			continue
		}
		if releaseparse.MarkedSeriesMatches(name, stored.Title, stored.Countries) || releaseparse.MarkedSeriesMatches(name, stored.OriginalTitle, stored.Countries) {
			out = append(out, show)
		}
	}
	return out, nil
}

func (c *Catalog) showsByBroadcast(ctx context.Context, info core.ReleaseInfo, date time.Time) ([]core.Title, error) {
	first, _, _ := strings.Cut(strings.TrimSpace(info.Title), " ")
	if len([]rune(first)) < 2 {
		return nil, nil
	}
	return c.releaseShows(ctx, func(t core.Title, _ string) bool { return releaseparse.DatedSeriesMatches(info, t.Title) },
		`SELECT DISTINCT `+releaseShowCols+`,'' FROM catalog_titles e`+c.indexedBy("catalog_titles_episode_recent")+` CROSS JOIN catalog_titles t
 WHERE t.key=e.show_key AND e.type='episode' AND e.release_known=1 AND e.released_ts>=? AND e.released_ts<? AND t.type='show' AND t.adult=0 AND lower(t.title) LIKE ?`,
		date.Add(-24*time.Hour).Unix(), date.Add(48*time.Hour).Unix(), "%"+strings.ToLower(first)+"%")
}

// otherName is a name that releaseShowByOtherName has been asked about.
type otherName struct {
	title, date string
	year        int
	ids         core.IDs
}

type otherNamesKey struct{}

// WithReleaseNames keeps for one walk over many pages which series a name belongs to,
// so that each name is looked up once. One goroutine uses it at a time.
func (c *Catalog) WithReleaseNames(ctx context.Context) context.Context {
	return context.WithValue(ctx, otherNamesKey{}, map[otherName]core.RatingKey{})
}
