// Package searchfile keeps the names of the catalogue's titles in a file of
// its own, and the few numbers that rank them in memory.
//
// The file is a copy that answers one question: which titles have a name with
// these words. It never decides what a viewer may see, and it can be thrown
// away at any time: whoever fills it (package catalog) then fills it again from
// the database, and search answers without it until then.
//
// One FTS5 table holds a document for each name of a title. A document is the
// name's words and a few tokens with a mark in front: the name run together
// (Whole), the same without its article (Short), the name of a film's series
// (Series) and the parts of names in scripts without spaces (Part). Nothing in
// the file changes when a popularity does.
package searchfile

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/datafs"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// The marks. A word never begins with one: folded names have only letters and
// digits.
const (
	Whole  = "="
	Short  = "~"
	Series = "#"
	Part   = "^"
	marks  = Whole + Short + Series + Part
)

// form is the version of the tables. A file of another form, or whose names
// were folded by other rules (Language.Form), is built anew.
const form = "6"

// Kind is what a title is, as a bit.
type Kind uint8

const (
	Movie Kind = 1 << iota
	Show
	Season
	Episode
	// Hidden is a title that no search finds: it has no names here. The file only
	// knows that there is one.
	Hidden

	// held is kept beside the kind: Title.Library.
	held Kind = 1 << 7
)

// A name's rowid is its title's key times slots, plus the name's place. The
// title's own names (Title.Own) come first.
const (
	slots    = 32
	ownSlots = 8
	// MaxNames is how many names of one title are kept, its own among them.
	MaxNames = slots - ownSlots
)

// Title is what the index knows of a title. Own are its own names and Other the
// names it has elsewhere, as folded words with a space between them.
type Title struct {
	Key    int64
	Kind   Kind
	Year   int
	Rank   int   // popularity, in thousandths of a score
	Series int64 // the collection a film belongs to
	Rating int   // its certificate as a number, 0 for none
	// Library is a title of the browsable catalogue. Others are stored because a list
	// or a search showed them once.
	Library bool
	// Popularity alone, as the catalogue has it.
	Popularity float64
	Own        []string
	Other      []string
}

func (t *Title) kept() Kind {
	if t.Library {
		return t.Kind | held
	}
	return t.Kind
}

// Language tells the index what only the catalogue's folding of names knows.
type Language struct {
	// Form changes whenever a name is folded or taken apart in another way.
	// A name can only be taken out of the full-text table by exactly the words
	// that were put in.
	Form     string
	Article  func(word string) bool   // "the": a name is also found without it
	Unspaced func(r rune) bool        // a letter of a script without spaces
	Person   func(name string) string // the words of a person's name, and the whole behind the mark Whole
}

// Index is an open search file.
type Index struct {
	path  string
	lang  Language
	db    *sql.DB
	write sync.Mutex
	snap  atomic.Pointer[Snapshot]
	state State
	sets  sets
	saved map[string][]uint64 // of each saved part, its blocks' sums
	pages atomic.Int64
}

// State is what the file says of itself. Positions are those of the database's
// journal of changed titles.
//
// The database and the file cannot commit together, and either can be put back
// from an older copy by itself. So both carry the same random word, and it
// changes as the file goes on: the database takes Next, then the file takes it
// for Word. A database that has neither is not the one this file followed. One
// that has Word may have been put back to any time since the file took it: the
// changes since Since are read again, and the titles written since (Written).
type State struct {
	Ready   bool // filled completely
	Word    int64
	Next    int64
	Since   int64 // Applied when the file took Word
	Applied int64 // every change before this position is in the file
	Saved   int64 // the same for the numbers saved with SaveMemory
}

const schema = `
CREATE TABLE meta(name TEXT PRIMARY KEY, value INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE form(version TEXT NOT NULL);
CREATE TABLE titles(key INTEGER PRIMARY KEY, own INTEGER NOT NULL, names TEXT NOT NULL);
CREATE TABLE written(key INTEGER PRIMARY KEY);
CREATE TABLE counts(word TEXT PRIMARY KEY, names INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE memory(part TEXT NOT NULL, block INTEGER NOT NULL, data BLOB NOT NULL, PRIMARY KEY(part,block)) WITHOUT ROWID;
CREATE VIRTUAL TABLE names USING fts5(words, content='', detail=none, columnsize=0, prefix='1 2 3 4', tokenize="ascii tokenchars '=~#^'");
CREATE VIRTUAL TABLE vocabulary USING fts5vocab(names, row);` + peopleSchema

// ErrUseless is a file that has to be made new: it is damaged, of another form,
// or was not filled to its end.
var ErrUseless = errors.New("the search file is of no use")

