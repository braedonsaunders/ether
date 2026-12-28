package searchfile

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"slices"
	"strings"
)

// document is what the full-text table holds of a name.
func (l Language) document(words string, series bool) string {
	terms := strings.Fields(words)
	if len(terms) == 0 {
		return ""
	}
	whole, short := strings.Join(terms, ""), ""
	if len(terms) > 1 && l.Article(terms[0]) {
		short = strings.Join(terms[1:], "")
	}
	if series {
		if short != "" {
			return Series + whole + " " + Series + short
		}
		return Series + whole
	}
	var b strings.Builder
	b.WriteString(strings.Join(terms, " ") + " " + Whole + whole)
	if short != "" {
		b.WriteString(" " + Short + short)
	}
	for _, term := range terms {
		for _, part := range l.Parts(term) {
			b.WriteString(" " + Part + part)
		}
	}
	return b.String()
}

// Parts are the pieces of one and two letters by which a word of a script
// without spaces is found in the middle.
func (l Language) Parts(word string) []string {
	if !strings.ContainsFunc(word, l.Unspaced) {
		return nil
	}
	var out []string
	runes := []rune(word)
	for i := range runes {
		for n := 1; n <= 2 && i+n <= len(runes); n++ {
			if part := runes[i : i+n]; slices.ContainsFunc(part, l.Unspaced) && !slices.Contains(out, string(part)) {
				out = append(out, string(part))
			}
		}
	}
	return out
}

// countWords adds by to the names of each word of a document.
func countWords(counts map[string]int, document string, by int) {
	seen := make([]string, 0, 8)
	for _, token := range strings.Fields(document) {
		if strings.IndexByte(marks, token[0]) < 0 && !slices.Contains(seen, token) {
			seen = append(seen, token)
			counts[token] += by
		}
	}
}

// kept is a title's names as the file stores them: its own first.
func kept(t Title) (own int, names []string) {
	add := func(list []string, limit int) {
		for _, name := range list {
			name = strings.Join(strings.Fields(name), " ")
			if name != "" && len(names) < limit && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	add(t.Own, ownSlots)
	own = len(names)
	add(t.Other, MaxNames)
	return own, names
}

func rowid(key int64, own, at int) int64 {
	if at >= own {
		at += ownSlots - own
	}
	return key*slots + int64(at)
}

// batchWriter writes names inside one transaction.
type batchWriter struct {
	ix     *Index
	tx     *sql.Tx
	stored *sql.Stmt // a title's names, nil while filling
	insert *sql.Stmt
	remove *sql.Stmt
	keep   *sql.Stmt
	forget *sql.Stmt
	counts map[string]int
	moved  bool // a name changed
}

func (ix *Index) begin(ctx context.Context, filling bool) (_ *batchWriter, err error) {
	w := &batchWriter{ix: ix, counts: map[string]int{}}
	if w.tx, err = ix.db.BeginTx(ctx, nil); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = w.tx.Rollback()
		}
	}()
	for _, s := range []struct {
		to  **sql.Stmt
		sql string
	}{
		{&w.stored, `SELECT own,names FROM titles WHERE key=?`},
		{&w.insert, `INSERT INTO names(rowid,words) VALUES(?,?)`},
		{&w.remove, `INSERT INTO names(names,rowid,words) VALUES('delete',?,?)`},
		{&w.keep, `INSERT INTO titles(key,own,names) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET own=excluded.own,names=excluded.names`},
		{&w.forget, `DELETE FROM titles WHERE key=?`},
	} {
		if *s.to, err = w.tx.PrepareContext(ctx, s.sql); err != nil {
			return nil, err
		}
	}
	if filling {
		w.stored = nil
	}
	return w, nil
}

