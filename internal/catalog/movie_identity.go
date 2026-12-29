package catalog

import (
	"cmp"
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// MovieTitleConflict looks for a different stored movie with the exact release
// name and year. The name index keeps this local and avoids scanning titles.
// A known name for the wanted movie takes precedence over the other movie. The index
// leaves the article out: where a name is the wanted movie's but for that, it is the
// other's if that one is called exactly so.
func (c *Catalog) MovieTitleConflict(ctx context.Context, wanted core.RatingKey, name string, year int) (bool, error) {
	norm := releaseparse.NormalizeTitle(name)
	if wanted.Kind() != core.KindMovie || year <= 0 || norm == "" {
		return false, nil
	}
	rows, err := c.db.QueryContext(ctx, `
SELECT wanted.title, wanted.original_title, wanted.english_title, other.title, other.original_title, other.english_title
FROM catalog_titles wanted
CROSS JOIN catalog_release_names n
CROSS JOIN catalog_titles other
WHERE wanted.key=? AND wanted.type='movie' AND n.name=?
  AND other.key=n.key AND other.type='movie' AND other.year=? AND other.key<>wanted.key`, wanted, norm, year)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var own, others [3]string
	found, exact := false, false
	for rows.Next() {
		if err := rows.Scan(&own[0], &own[1], &own[2], &others[0], &others[1], &others[2]); err != nil {
			return false, err
		}
		_, written := namedSo(name, others[:]...)
		found, exact = true, exact || written
	}
	if err := cmp.Or(rows.Err(), rows.Close()); err != nil || !found {
		return false, err
	}
	matches, written := namedSo(name, own[:]...)
	if written {
		return false, nil
	}
	alts, err := c.db.QueryContext(ctx, `SELECT title FROM catalog_alt_titles WHERE key=?`, wanted)
	if err != nil {
		return false, err
	}
	defer alts.Close()
	for alts.Next() {
		var alt string
		if err := alts.Scan(&alt); err != nil {
			return false, err
		}
		alike, written := namedSo(name, alt)
		if written {
			return false, nil
		}
		matches = matches || alike
	}
	if err := alts.Err(); err != nil {
		return false, err
	}
	return !matches || exact, nil
}

// namedSo reports whether name matches one of titles, and whether it does with the
// article as it is written.
func namedSo(name string, titles ...string) (matches, written bool) {
	for _, title := range titles {
		alike, exact := releaseparse.MatchTitles(name, title)
		if exact {
			return true, true
		}
		matches = matches || alike
	}
	return matches, false
}

// OtherFilmNamed reports whether a film other than the wanted one is known by this
// name in the year or up to so many years beside it. With years beside it a film whose
// year nobody knows counts as well, for exactly one year it doesn't. The answer comes
// also when the name is the wanted film's own, as for a remake.
func (c *Catalog) OtherFilmNamed(ctx context.Context, wanted core.RatingKey, name string, year, beside int) (bool, error) {
	norm := releaseparse.NormalizeTitle(name)
	if norm == "" || year <= 0 {
		return false, errors.New("catalogue: no name and year to compare")
	}
	years, args := "other.year=?", []any{norm, year}
	if beside > 0 {
		years, args = "(other.year=0 OR other.year>=? AND other.year<=?)", []any{norm, year - beside, year + beside}
	}
	var known bool
	err := c.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_release_names n JOIN catalog_titles other ON other.key=n.key
 WHERE n.name=? AND other.type='movie' AND `+years+` AND other.key<>?)`, append(args, int64(wanted))...).Scan(&known)
	return known, err
}
