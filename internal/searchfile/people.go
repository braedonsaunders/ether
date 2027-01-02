package searchfile

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// People are kept beside the names of titles, in a full-text table of their own.
// A name there says which people have it, and nothing that ranks them: for "love" the
// rows of ten thousand people would be fetched to keep a few. So the number of a
// person's document is their place: the most credited first. The table gives them in
// that order, and a search stops after the first few. Nothing of them is in memory.

// Person is somebody credited with titles.
type Person struct {
	ID      int64
	Name    string
	Credits int // 0 for one who is gone
}

const (
	personIDs   = 1 << 40
	creditsMost = 1<<16 - 1
)

func (p Person) place() int64 {
	return int64(creditsMost-min(p.Credits, creditsMost))*personIDs | p.ID
}

func personAt(place int64, name string) Person {
	return Person{ID: place & (personIDs - 1), Name: name, Credits: creditsMost - int(place>>40)}
}

func (p Person) valid() bool { return p.ID > 0 && p.ID < personIDs }

const peopleSchema = `
CREATE TABLE persons(place INTEGER PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE places(id INTEGER PRIMARY KEY, place INTEGER NOT NULL);
CREATE VIRTUAL TABLE people USING fts5(words, content='', detail=none, columnsize=0, prefix='1 2 3 4', tokenize="ascii tokenchars '=~#^'");`

// peopleAtOnce is how many people one transaction takes while the file is filled.
const peopleAtOnce = 20_000

// fillPeople takes everybody, the most credited first.
func (ix *Index) fillPeople(ctx context.Context, all func(ctx context.Context, take func(Person) error) error) error {
	if _, err := ix.db.ExecContext(ctx, `INSERT INTO people(people,rank) VALUES('hashsize',33554432)`); err != nil {
		return err
	}
	// The names first, so that the database is not read for longer than it takes.
	batch := make([]Person, 0, peopleAtOnce)
	last := int64(-1)
	put := func() error {
		return ix.inTx(ctx, func(tx *sql.Tx) error {
			insert, err := tx.PrepareContext(ctx, `INSERT INTO persons(place,name) VALUES(?,?)`)
			if err != nil {
				return err
			}
			for _, p := range batch {
				if _, err := insert.ExecContext(ctx, p.place(), p.Name); err != nil {
					return err
				}
			}
			batch = batch[:0]
			return nil
		})
	}
	if err := all(ctx, func(p Person) error {
		if !p.valid() || p.Credits <= 0 {
			return nil
		}
		if p.place() <= last {
			return fmt.Errorf("searchfile: person %d came out of order", p.ID)
		}
		last = p.place()
		if batch = append(batch, p); len(batch) < peopleAtOnce {
			return nil
		}
		return put()
	}); err != nil {
		return err
	}
	if err := put(); err != nil {
		return err
	}
	if _, err := ix.db.ExecContext(ctx, `INSERT INTO places(id,place) SELECT place&?,place FROM persons ORDER BY 1`, personIDs-1); err != nil {
		return err
	}
	for after := int64(-1); ; {
		people, err := ix.persons(ctx, `SELECT place,name FROM persons WHERE place>? ORDER BY place LIMIT ?`, after, peopleAtOnce)
		if err != nil {
			return err
		}
		if len(people) == 0 {
			break
		}
		after = people[len(people)-1].place()
		if err := ix.inTx(ctx, func(tx *sql.Tx) error {
			insert, err := tx.PrepareContext(ctx, `INSERT INTO people(rowid,words) VALUES(?,?)`)
			if err != nil {
				return err
			}
			for _, p := range people {
				if _, err := insert.ExecContext(ctx, p.place(), ix.lang.Person(p.Name)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, q := range []string{`INSERT INTO people(people) VALUES('optimize')`, `INSERT INTO people(people,rank) VALUES('hashsize',1048576)`} {
		if _, err := ix.db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

func (ix *Index) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// putPeople writes people whose name or number of credits is not what the file has.
func (ix *Index) putPeople(ctx context.Context, tx *sql.Tx, people []Person) error {
	for _, p := range people {
		if !p.valid() {
			continue
		}
		var place int64
		var name string
		err := tx.QueryRowContext(ctx, `SELECT p.place,p.name FROM places l JOIN persons p ON p.place=l.place WHERE l.id=?`, p.ID).Scan(&place, &name)
		had := err == nil
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if had && p.Credits > 0 && place == p.place() && name == p.Name || !had && p.Credits <= 0 {
			continue
		}
		if had {
			if _, err := tx.ExecContext(ctx, `INSERT INTO people(people,rowid,words) VALUES('delete',?,?)`, place, ix.lang.Person(name)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM persons WHERE place=?`, place); err != nil {
				return err
			}
		}
		if p.Credits <= 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM places WHERE id=?`, p.ID); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO people(rowid,words) VALUES(?,?)`, p.place(), ix.lang.Person(p.Name)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO persons(place,name) VALUES(?,?)`, p.place(), p.Name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO places(id,place) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET place=excluded.place`, p.ID, p.place()); err != nil {
			return err
		}
	}
	return nil
}

func (ix *Index) persons(ctx context.Context, query string, args ...any) ([]Person, error) {
	rows, err := ix.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var people []Person
	for rows.Next() {
		var place int64
		var name string
		if err := rows.Scan(&place, &name); err != nil {
			return nil, err
		}
		people = append(people, personAt(place, name))
	}
	return people, rows.Err()
}

// MatchPeople returns the first limit people for the expression, the most credited
// first and equal ones by id.
func (ix *Index) MatchPeople(ctx context.Context, expression string, limit int) ([]Person, error) {
	// Their names are read by place afterwards. A join would have to be told which
	// table goes first.
	people, err := ix.persons(ctx, `SELECT f.place,(SELECT name FROM persons WHERE place=f.place) FROM
		(SELECT rowid AS place FROM people WHERE people MATCH ? ORDER BY rowid LIMIT ?) f`, expression, limit)
	if err != nil {
		return nil, fmt.Errorf("searchfile: match people %s: %w", expression, err)
	}
	return people, nil
}

// People is how many people the file has. It reads them all: it is for the log after
// the file was made.
func (ix *Index) People(ctx context.Context) (n int) {
	_ = ix.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM places`).Scan(&n)
	return n
}

// PeopleAfter returns the people in the file with an id after one and up to another,
// by id.
func (ix *Index) PeopleAfter(ctx context.Context, after, until int64) ([]Person, error) {
	return ix.persons(ctx, `SELECT p.place,p.name FROM places l CROSS JOIN persons p ON p.place=l.place WHERE l.id>? AND l.id<=? ORDER BY l.id`, after, until)
}

// Strangers returns those of ids that the file has not.
func (ix *Index) Strangers(ctx context.Context, ids []int64) ([]int64, error) {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	var strangers []int64
	for chunk := range slices.Chunk(ids, 500) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := ix.db.QueryContext(ctx, `SELECT id FROM places WHERE id IN (?`+strings.Repeat(",?", len(chunk)-1)+`)`, args...)
		if err != nil {
			return nil, err
		}
		known := map[int64]bool{}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			known[id] = true
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for _, id := range chunk {
			if !known[id] {
				strangers = append(strangers, id)
			}
		}
	}
	return strangers, nil
}