// put stores the names of key, or takes them out when there are none. It writes
// only what differs from the file.
func (w *batchWriter) put(ctx context.Context, key int64, own int, names []string, series bool) error {
	text := strings.Join(names, "\n")
	if w.stored != nil {
		var hadOwn int
		var had string
		err := w.stored.QueryRowContext(ctx, key).Scan(&hadOwn, &had)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case hadOwn == own && had == text:
			return nil
		default:
			w.moved = true
			for i, name := range strings.Split(had, "\n") {
				document := w.ix.lang.document(name, series)
				if _, err := w.remove.ExecContext(ctx, rowid(key, hadOwn, i), document); err != nil {
					return err
				}
				countWords(w.counts, document, -1)
			}
			if len(names) == 0 {
				_, err := w.forget.ExecContext(ctx, key)
				return err
			}
		}
	}
	if len(names) == 0 {
		return nil
	}
	w.moved = true
	for i, name := range names {
		document := w.ix.lang.document(name, series)
		if _, err := w.insert.ExecContext(ctx, rowid(key, own, i), document); err != nil {
			return err
		}
		if w.stored != nil {
			countWords(w.counts, document, 1)
		}
	}
	_, err := w.keep.ExecContext(ctx, key, own, text)
	return err
}

func (w *batchWriter) putSeries(ctx context.Context, id int64, name string) error {
	var names []string
	if name = strings.Join(strings.Fields(name), " "); name != "" {
		names = []string{name}
	}
	return w.put(ctx, -id, len(names), names, true)
}

// Batch is a set of changes the file takes in one commit.
type Batch struct {
	// Titles that changed. One with Kind 0 is gone.
	Titles []Title
	// Series are the collections whose name changed, "" for one that is gone.
	Series map[int64]string
	// People are those to look at: written is what the file does not have so.
	People []Person
	// Applied says how far the file has come with this batch.
	Applied int64
}

// Apply writes a batch and shows it to the searches that begin after it. A power
// cut can lose the last batches; State().Applied then says so.
func (ix *Index) Apply(ctx context.Context, b Batch) error {
	ix.write.Lock()
	defer ix.write.Unlock()
	w, err := ix.begin(ctx, false)
	if err != nil {
		return err
	}
	defer w.tx.Rollback()
	slices.SortFunc(b.Titles, func(a, b Title) int { return int(min(max(a.Key-b.Key, -1), 1)) })
	for _, t := range b.Titles {
		own, names := kept(t)
		if t.Kind == 0 {
			own, names = 0, nil
		}
		if err := w.put(ctx, t.Key, own, names, false); err != nil {
			return err
		}
		if _, err := w.tx.ExecContext(ctx, `INSERT OR IGNORE INTO written(key) VALUES(?)`, t.Key); err != nil {
			return err
		}
	}
	for id, name := range b.Series {
		if err := w.putSeries(ctx, id, name); err != nil {
			return err
		}
	}
	if err := ix.putPeople(ctx, w.tx, b.People); err != nil {
		return err
	}
	// The words in memory are saved once in a while; until then this is what
	// has changed since.
	for word, names := range w.counts {
		if names == 0 {
			continue
		}
		if _, err := w.tx.ExecContext(ctx, `INSERT INTO counts(word,names) VALUES(?,?) ON CONFLICT(word) DO UPDATE SET names=names+excluded.names`, word, names); err != nil {
			return err
		}
	}
	state := ix.state
	state.Applied = b.Applied
	if err := writeState(ctx, w.tx, state); err != nil {
		return err
	}
	if err := w.tx.Commit(); err != nil {
		return err
	}
	ix.state = state
	s := ix.snap.Load()
	ix.snap.Store(s.with(b.Titles, s.words.with(w.counts), w.moved).at(b.Applied))
	return nil
}