// Open opens the search file at path, or an empty one in memory for "". A file
// that is missing or useless is made new; State().Ready is false until it has
// been filled. Any other failure (a full disk, a file that a virus scanner
// holds) leaves the file as it is.
func Open(ctx context.Context, path string, lang Language) (*Index, error) {
	ix, err := open(ctx, path, lang)
	if err == nil && (ix.state.Ready || path == "") {
		return ix, nil
	}
	if err == nil {
		// New, or left over from a filling that was cut off.
		_ = ix.Close()
	} else if !errors.Is(err, ErrUseless) && !Damaged(err) {
		return nil, err
	}
	if err := Remove(path); err != nil {
		return nil, err
	}
	return open(ctx, path, lang)
}

// Remove deletes the search file at path.
func Remove(path string) error {
	var errs []error
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func open(ctx context.Context, path string, lang Language) (_ *Index, err error) {
	dsn := ":memory:"
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
		journal := "wal"
		info, err := datafs.Inspect(filepath.Dir(path))
		if err != nil {
			return nil, err
		}
		if datafs.SQLiteNeedsRollbackJournal(info) {
			journal = "delete"
		}
		dsn = fileURI(path) + "?_pragma=page_size(8192)&_pragma=busy_timeout(10000)&_pragma=journal_mode(" + journal + ")&_pragma=synchronous(normal)&_pragma=cache_size(-8192)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = db.Close()
		}
	}()
	if path == "" {
		// The database lasts as long as its one connection.
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(4)
	}
	ix := &Index{path: path, lang: lang, db: db}
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema`).Scan(&tables); err != nil {
		return nil, err
	}
	if tables == 0 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO form(version) VALUES(?)`, form+"/"+lang.Form); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	var version string
	if err := db.QueryRowContext(ctx, `SELECT (SELECT version FROM form)`).Scan(&version); err != nil {
		if ctx.Err() == nil && strings.Contains(err.Error(), "no such table") {
			err = errors.Join(ErrUseless, err)
		}
		return nil, err
	}
	if version != form+"/"+lang.Form {
		return nil, fmt.Errorf("%w: its form is %q", ErrUseless, version)
	}
	if err := ix.readState(ctx); err != nil {
		return nil, err
	}
	ix.snap.Store(emptySnapshot())
	return ix, nil
}

// fileURI is path as SQLite's URI, on Windows too.
func fileURI(path string) string {
	path = filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" || len(path) > 1 && path[1] == ':' {
		path = "/" + path
	}
	return "file:" + strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
}

// Size is how many bytes the file has, 0 in memory.
func (ix *Index) Size() (bytes int64) {
	for _, part := range []string{"", "-wal"} {
		if info, err := os.Stat(ix.path + part); ix.path != "" && err == nil {
			bytes += info.Size()
		}
	}
	return bytes
}

// Path is where the file is, or "".
func (ix *Index) Path() string { return ix.path }

// ReadThrough reads the file once from front to back. The system keeps what it
// can of it, and gives it up when it needs the memory. A search with nothing in
// memory asks for some fifty places of the file, each a turn of a slow disk's
// arm; in a row the whole file takes that disk a second or two.
func (ix *Index) ReadThrough(ctx context.Context) error {
	if ix.path == "" {
		return nil
	}
	f, err := os.Open(ix.path)
	if err != nil {
		return err
	}
	defer f.Close()
	piece := make([]byte, 1<<20)
	for ctx.Err() == nil {
		if _, err := f.Read(piece); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
	return ctx.Err()
}

// Close closes the file.
func (ix *Index) Close() error {
	if ix == nil {
		return nil
	}
	return ix.db.Close()
}

// Damaged reports an error that says the file cannot be read any more.
func Damaged(err error) bool {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Code() & 0xff {
	case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
		return true
	}
	return false
}

func (ix *Index) readState(ctx context.Context) error {
	rows, err := ix.db.QueryContext(ctx, `SELECT name,value FROM meta`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var value int64
		if err := rows.Scan(&name, &value); err != nil {
			return err
		}
		switch name {
		case "ready":
			ix.state.Ready = value != 0
		case "word":
			ix.state.Word = value
		case "next":
			ix.state.Next = value
		case "since":
			ix.state.Since = value
		case "applied":
			ix.state.Applied = value
		case "saved":
			ix.state.Saved = value
		}
	}
	return rows.Err()
}

func writeState(ctx context.Context, tx *sql.Tx, s State) error {
	ready := int64(0)
	if s.Ready {
		ready = 1
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO meta(name,value) VALUES('ready',?),('word',?),('next',?),('since',?),('applied',?),('saved',?)
		ON CONFLICT(name) DO UPDATE SET value=excluded.value`, ready, s.Word, s.Next, s.Since, s.Applied, s.Saved)
	return err
}

// State returns what the file says of itself.
func (ix *Index) State() State {
	ix.write.Lock()
	defer ix.write.Unlock()
	return ix.state
}

// Written returns the titles that were written since the file took its word.
func (ix *Index) Written(ctx context.Context) ([]int64, error) {
	rows, err := ix.db.QueryContext(ctx, `SELECT key FROM written ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []int64
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
