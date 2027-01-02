package catalog

import (
	"context"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// People are found in the search file (searchfile/people.go), which has the name of
// everybody with a credit, the most credited first. The database has the same in its
// own index, but on a slow disk the rows it led to took seconds for a common name.
//
// The journal of changes notes titles. So somebody new comes into the file with the
// title that brings them. How many credits each has, another spelling of a name,
// somebody who is gone and the guests of an episode are not noted: for those the file
// is compared with the database a few people at a time, as long as something is
// written. Until a turn comes to somebody they may stand a little too far back.

// personDocument is what the file has of a name: as it is run together, and its words.
func personDocument(name string) string {
	terms := namematch.Parse(name)
	if terms.Joined == "" {
		return ""
	}
	words := []string{searchfile.Whole + terms.Joined}
	for _, word := range append(append([]string{terms.Joined}, terms.Split...), terms.Compact...) {
		if !slices.Contains(words, word) {
			words = append(words, word)
		}
	}
	return strings.Join(words, " ")
}

const (
	// peopleLapStep is how many people one turn compares, peopleLookEvery how long it
	// is to the next: half a million take under an hour.
	peopleLapStep   = 2000
	peopleLookEvery = 10 * time.Second
	// peopleLapRest is how long nobody is compared after a lap.
	peopleLapRest = time.Hour
)

// peopleLap is where the comparison is. It begins anywhere, so that a server which is
// often started again comes to everybody, and goes round once after the last write.
type peopleLap struct {
	wanted bool // something was written since the lap began
	going  bool
	from   int64 // where it began
	after  int64
	round  bool      // it has passed the end
	next   time.Time // when a turn is due
}

// lookAtPeople is one turn. The caller holds searchFile.mu.
func (c *Catalog) lookAtPeople(ctx context.Context, ix *searchfile.Index) error {
	lap := &c.searchFile.lap
	if !lap.going && !lap.wanted {
		return nil
	}
	if err := c.letSearchesPass(ctx); err != nil {
		return err
	}
	if !lap.going {
		*lap = peopleLap{going: true, next: lap.next}
		if c.searchFile.onDisk {
			var last int64
			if err := c.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(person_tmdb),0) FROM catalog_person_names`).Scan(&last); err != nil {
				return err
			}
			lap.from = rand.Int64N(last + 1)
		}
		lap.after = lap.from
	}
	stored, err := c.readPeople(ctx, `person_tmdb>? ORDER BY person_tmdb LIMIT ?`, lap.after, peopleLapStep)
	if err != nil {
		return err
	}
	until, end := int64(math.MaxInt64), len(stored) < peopleLapStep
	if !end {
		until = stored[len(stored)-1].ID
	}
	had, err := ix.PeopleAfter(ctx, lap.after, until)
	if err != nil {
		return err
	}
	if changed := changedPeople(had, stored); len(changed) > 0 {
		if err := ix.Apply(ctx, searchfile.Batch{People: changed, Applied: ix.State().Applied}); err != nil {
			return err
		}
	}
	switch {
	case lap.round && until >= lap.from, end && lap.from == 0:
		lap.going = false
	case end:
		lap.after, lap.round = 0, true
	default:
		lap.after = until
	}
	return nil
}

// changedPeople compares two lists by id: who is new, different or gone.
func changedPeople(had, stored []searchfile.Person) (changed []searchfile.Person) {
	for len(had)+len(stored) > 0 {
		switch {
		case len(stored) == 0 || len(had) > 0 && had[0].ID < stored[0].ID:
			changed, had = append(changed, searchfile.Person{ID: had[0].ID}), had[1:]
		case len(had) == 0 || stored[0].ID < had[0].ID:
			if stored[0].Credits > 0 {
				changed = append(changed, stored[0])
			}
			stored = stored[1:]
		default:
			if had[0] != stored[0] {
				changed = append(changed, stored[0])
			}
			had, stored = had[1:], stored[1:]
		}
	}
	return changed
}

// readPeople reads people as the file keeps them.
func (c *Catalog) readPeople(ctx context.Context, where string, args ...any) (people []searchfile.Person, err error) {
	err = c.eachPerson(ctx, `SELECT person_tmdb,name,credits FROM catalog_person_names WHERE `+where, args, func(p searchfile.Person) error {
		people = append(people, p)
		return nil
	})
	return people, err
}

func (c *Catalog) eachPerson(ctx context.Context, query string, args []any, take func(searchfile.Person) error) error {
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p searchfile.Person
		if err := rows.Scan(&p.ID, &p.Name, &p.Credits); err != nil {
			return err
		}
		// As many as the file counts.
		p.Credits = min(p.Credits, math.MaxUint16)
		if err := take(p); err != nil {
			return err
		}
	}
	return rows.Err()
}

// everybodyCredited gives all people in the order of the file. The table is read from
// front to back and put in order after that: by its index each name would be a place
// of its own on the disk.
func (c *Catalog) everybodyCredited(ctx context.Context, take func(searchfile.Person) error) error {
	from := `catalog_person_names NOT INDEXED`
	if store.DialectOf(c.db) == store.Postgres {
		from = `catalog_person_names`
	}
	return c.eachPerson(ctx, `SELECT person_tmdb,name,credits FROM `+from+` WHERE credits>0 ORDER BY CASE WHEN credits>65535 THEN 65535 ELSE credits END DESC, person_tmdb`, nil, take)
}

// newPeopleOf returns the people of some titles that the file has not.
func (c *Catalog) newPeopleOf(ctx context.Context, ix *searchfile.Index, keys []core.RatingKey) ([]searchfile.Person, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	in, args := c.keyMembership("key", false, keys)
	rows, err := c.db.QueryContext(ctx, `SELECT DISTINCT person_tmdb FROM catalog_credits WHERE person_tmdb>0 AND `+in, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if ids, err = ix.Strangers(ctx, ids); err != nil {
		return nil, err
	}
	var people []searchfile.Person
	for chunk := range slices.Chunk(ids, 500) {
		if err := c.letSearchesPass(ctx); err != nil {
			return nil, err
		}
		persons := make([]core.RatingKey, len(chunk))
		for i, id := range chunk {
			persons[i] = core.RatingKey(id)
		}
		in, args := c.keyMembership("person_tmdb", false, persons)
		some, err := c.readPeople(ctx, in, args...)
		if err != nil {
			return nil, err
		}
		people = append(people, some...)
	}
	return people, nil
}

// peopleInFile returns those of the name run together, those with words that begin
// with terms, and where these are more than limit, those with the whole words: the
// most credited of each. ok is false until the file has them all.
func (c *Catalog) peopleInFile(ctx context.Context, terms namematch.Terms, limit int) (people []PersonMatch, ok bool, _ error) {
	ix, err := c.namesIndex(ctx)
	if err != nil || ix == nil || ix.Snapshot().Part() {
		// People come last into a new file.
		return nil, false, err
	}
	if err := c.catchUpSearch(ctx, ix); err != nil {
		return nil, true, err
	}
	for i, expression := range []string{
		searchfile.Token(searchfile.Whole+terms.Joined, false),
		personPrefixExpression(terms, `"`, "*", " AND ", " OR "),
		personPrefixExpression(terms, `"`, "", " AND ", " OR "),
	} {
		some, err := ix.MatchPeople(ctx, expression, limit)
		if err != nil {
			return nil, true, err
		}
		for _, p := range some {
			people = append(people, PersonMatch{TMDB: p.ID, Name: p.Name, Credits: p.Credits})
		}
		if i == 1 && len(some) < limit {
			break // those with the whole words are among them
		}
	}
	return people, true, nil
}
