package catalog

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// A person's best known titles. The credits are read by the person's own range of an
// index, and the order comes from the popularity that the search file has in memory for
// every title. A copy of the popularity beside every credit was 135 MB and wrote 77 KB
// for each one that changed.

// personTitle is a title that credits a person.
type personTitle struct {
	key   core.RatingKey
	score int
}

// personTopTitles returns each person's most popular credited titles of types, at most
// limit, in the order of popularity and then by key. Titles opened on demand (not
// browsable) are among them.
func (c *Catalog) personTopTitles(ctx context.Context, persons []int64, types []core.MediaType, limit int) (map[int64][]personTitle, error) {
	credited, err := c.personCreditedKeys(ctx, persons)
	if err != nil || len(credited) == 0 {
		return nil, err
	}
	var kinds searchfile.Kind
	for _, typ := range types {
		kinds |= searchKinds[string(typ)]
	}
	s := c.wholeSnapshot(ctx)
	out := make(map[int64][]personTitle, len(credited))
	rest := map[int64][]core.RatingKey{}
	unknown := map[core.RatingKey]bool{}
	for person, keys := range credited {
		for _, key := range keys {
			if s != nil {
				if ord, ok := s.Find(int64(key)); ok {
					if s.Kind(ord)&kinds != 0 {
						out[person] = append(out[person], personTitle{key, s.Popularity(ord)})
					}
					continue
				}
			}
			if creditedAs(key, types) {
				rest[person] = append(rest[person], key)
			}
		}
		for _, key := range rest[person] {
			// Seasons and episodes have no popularity: they come last, and are
			// read only for a person with too few films and series.
			if kind := key.Kind(); kind != core.KindSeason && kind != core.KindEpisode || len(out[person]) < limit {
				unknown[key] = true
			}
		}
	}
	found, err := c.titlePopularity(ctx, unknown, types)
	if err != nil {
		return nil, err
	}
	for person, keys := range rest {
		for _, key := range keys {
			if score, ok := found[key]; ok {
				out[person] = append(out[person], personTitle{key, score})
			}
		}
	}
	for person, titles := range out {
		slices.SortFunc(titles, func(a, b personTitle) int {
			return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.key, b.key))
		})
		out[person] = slices.Clip(titles[:min(len(titles), limit)])
	}
	return out, nil
}

// wholeSnapshot is what the search file has in memory, or nil while it is opened or
// made: then the titles are asked one by one.
func (c *Catalog) wholeSnapshot(ctx context.Context) *searchfile.Snapshot {
	ix := c.searchFile.index.Load()
	if !c.searchFile.onDisk {
		var err error
		if ix, err = c.namesIndex(ctx); err != nil || ix != nil && c.catchUpSearch(ctx, ix) != nil {
			return nil
		}
	}
	if ix == nil || ix.Snapshot().Part() {
		return nil
	}
	return ix.Snapshot()
}

// creditedAs reports whether key can be a title of types, from the key alone.
func creditedAs(key core.RatingKey, types []core.MediaType) bool {
	switch key.Kind() {
	case core.KindMovie:
		return slices.Contains(types, core.TypeMovie)
	case core.KindShow:
		return slices.Contains(types, core.TypeShow)
	case core.KindSeason:
		return slices.Contains(types, core.TypeSeason)
	case core.KindEpisode:
		return slices.Contains(types, core.TypeEpisode)
	}
	return true
}

// personCreditedKeys reads the keys of all titles that credit each person.
func (c *Catalog) personCreditedKeys(ctx context.Context, persons []int64) (map[int64][]core.RatingKey, error) {
	wanted, arg := store.IntegerKeyRows(store.DialectOf(c.db), persons)
	// The list drives on both engines, one range of the index for each person.
	query := `WITH wanted(person) AS (` + wanted + `) SELECT w.person,cr.key FROM wanted w CROSS JOIN catalog_credits cr
		WHERE cr.person_tmdb=w.person AND ` + searchWithoutAlias("cr.key")
	if store.DialectOf(c.db) == store.Postgres {
		query = `WITH wanted(person) AS (` + wanted + `) SELECT w.person,cr.key FROM wanted w CROSS JOIN LATERAL (
			SELECT key FROM catalog_credits WHERE person_tmdb=w.person OFFSET 0) cr WHERE ` + searchWithoutAlias("cr.key")
	}
	rows, err := store.QueryRead(ctx, c.db, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]core.RatingKey{}
	for rows.Next() {
		var person, key int64
		if err := rows.Scan(&person, &key); err != nil {
			return nil, err
		}
		out[person] = append(out[person], core.RatingKey(key))
	}
	for person, keys := range out { // once for each role
		slices.Sort(keys)
		out[person] = slices.Compact(keys)
	}
	return out, rows.Err()
}

const (
	// popularityPart is how many titles titlePopularity reads at once.
	popularityPart = 64
	// popularityWait ends it: the page of a person has 4 seconds for everything
	// (experience.peopleReadBudget).
	popularityWait = time.Second
)

// titlePopularity reads titles that the search file doesn't have, films and series first.
// It stops after popularityWait: while that file is being made these are all of a person's
// titles, and each can lie on a page of its own.
func (c *Catalog) titlePopularity(ctx context.Context, keys map[core.RatingKey]bool, types []core.MediaType) (map[core.RatingKey]int, error) {
	out := map[core.RatingKey]int{}
	if len(keys) == 0 {
		return out, nil
	}
	list := make([]core.RatingKey, 0, len(keys))
	for key := range keys {
		list = append(list, key)
	}
	slices.Sort(list)
	for began := time.Now(); len(list) > 0 && (len(out) == 0 || time.Since(began) < popularityWait); {
		part := list[:min(len(list), popularityPart)]
		if err := c.readTitlePopularity(ctx, part, types, out); err != nil {
			return nil, err
		}
		list = list[len(part):]
	}
	return out, nil
}

func (c *Catalog) readTitlePopularity(ctx context.Context, list []core.RatingKey, types []core.MediaType, out map[core.RatingKey]int) error {
	wanted, arg := store.IntegerKeyRows(store.DialectOf(c.db), list)
	query := `WITH wanted(id) AS (` + wanted + `) SELECT t.key,t.type,t.popularity FROM wanted w CROSS JOIN catalog_titles t WHERE t.key=w.id AND t.adult=0`
	if store.DialectOf(c.db) == store.Postgres {
		query = `WITH wanted(id) AS (` + wanted + `) SELECT t.key,t.type,t.popularity FROM wanted w CROSS JOIN LATERAL (
			SELECT key,type,popularity,adult FROM catalog_titles WHERE key=w.id OFFSET 0) t WHERE t.adult=0`
	}
	rows, err := store.QueryRead(ctx, c.db, query, arg)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var typ string
		var popularity float64
		if err := rows.Scan(&key, &typ, &popularity); err != nil {
			return err
		}
		if slices.Contains(types, core.MediaType(typ)) {
			out[core.RatingKey(key)] = searchfile.PopularityOf(popularity)
		}
	}
	return rows.Err()
}