// TakeWord makes Next the file's word, after the database took it, and next the
// one that follows.
func (ix *Index) TakeWord(ctx context.Context, next int64) error {
	ix.write.Lock()
	defer ix.write.Unlock()
	state := ix.state
	state.Word, state.Next, state.Since = state.Next, next, state.Applied
	return ix.commitState(ctx, state, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM written`)
		return err
	})
}

// commitState writes state, and more with it, and returns when a power cut can
// no longer undo it or anything written before.
func (ix *Index) commitState(ctx context.Context, state State, more func(*sql.Tx) error) error {
	conn, err := ix.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if ix.path != "" {
		if _, err := conn.ExecContext(ctx, `PRAGMA synchronous=EXTRA`); err != nil {
			return err
		}
		defer conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA synchronous=NORMAL`)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if more != nil {
		if err := more(tx); err != nil {
			return err
		}
	}
	if err := writeState(ctx, tx, state); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	ix.state = state
	return nil
}

// Rewind makes the file ask for the changes from an earlier position again.
// Reading a title twice changes nothing.
func (ix *Index) Rewind(ctx context.Context, applied int64) error {
	ix.write.Lock()
	defer ix.write.Unlock()
	if applied >= ix.state.Applied {
		return nil
	}
	state := ix.state
	state.Applied, state.Saved = applied, min(state.Saved, applied)
	s := ix.snap.Load()
	ix.snap.Store(s.at(min(s.applied, applied)))
	return ix.commitState(ctx, state, nil)
}

