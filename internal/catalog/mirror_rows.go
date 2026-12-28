package catalog

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// MirrorPiece is how many titles a reader of the whole catalogue asks for at a time.
const MirrorPiece = mirrorSnapshotChunk

// TitleRows reads what the browsable titles among keys have in their own row: no genres,
// countries, studios, keywords or credits (AddFacts), and a show without the date of its
// latest episode.
func (m *Mirror) TitleRows(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	rows, err := m.db.QueryContext(ctx, keyedTitleRows(m.db, mirrorColumns, "", mirrorBrowsableWhere), ratingKeyJSON(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	titles := make([]core.Title, 0, len(keys))
	for rows.Next() {
		var item MirrorItem
		if err := item.scan(rows); err != nil {
			return nil, err
		}
		titles = append(titles, item.Title)
	}
	return titles, rows.Err()
}

// MirrorFacts says which facts AddFacts reads.
type MirrorFacts struct {
	Genres, Countries, Studios, Keywords, Credits bool
	// Ratings reads the keywords of titles without a rating, which can make them adult.
	Ratings bool
	// Added reads when a show's latest episode aired.
	Added bool
}

// AddFacts reads facts of titles, which have none of them yet. Credits carry the
// person's number only.
func (m *Mirror) AddFacts(ctx context.Context, titles []core.Title, facts MirrorFacts, now time.Time) error {
	if len(titles) == 0 {
		return nil
	}
	all := make(map[core.RatingKey]*core.Title, len(titles))
	keys := make([]core.RatingKey, len(titles))
	var unrated []core.RatingKey
	for i := range titles {
		t := &titles[i]
		all[t.Key], keys[i] = t, t.Key
		if t.EnforcementRating == "" {
			unrated = append(unrated, t.Key)
		}
	}
	values := func(keys []core.RatingKey, table, column string, add func(*core.Title, string)) error {
		if len(keys) == 0 {
			return nil
		}
		rows, err := m.db.QueryContext(ctx, keyedFactRows(store.DialectOf(m.db), table, "f.key,f."+column)+" ORDER BY 1,2", ratingKeyJSON(keys))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key core.RatingKey
			var value string
			if err := rows.Scan(&key, &value); err != nil {
				return err
			}
			if t := all[key]; t != nil {
				add(t, value)
			}
		}
		return rows.Err()
	}
	if facts.Genres {
		if err := values(keys, "catalog_genres", "genre", func(t *core.Title, v string) { t.Genres = append(t.Genres, v) }); err != nil {
			return err
		}
	}
	if facts.Countries {
		if err := values(keys, "catalog_countries", "country", func(t *core.Title, v string) { t.Countries = append(t.Countries, v) }); err != nil {
			return err
		}
	}
	if facts.Studios {
		if err := values(keys, "catalog_studios", "studio", func(t *core.Title, v string) { t.Studios = append(t.Studios, v) }); err != nil {
			return err
		}
	}
	if facts.Keywords || facts.Ratings {
		of := keys
		if !facts.Keywords {
			of = unrated
		}
		if err := values(of, "catalog_keywords", "keyword", func(t *core.Title, v string) { t.Keywords = append(t.Keywords, v) }); err != nil {
			return err
		}
	}
	if facts.Credits {
		if err := m.addCredits(ctx, keys, all); err != nil {
			return err
		}
	}
	if facts.Added {
		return applyAirAddedTimes(ctx, m.db, titles, now)
	}
	return nil
}

func (m *Mirror) addCredits(ctx context.Context, keys []core.RatingKey, all map[core.RatingKey]*core.Title) error {
	rows, err := m.db.QueryContext(ctx, keyedFactRows(store.DialectOf(m.db), "catalog_credits", "f.key,f.person_tmdb,f.kind"), ratingKeyJSON(keys))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var kind string
		var p core.Person
		if err := rows.Scan(&key, &p.TMDB, &kind); err != nil {
			return err
		}
		t := all[key]
		if t == nil {
			continue
		}
		switch kind {
		case "director":
			t.Directors = append(t.Directors, p)
		case "writer":
			t.Writers = append(t.Writers, p)
		case "crew":
			t.Crew = append(t.Crew, p)
		default:
			t.Cast = append(t.Cast, p)
		}
	}
	return rows.Err()
}

// keyedFactRows reads columns of the rows that table, as f, has for a list of keys. The
// keys drive it, by the table's primary key.
func keyedFactRows(d store.Dialect, table, columns string) string {
	if d == store.Postgres {
		return "SELECT hit.* FROM " + pgKeySource + " CROSS JOIN LATERAL (SELECT " + columns + " FROM " + table + " f WHERE f.key=keys.key OFFSET 0) hit"
	}
	return "WITH keys AS (SELECT DISTINCT value FROM json_each(?)) SELECT " + columns + " FROM keys CROSS JOIN " + table + " f ON f.key=keys.value"
}