// SeriesNames returns the names of the film series in the file.
func (ix *Index) SeriesNames(ctx context.Context) (map[int64]string, error) {
	rows, err := ix.db.QueryContext(ctx, `SELECT -key,names FROM titles WHERE key<0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		names[id] = name
	}
	return names, rows.Err()
}

// Fill fills an empty file from a database that has the word state.Word and
// whose journal stands at state.Applied. next returns the titles after a key, in key order,
// and none at the end; people gives everybody, the most credited first and equal ones
// by id. A file that is not Ready afterwards is no use.
//
// While it is being filled a search finds what is in it so far. shown is called each
// time that there is more: early, then each time it has grown fourfold, and when all
// films and shows are in.
func (ix *Index) Fill(ctx context.Context, state State, series map[int64]string, next func(ctx context.Context, after int64) ([]Title, error),
	people func(ctx context.Context, take func(Person) error) error, shown func()) error {
	ix.write.Lock()
	defer ix.write.Unlock()
	if ix.state.Ready {
		return errors.New("searchfile: the file is filled already")
	}
	// Until it is ready the file is worth nothing after a power cut.
	if _, err := ix.db.ExecContext(ctx, `INSERT INTO names(names,rank) VALUES('hashsize',33554432)`); err != nil {
		return err
	}
	fill := func(write func(w *batchWriter) error) error {
		w, err := ix.begin(ctx, true)
		if err != nil {
			return err
		}
		defer w.tx.Rollback()
		if err := write(w); err != nil {
			return err
		}
		return w.tx.Commit()
	}
	if err := fill(func(w *batchWriter) error {
		for id, name := range series {
			if err := w.putSeries(ctx, id, name); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	s := &Snapshot{names: namesNumber.Add(1)}
	last := int64(-1) << 62
	many, roots := showFirst, false
	show := func() error {
		words, err := ix.readVocabulary(ctx)
		if err != nil {
			return err
		}
		part := *s
		part.words, part.names, part.part = words, namesNumber.Add(1), true
		ix.snap.Store(&part)
		shown()
		return nil
	}
	for {
		titles, err := next(ctx, last)
		if err != nil {
			return err
		}
		if shown != nil && len(s.keys) > 0 {
			inFull := !roots && (len(titles) == 0 || titles[0].Kind&(Movie|Show) == 0 && titles[0].Kind != Hidden)
			if roots = roots || inFull; inFull || len(s.keys) >= many {
				many = 4 * len(s.keys)
				if err := show(); err != nil {
					return err
				}
			}
		}
		if len(titles) == 0 {
			break
		}
		if err := fill(func(w *batchWriter) error {
			for _, t := range titles {
				if t.Key <= last {
					return fmt.Errorf("searchfile: title %d came after %d", t.Key, last)
				}
				last = t.Key
				if t.Kind == 0 {
					continue
				}
				own, names := kept(t)
				if err := w.put(ctx, t.Key, own, names, false); err != nil {
					return err
				}
				s.keys = append(s.keys, t.Key)
				s.kind = append(s.kind, t.kept())
				s.year = append(s.year, small(t.Year))
				s.rank = append(s.rank, small(t.Rank))
				s.series = append(s.series, t.Series)
				s.rating = append(s.rating, tiny(t.Rating))
				s.known = append(s.known, popular(t.Popularity))
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, q := range []string{`INSERT INTO names(names) VALUES('optimize')`, `INSERT INTO names(names,rank) VALUES('hashsize',1048576)`} {
		if _, err := ix.db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	if people != nil {
		if err := ix.fillPeople(ctx, people); err != nil {
			return err
		}
	}
	words, err := ix.readVocabulary(ctx)
	if err != nil {
		return err
	}
	s.words = words
	state.Ready, state.Since, state.Saved = true, state.Applied, state.Applied
	ix.snap.Store(s.at(state.Applied))
	if err := ix.saveMemory(ctx, state); err != nil {
		return err
	}
	if ix.path != "" {
		_, _ = ix.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return nil
}

func (ix *Index) readVocabulary(ctx context.Context) (*vocabulary, error) {
	rows, err := ix.db.QueryContext(ctx, `SELECT term,doc FROM vocabulary`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var b vocabularyBuilder
	for rows.Next() {
		var term string
		var names uint32
		if err := rows.Scan(&term, &names); err != nil {
			return nil, err
		}
		if strings.IndexByte(marks, term[0]) < 0 {
			b.add(term, names)
		}
	}
	return b.done(), rows.Err()
}

// SaveMemory writes the numbers and words that are in memory into the file, so
// that the next start reads them there instead of asking the database for every
// title. Only what differs from the last time is written. It returns the
// position they belong to.
func (ix *Index) SaveMemory(ctx context.Context) (int64, error) {
	ix.write.Lock()
	defer ix.write.Unlock()
	if !ix.state.Ready || ix.state.Saved == ix.state.Applied {
		return ix.state.Saved, nil
	}
	state := ix.state
	state.Saved = state.Applied
	return state.Saved, ix.saveMemory(ctx, state)
}

// showFirst is after how many titles a new file begins to answer.
const showFirst = 10_000

const memoryBlock = 1 << 20

// parts are what is saved of a snapshot.
func (s *Snapshot) parts() ([]part, error) {
	counts := make([]uint32, s.words.len())
	for i := range counts {
		counts[i] = s.words.before[i+1] - s.words.before[i]
	}
	parts := []part{{name: "keys", of: s.keys}, {name: "kind", of: s.kind}, {name: "year", of: s.year}, {name: "rank", of: s.rank}, {name: "series", of: s.series}, {name: "rating", of: s.rating}, {name: "popularity", of: s.known},
		{name: "words", of: []byte(s.words.text)}, {name: "offsets", of: s.words.offsets}, {name: "names", of: counts}}
	for i, p := range parts {
		var err error
		if parts[i].data, err = binary.Append(nil, binary.LittleEndian, p.of); err != nil {
			return nil, err
		}
	}
	return parts, nil
}

type part struct {
	name string
	of   any
	data []byte
}

var blockSeed = maphash.MakeSeed()

func (p part) sums() []uint64 {
	var sums []uint64
	for block := range slices.Chunk(p.data, memoryBlock) {
		sums = append(sums, maphash.Bytes(blockSeed, block))
	}
	return sums
}

func (ix *Index) saveMemory(ctx context.Context, state State) error {
	parts, err := ix.snap.Load().parts()
	if err != nil {
		return err
	}
	saved := make(map[string][]uint64, len(parts))
	if err := ix.commitState(ctx, state, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM counts`); err != nil {
			return err
		}
		for _, p := range parts {
			had := ix.saved[p.name]
			saved[p.name] = p.sums()
			for i, sum := range saved[p.name] {
				if i < len(had) && had[i] == sum {
					continue
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO memory(part,block,data) VALUES(?,?,?) ON CONFLICT(part,block) DO UPDATE SET data=excluded.data`,
					p.name, i, p.data[i*memoryBlock:min(len(p.data), (i+1)*memoryBlock)]); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory WHERE part=? AND block>=?`, p.name, len(saved[p.name])); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	ix.saved = saved
	return nil
}

// LoadMemory reads back what SaveMemory wrote, and the words that changed since.
// The changes of titles since State().Saved have to be applied again.
func (ix *Index) LoadMemory(ctx context.Context) error {
	ix.write.Lock()
	defer ix.write.Unlock()
	if !ix.state.Ready {
		return errors.New("searchfile: the file is not filled")
	}
	parts := map[string]*bytes.Buffer{}
	rows, err := ix.db.QueryContext(ctx, `SELECT part,data FROM memory ORDER BY part,block`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var data []byte
		if err := rows.Scan(&name, &data); err != nil {
			return err
		}
		if parts[name] == nil {
			parts[name] = &bytes.Buffer{}
		}
		parts[name].Write(data)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	size := func(name string) int {
		if parts[name] == nil {
			return 0
		}
		return parts[name].Len()
	}
	n, w := size("keys")/8, size("names")/4
	if size("kind") != n || size("year") != 2*n || size("rank") != 2*n || size("series") != 8*n || size("rating") != n || size("popularity") != 2*n || size("offsets") != 4*(w+1) {
		return errors.New("searchfile: the saved numbers do not fit together")
	}
	s := &Snapshot{keys: make([]int64, n), kind: make([]Kind, n), year: make([]uint16, n), rank: make([]uint16, n), series: make([]int64, n), rating: make([]uint8, n), known: make([]uint16, n),
		names: namesNumber.Add(1)}
	offsets, counts := make([]uint32, w+1), make([]uint32, w)
	for _, part := range []struct {
		name string
		to   any
	}{{"keys", s.keys}, {"kind", s.kind}, {"year", s.year}, {"rank", s.rank}, {"series", s.series}, {"rating", s.rating}, {"popularity", s.known}, {"offsets", offsets}, {"names", counts}} {
		if parts[part.name] == nil {
			continue
		}
		if _, err := binary.Decode(parts[part.name].Bytes(), binary.LittleEndian, part.to); err != nil {
			return err
		}
	}
	var text string
	if parts["words"] != nil {
		text = parts["words"].String()
	}
	var b vocabularyBuilder
	b.text.Grow(len(text))
	for i, names := range counts {
		if offsets[i] > offsets[i+1] || int(offsets[i+1]) > len(text) {
			return errors.New("searchfile: the saved words do not fit together")
		}
		b.add(text[offsets[i]:offsets[i+1]], names)
	}
	changes, err := ix.changedCounts(ctx)
	if err != nil {
		return err
	}
	s.words = b.done()
	ix.saved = make(map[string][]uint64, len(parts))
	for name, data := range parts {
		ix.saved[name] = part{data: data.Bytes()}.sums()
	}
	s.words = s.words.with(changes)
	ix.snap.Store(s.at(ix.state.Saved))
	return nil
}

func (ix *Index) changedCounts(ctx context.Context) (map[string]int, error) {
	rows, err := ix.db.QueryContext(ctx, `SELECT word,names FROM counts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	changes := map[string]int{}
	for rows.Next() {
		var word string
		var names int
		if err := rows.Scan(&word, &names); err != nil {
			return nil, err
		}
		changes[word] = names
	}
	return changes, rows.Err()
}
