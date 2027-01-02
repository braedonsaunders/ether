package catalog

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// The search file (package searchfile) is filled from the catalogue once and
// then follows it: the journal of changed titles (title_changes.go) names the
// titles, and their names, year, kind and popularity are read again.
//
// Each server has a file of its own, on PostgreSQL too, and its own row among
// the journal's readers. The row's position is that of the numbers saved in the
// file, so the journal keeps whatever a server needs after a crash. Its name
// carries the day it was last seen (by the database's clock): a server that
// stays away for searchConsumerDays loses its row, the journal is cleared
// without it, and it fills a new file when it comes back.
const (
	searchConsumerPrefix = "search:"
	searchConsumerDays   = 7

	searchFileName = "search.db"
	// How many titles are read and written at a time.
	searchFillBatch   = 2000
	searchFollowBatch = 2000
	// The database takes the file's word this often while titles change, and
	// the numbers in memory are saved this often.
	searchWordEvery = 30 * time.Second
	searchSaveEvery = time.Hour
	// The worker looks for changes this often, and after changes that no
	// search could notice (popularities) less often.
	searchLookEvery  = 2 * time.Second
	searchRanksEvery = 10 * time.Second
	// What failed (a full disk) is tried again after a rest that grows to
	// searchRestMost. A file that has failed for searchFileGivenUp is made new.
	searchRestFirst   = 10 * time.Second
	searchRestMost    = 10 * time.Minute
	searchFileGivenUp = 10 * time.Minute
	// Registering among the journal's readers waits for PostgreSQL's writers;
	// on a server that is syncing it is tried again soon, though not at once:
	// while it waits it holds others up.
	searchLockRest = 30 * time.Second
	// searchWaitsForWriter is how long a search waits when a new file waits for the writer.
	searchWaitsForWriter = time.Second
)

// searchNamesForm changes whenever searchWords, isSearchArticle or
// isUnspacedSearchRune treat some name in another way: every search file is
// then made anew (TestSearchNamesFormKeepsPace).
const searchNamesForm = "1"

// searchLanguage is what the file has to know of the folding of names.
var searchLanguage = searchfile.Language{Form: searchNamesForm, Article: isSearchArticle, Unspaced: isUnspacedSearchRune, Person: personDocument}

var searchKinds = map[string]searchfile.Kind{
	string(core.TypeMovie): searchfile.Movie, string(core.TypeShow): searchfile.Show,
	string(core.TypeSeason): searchfile.Season, string(core.TypeEpisode): searchfile.Episode,
}

// searchFile is the catalogue's search file and the work of keeping it.
type searchFile struct {
	onDisk bool // or in memory
	node   string

	mu    sync.Mutex // one opens, fills or follows at a time
	path  string     // mu
	index atomic.Pointer[searchfile.Index]
	name  string // of this server's row among the journal's readers

	// opening ends when the file answers, or cannot. It is nil before the first try.
	opening atomic.Pointer[chan struct{}]
	answers sync.Mutex // one closes it

	// doubtful are the titles, ascending, in which the file may be ahead of the database
	// (readDoubtfulTitles), and nil when there are none.
	doubtful  atomic.Pointer[[]int64]
	asked     atomic.Int64 // when somebody last searched
	stoodBack bool         // mu; the work of this look has waited for people
	ahead     seenAhead    // mu
	released  atomic.Int64 // the journal before this position is not needed any more
	lap       peopleLap    // mu
	closed    bool         // mu
	held      atomic.Bool  // HoldSearchFile
	starting  atomic.Bool
	restUntil atomic.Int64
	round     searchRound
	changed   changedKeys
	gen       uint64 // the catalogue's write generation at the last look
	looked    time.Time
	ranked    time.Time // the last look found only popularities
	worded    time.Time
	saved     time.Time
	rest      time.Duration
	failing   time.Time // the first failure since the last success
}

// searchRound is where a PostgreSQL server is in the changes since its
// position. A position there is a transaction, and one transaction can change
// more titles than a turn takes, so the titles are read in key order and the
// position moves when all are in.
type searchRound struct {
	open  bool
	next  int64 // the position when all are in
	after int64 // the last key read
	// seen are the titles taken in since the position, with the transaction
	// that changed them: while a long one runs (a backup) the position stands
	// still, and they would be read again at every look.
	seen map[int64]int64
}

// searchSeenMost bounds that memory. Past it titles are read again.
const searchSeenMost = 500_000

// WithSearchFile puts the search file into dir. node tells the servers of one
// database apart.
func WithSearchFile(dir, node string) Option {
	return func(c *Catalog) {
		c.searchFile.onDisk, c.searchFile.path, c.searchFile.node = true, filepath.Join(dir, searchFileName), node
	}
}

// errSearchFileLost says that the database is not, or no longer, the one the
// file followed.
var errSearchFileLost = errors.New("the search file belongs to another state of the database")

// namesIndex returns the search file, or nil while it is being filled. In
// memory (tests and tools) it is filled here and now.
func (c *Catalog) namesIndex(ctx context.Context) (*searchfile.Index, error) {
	f := &c.searchFile
	if f.held.Load() {
		return nil, nil
	}
	f.asked.Store(time.Now().UnixNano())
	if ix := f.index.Load(); ix != nil {
		return c.sayWhetherWhole(ctx, ix), nil
	}
	if f.onDisk {
		c.startSearchFile(ctx)
		opening := f.opening.Load()
		if opening == nil {
			return nil, nil
		}
		// A few seconds, in which the disk belongs to the file. Any other way to
		// answer would take longer beside that.
		select {
		case <-*opening:
			return c.sayWhetherWhole(ctx, f.index.Load()), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if ix := f.index.Load(); ix != nil {
		return ix, nil
	}
	if f.closed || time.Now().UnixNano() < f.restUntil.Load() {
		return nil, nil
	}
	if err := c.openSearchFile(ctx); errors.Is(err, errSearchReaderBusy) && ctx.Err() == nil {
		// As with a file: it is tried again later, and until then answered without it.
		f.restUntil.Store(time.Now().Add(searchLockRest).UnixNano())
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return f.index.Load(), nil
}

// sayWhetherWhole lets whoever asks a file that is still being filled know that more is
// coming.
func (c *Catalog) sayWhetherWhole(ctx context.Context, ix *searchfile.Index) *searchfile.Index {
	if ix != nil && ix.Snapshot().Part() {
		core.SearchPendingFrom(ctx).Mark()
	}
	return ix
}

// searchFileInPart reports that the file is still being filled.
func (c *Catalog) searchFileInPart() bool {
	ix := c.searchFile.index.Load()
	return ix != nil && ix.Snapshot().Part()
}

// OpenSearchFile begins to open the search file, before other work of this start wants
// the disk. Searches wait for it.
func (c *Catalog) OpenSearchFile() {
	if c.searchFile.onDisk {
		c.startSearchFile(context.Background())
	}
}

// answersNow lets go of the searches that wait for the file.
func (f *searchFile) answersNow() {
	f.answers.Lock()
	defer f.answers.Unlock()
	if opening := f.opening.Load(); opening != nil {
		select {
		case <-*opening:
		default:
			close(*opening)
		}
	}
}

// startSearchFile opens the file, or fills a new one, behind the server.
func (c *Catalog) startSearchFile(ctx context.Context) {
	f := &c.searchFile
	if f.index.Load() != nil || time.Now().UnixNano() < f.restUntil.Load() || !f.starting.CompareAndSwap(false, true) {
		return
	}
	if !c.beginBackground() {
		f.starting.Store(false)
		return
	}
	opening := make(chan struct{})
	f.opening.Store(&opening)
	go func() {
		defer c.background.Done()
		defer f.starting.Store(false)
		defer f.answersNow()
		ctx, cancel := c.publicationLifecycleContext(ctx)
		defer cancel()
		ctx = behindSearches(ctx, standsBack{searchFillStandsBack, searchFillStandsBack})
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.index.Load() != nil || f.closed {
			return
		}
		if err := c.openSearchFile(ctx); err != nil && ctx.Err() == nil {
			rest := f.nextRest()
			if errors.Is(err, errSearchReaderBusy) {
				rest = searchLockRest
			}
			f.restUntil.Store(time.Now().Add(rest).UnixNano())
			c.log.Warn("search: the file of names could not be made; search answers without it, and it is tried again", "path", f.path, "again_in", rest, "err", err)
		} else if err == nil {
			f.rest = 0
		}
	}()
}

func (f *searchFile) nextRest() time.Duration {
	f.rest = min(max(2*f.rest, searchRestFirst), searchRestMost)
	return f.rest
}

// errSearchReaderBusy: somebody who writes did not let the registration in.
var errSearchReaderBusy = errors.New("the database's writers did not let the search in")

// openSearchFile opens the file if it goes on from where this database is, and
// else fills a new one. The caller holds searchFile.mu.
func (c *Catalog) openSearchFile(ctx context.Context) error {
	f := &c.searchFile
	began := time.Now()
	ix, err := searchfile.Open(ctx, f.path, searchLanguage)
	if spare := filepath.Join(os.TempDir(), "ether-"+f.node, searchFileName); err != nil && f.path != spare && (errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)) {
		// A data folder that is mounted for reading only. The temporary
		// folder may be empty after each start; then the file is filled again.
		c.log.Warn("search: the data folder cannot be written; the file of names goes to the temporary folder", "path", spare, "err", err)
		f.path = spare
		ix, err = searchfile.Open(ctx, f.path, searchLanguage)
	}
	if err != nil {
		return err
	}
	if ix.State().Ready {
		// Front to back, before its parts are read one by one: what is in memory lies
		// scattered in it, and from a slow disk that alone took twenty seconds. The
		// first searches find the rest of it there, too.
		if err := ix.ReadThrough(ctx); err != nil && ctx.Err() == nil {
			c.log.Info("search: could not read the file of names ahead", "err", err)
		}
		if err = c.resumeSearchFile(ctx, ix); err == nil {
			f.index.Store(ix)
			f.saved = time.Now()
			f.lap.wanted = true // what was written while nobody looked
			f.answersNow()
			c.log.Info("search: the file of names is open", "titles", ix.Snapshot().Len(), "file_mb", ix.Size()>>20, "took", time.Since(began).Round(time.Millisecond))
			return nil
		}
		if ctx.Err() != nil {
			_ = ix.Close()
			return ctx.Err()
		}
		c.log.Info("search: a new file of names is made", "why", err)
		if err := errors.Join(ix.Close(), searchfile.Remove(f.path)); err != nil {
			return err
		}
		if ix, err = searchfile.Open(ctx, f.path, searchLanguage); err != nil {
			return err
		}
	}
	if err := c.fillSearchFile(ctx, ix); err != nil {
		f.index.Store(nil)
		_ = ix.Close()
		if f.path != "" {
			err = errors.Join(err, searchfile.Remove(f.path))
		}
		return err
	}
	f.index.Store(ix)
	f.saved = time.Now()
	c.log.Info("search: the file of names is filled", "titles", ix.Snapshot().Len(), "people", ix.People(ctx), "file_mb", ix.Size()>>20, "memory_mb", ix.Snapshot().Bytes()>>20, "took", time.Since(began).Round(time.Millisecond))
	return nil
}

// searchReader is this server's row among the journal's readers.
type searchReader struct {
	name     string
	position int64
	word     int64
}

func (c *Catalog) searchReaderPrefix() string { return searchConsumerPrefix + c.searchFile.node + "@" }

func (c *Catalog) readSearchReader(ctx context.Context) (*searchReader, error) {
	var r searchReader
	prefix := c.searchReaderPrefix()
	err := c.db.QueryRowContext(ctx, `SELECT name,pos,epoch FROM `+titleChangeConsumers+` WHERE substr(name,1,?)=? ORDER BY pos DESC LIMIT 1`,
		len(prefix), prefix).Scan(&r.name, &r.position, &r.word)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

// databaseDay is the day by the database's clock, one for all its servers.
func (c *Catalog) databaseDay(ctx context.Context) (day int64, err error) {
	query := `SELECT CAST(strftime('%s','now') AS INTEGER)/86400`
	if store.DialectOf(c.db) == store.Postgres {
		query = `SELECT CAST(EXTRACT(EPOCH FROM now()) AS BIGINT)/86400`
	}
	return day, c.db.QueryRowContext(ctx, query).Scan(&day)
}

// newSearchWord is a word that no other state of a database has.
func newSearchWord() int64 { return rand.Int64N(1<<62) + 1 }

// fillSearchFile reads every title into an empty file. The journal is followed
// from before the first read, so what changes meanwhile is read again after it.
func (c *Catalog) fillSearchFile(ctx context.Context, ix *searchfile.Index) error {
	f := &c.searchFile
	// This writes to the database. Whoever holds the writer for long keeps the file waiting,
	// and not those who search: they are answered without it.
	late := time.AfterFunc(searchWaitsForWriter, f.answersNow)
	defer late.Stop()
	registering, done := ctx, func() {}
	if !f.onDisk { // it is made within the search
		registering, done = context.WithTimeout(ctx, searchWaitsForWriter)
	}
	defer done()
	day, err := c.databaseDay(ctx)
	if err != nil {
		return err
	}
	prefix := c.searchReaderPrefix()
	if _, err := c.db.ExecContext(registering, `DELETE FROM `+titleChangeConsumers+` WHERE substr(name,1,?)=?`, len(prefix), prefix); err != nil {
		return errors.Join(errSearchReaderBusy, err)
	}
	f.name = prefix + strconv.FormatInt(day, 10)
	journal := &Mirror{db: c.db}
	word, err := journal.RegisterTitleChanges(registering, f.name)
	if err != nil {
		return errors.Join(errSearchReaderBusy, err)
	}
	position, err := journal.TitleChangePosition(ctx)
	if err != nil {
		return err
	}
	if _, err := c.db.ExecContext(registering, `UPDATE `+titleChangeConsumers+` SET pos=? WHERE name=?`, position, f.name); err != nil {
		return errors.Join(errSearchReaderBusy, err)
	}
	late.Stop()
	series, err := c.searchSeries(ctx, nil)
	if err != nil {
		return err
	}
	return ix.Fill(ctx, searchfile.State{Word: word, Next: newSearchWord(), Applied: position}, series, func(ctx context.Context, after int64) ([]searchfile.Title, error) {
		if f.index.Load() != nil {
			// It answers with a part already. Before that, searches wait for this.
			if err := c.letSearchesPass(ctx); err != nil {
				return nil, err
			}
		}
		for {
			titles, last, err := c.readSearchTitles(ctx, "t.key>? ORDER BY t.key LIMIT ?", after, searchFillBatch)
			if err != nil || last == 0 || len(titles) > 0 {
				return titles, err
			}
			after = last // nothing of these kinds
		}
	}, c.everybodyCredited, func() {
		if !f.onDisk {
			return
		}
		if f.index.Swap(ix) == nil {
			c.log.Info("search: the file of names is being made, and answers with what it has", "titles", ix.Snapshot().Len())
		}
		f.answersNow()
	})
}

// resumeSearchFile takes up a file from an earlier start, or says why it
// cannot.
func (c *Catalog) resumeSearchFile(ctx context.Context, ix *searchfile.Index) error {
	reader, err := c.readSearchReader(ctx)
	if err != nil {
		return err
	}
	state := ix.State()
	if reader == nil || reader.word != state.Word && reader.word != state.Next || reader.position > state.Saved {
		return errSearchFileLost
	}
	position, err := (&Mirror{db: c.db}).TitleChangePosition(ctx)
	if err != nil {
		return err
	}
	from := state.Applied
	if reader.word == state.Word {
		from = state.Since
	}
	if position < from {
		return errSearchFileLost
	}
	if err := ix.LoadMemory(ctx); err != nil {
		return err
	}
	c.searchFile.name = reader.name
	// The database may be older than the last titles written. They are read again
	// before anything else, but nobody who searches has to wait for that: until then only
	// what the file says of these is not certain.
	if reader.word == state.Word {
		written, err := ix.Written(ctx)
		if err != nil {
			return err
		}
		c.searchFile.doubtful.Store(&written)
	}
	// The saved numbers are older than the names.
	return ix.Rewind(ctx, min(state.Saved, from))
}

// readDoubtfulTitles reads again what the file wrote since it took its word, where the
// database may have been put back to a time before.
func (c *Catalog) readDoubtfulTitles(ctx context.Context, ix *searchfile.Index) (done bool, err error) {
	f := &c.searchFile
	written := f.doubtful.Load()
	if written == nil {
		return true, nil
	}
	for left := *written; len(left) > 0; {
		some := left[:min(len(left), atOnce(ctx, searchFollowBatch))]
		if err := c.applySearchChanges(ctx, ix, some, ix.State().Applied); err != nil {
			return false, err
		}
		left = left[len(some):]
		f.doubtful.Store(&left)
		if len(left) > 0 && !c.goOn() {
			return false, nil
		}
	}
	f.doubtful.Store(nil)
	return true, nil
}

// readSearchTitles reads titles as the file keeps them, and the last key read. Of an
// adult title it keeps only that there is one.
func (c *Catalog) readSearchTitles(ctx context.Context, where string, args ...any) ([]searchfile.Title, int64, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT t.key,t.type,t.adult,t.browsable,t.year,t.popularity,t.vote_count,t.collection_id,t.content_rating_rank,t.title,t.original_title,t.english_title
		FROM catalog_titles t WHERE `+where, args...)
	if err != nil {
		return nil, 0, err
	}
	var titles []searchfile.Title
	var last int64
	for rows.Next() {
		var t searchfile.Title
		var kind, title, original, english string
		var adult, browsable, votes int
		if err := rows.Scan(&t.Key, &kind, &adult, &browsable, &t.Year, &t.Popularity, &votes, &t.Series, &t.Rating, &title, &original, &english); err != nil {
			rows.Close()
			return nil, 0, err
		}
		last = t.Key
		if t.Kind = searchKinds[kind]; t.Kind == 0 {
			continue
		}
		if adult != 0 {
			titles = append(titles, searchfile.Title{Key: t.Key, Kind: searchfile.Hidden})
			continue
		}
		t.Library = browsable == 1
		if t.Kind != searchfile.Movie {
			t.Series = 0
		}
		if t.Kind&rootKinds == 0 {
			t.Rating = 0 // a season or episode has its series', too
		}
		t.Rank = int(quantizeSearchImpactRank(t.Popularity, votes))
		t.Own = []string{foldedSearchName(title), foldedSearchName(original), foldedSearchName(english)}
		titles = append(titles, t)
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil || len(titles) == 0 {
		return nil, last, err
	}
	keys := make([]core.RatingKey, len(titles))
	for i, t := range titles {
		keys[i] = core.RatingKey(t.Key)
	}
	in, bind := c.keyMembership("key", false, keys)
	order := " ORDER BY key,title"
	if store.DialectOf(c.db) != store.Postgres {
		order = " ORDER BY key,rowid"
	}
	alts, err := c.db.QueryContext(ctx, `SELECT key,title FROM catalog_alt_titles WHERE `+in+order, bind...)
	if err != nil {
		return nil, 0, err
	}
	defer alts.Close()
	at := map[int64]int{}
	for i, t := range titles {
		at[t.Key] = i
	}
	for alts.Next() {
		var key int64
		var name string
		if err := alts.Scan(&key, &name); err != nil {
			return nil, 0, err
		}
		if t := &titles[at[key]]; t.Kind != searchfile.Hidden && len(t.Other) < searchfile.MaxNames {
			t.Other = append(t.Other, foldedSearchName(name))
		}
	}
	return titles, last, alts.Err()
}

func foldedSearchName(name string) string { return strings.Join(searchWords(name), " ") }

// searchSeries reads the names of the film series that have two films or more;
// ids that are none get "". Without ids it reads all.
func (c *Catalog) searchSeries(ctx context.Context, ids []int64) (map[int64]string, error) {
	where, args := "", []any(nil)
	names := make(map[int64]string, len(ids))
	if ids != nil {
		keys := make([]core.RatingKey, len(ids))
		for i, id := range ids {
			keys[i], names[id] = core.RatingKey(id), ""
		}
		in, bind := c.keyMembership("collection_id", false, keys)
		where, args = " AND "+in, bind
	}
	rows, err := c.db.QueryContext(ctx, `SELECT collection_id,name FROM catalog_franchises WHERE member_count>=2`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		names[id] = strings.TrimSuffix(foldedSearchName(name), " collection")
	}
	return names, rows.Err()
}

// applySearchChanges reads the titles again and writes what differs. applied is
// the position the file has then come to.
func (c *Catalog) applySearchChanges(ctx context.Context, ix *searchfile.Index, keys []int64, applied int64) error {
	titleKeys := make([]core.RatingKey, len(keys))
	for i, key := range keys {
		titleKeys[i] = core.RatingKey(key)
	}
	var titles []searchfile.Title
	var people []searchfile.Person
	for step := range slices.Chunk(titleKeys, searchStep) {
		if err := c.letSearchesPass(ctx); err != nil {
			return err
		}
		in, args := c.keyMembership("t.key", false, step)
		read, _, err := c.readSearchTitles(ctx, in, args...)
		if err != nil {
			return err
		}
		titles = append(titles, read...)
		some, err := c.newPeopleOf(ctx, ix, step)
		if err != nil {
			return err
		}
		people = append(people, some...)
	}
	found := make(map[int64]bool, len(titles))
	series := map[int64]bool{}
	for _, t := range titles {
		found[t.Key] = true
		series[t.Series] = true
	}
	s := ix.Snapshot()
	for _, key := range keys {
		if ord, ok := s.Find(key); ok {
			series[s.Series(ord)] = true
		}
		if !found[key] {
			titles = append(titles, searchfile.Title{Key: key})
		}
	}
	delete(series, 0)
	batch := searchfile.Batch{Titles: titles, People: people, Applied: applied}
	if len(series) > 0 {
		ids := make([]int64, 0, len(series))
		for id := range series {
			ids = append(ids, id)
		}
		var err error
		if batch.Series, err = c.searchSeries(ctx, ids); err != nil {
			return err
		}
	}
	// Before a search can see them. Once too often costs nothing.
	c.searchFile.changed.add(keys)
	return ix.Apply(ctx, batch)
}

// inDoubt tells of which titles the file may know something that the database does not.
// It is asked before the file.
func (f *searchFile) inDoubt() func(core.RatingKey) bool {
	written := f.doubtful.Load()
	return func(key core.RatingKey) bool {
		if written == nil {
			return false
		}
		_, found := slices.BinarySearch(*written, int64(key))
		return found
	}
}

// followSearchChanges brings the file up to the journal, at most limit titles,
// and reports whether it has come to its end. The caller holds searchFile.mu.
func (c *Catalog) followSearchChanges(ctx context.Context, ix *searchfile.Index, limit int) (bool, error) {
	if err := c.newTitlesFirst(ctx, ix); err != nil {
		return false, err
	}
	if done, err := c.readDoubtfulTitles(ctx, ix); err != nil || !done {
		return false, err
	}
	if store.DialectOf(c.db) == store.Postgres {
		return c.followPostgresSearchChanges(ctx, ix, limit)
	}
	from := ix.State().Applied
	for limit > 0 {
		page := min(limit, atOnce(ctx, searchFollowBatch))
		rows, err := c.db.QueryContext(ctx, `SELECT key,seq FROM `+titleChangesTable+` WHERE seq>=? ORDER BY seq LIMIT ?`, from, page)
		if err != nil {
			return false, err
		}
		changes, err := scanSearchChanges(rows)
		if err != nil {
			return false, err
		}
		if len(changes) == 0 {
			return true, nil
		}
		keys := make([]int64, len(changes))
		for i, change := range changes {
			keys[i] = change.key
		}
		from = changes[len(changes)-1].position + 1
		if err := c.applySearchChanges(ctx, ix, keys, from); err != nil {
			return false, err
		}
		if len(changes) < page {
			return true, nil
		}
		if limit -= len(changes); !c.goOn() {
			return false, nil
		}
	}
	return false, nil
}

func (c *Catalog) followPostgresSearchChanges(ctx context.Context, ix *searchfile.Index, limit int) (bool, error) {
	round := &c.searchFile.round
	from := ix.State().Applied
	if !round.open {
		next, err := (&Mirror{db: c.db}).TitleChangePosition(ctx)
		if err != nil {
			return false, err
		}
		round.open, round.next, round.after = true, next, 0
	}
	for limit > 0 {
		page := min(limit, atOnce(ctx, searchFollowBatch))
		rows, err := c.db.QueryContext(ctx, `SELECT key,seq FROM `+titleChangesTable+` WHERE seq>=? AND key>? ORDER BY key LIMIT ?`, from, round.after, page)
		if err != nil {
			return false, err
		}
		changes, err := scanSearchChanges(rows)
		if err != nil {
			return false, err
		}
		var keys []int64
		for _, change := range changes {
			if round.seen[change.key] != change.position {
				keys = append(keys, change.key)
			}
		}
		last := len(changes) < page
		if len(keys) > 0 {
			if err := c.applySearchChanges(ctx, ix, keys, from); err != nil {
				return false, err
			}
			if round.seen == nil || len(round.seen)+len(keys) > searchSeenMost {
				round.seen = map[int64]int64{}
			}
			for _, change := range changes {
				round.seen[change.key] = change.position
			}
		}
		if !last {
			round.after = changes[len(changes)-1].key
			if limit -= page; !c.goOn() {
				return false, nil
			}
			continue
		}
		round.open = false
		if round.next > from && (len(changes) > 0 || round.after > 0) {
			// Nothing before next can change any more.
			if err := c.applySearchChanges(ctx, ix, nil, round.next); err != nil {
				return false, err
			}
			maps.DeleteFunc(round.seen, func(_, position int64) bool { return position < round.next })
		}
		return true, nil
	}
	return false, nil
}

type searchChange struct{ key, position int64 }

func scanSearchChanges(rows *sql.Rows) (changes []searchChange, err error) {
	defer rows.Close()
	for rows.Next() {
		var change searchChange
		if err := rows.Scan(&change.key, &change.position); err != nil {
			return nil, err
		}
		changes = append(changes, change)
	}
	return changes, rows.Err()
}

// catchUpSearch takes the changes in before a search where no worker does: in
// memory (tests and tools). With a file a search never waits for them; the
// worker is seconds behind.
func (c *Catalog) catchUpSearch(ctx context.Context, ix *searchfile.Index) error {
	f := &c.searchFile
	if f.onDisk {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for {
		done, err := c.followSearchChanges(ctx, ix, 10*searchFollowBatch)
		if err != nil {
			return err
		}
		if done {
			for f.lap.wanted = true; f.lap.wanted || f.lap.going; {
				if err := c.lookAtPeople(ctx, ix); err != nil {
					return err
				}
			}
			return c.compareSearchSeries(ctx, ix)
		}
	}
}

// compareSearchSeries finds the series whose name alone changed: the journal
// notes films, not names of series.
func (c *Catalog) compareSearchSeries(ctx context.Context, ix *searchfile.Index) error {
	if err := c.letSearchesPass(ctx); err != nil {
		return err
	}
	now, err := c.searchSeries(ctx, nil)
	if err != nil {
		return err
	}
	had, err := ix.SeriesNames(ctx)
	if err != nil {
		return err
	}
	changed := map[int64]string{}
	for id, name := range now {
		if had[id] != name {
			changed[id] = name
		}
	}
	for id := range had {
		if _, ok := now[id]; !ok {
			changed[id] = ""
		}
	}
	if len(changed) == 0 {
		return nil
	}
	return ix.Apply(ctx, searchfile.Batch{Series: changed, Applied: ix.State().Applied})
}

// RunSearchFile keeps the search file until ctx ends.
func (c *Catalog) RunSearchFile(ctx context.Context) {
	if !c.searchFile.onDisk {
		return
	}
	ctx = store.WithBackgroundDB(ctx)
	tick := time.NewTicker(searchLookEvery)
	defer tick.Stop()
	for {
		c.keepSearchFile(behindSearches(ctx, standsBack{searchStandsBack, searchNewStandsBack}), time.Now())
		select {
		case <-ctx.Done():
			// What is in memory is kept for the next start.
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			c.saveSearchFile(last)
			return
		case <-tick.C:
		}
	}
}

func (c *Catalog) saveSearchFile(ctx context.Context) {
	f := &c.searchFile
	f.mu.Lock()
	defer f.mu.Unlock()
	if ix := f.index.Load(); ix != nil && ix.State().Saved != ix.State().Applied {
		if _, err := c.settleSearchFile(ctx, ix, true); err != nil {
			c.log.Info("search: the numbers in memory were not saved; the next start reads the changes again", "err", err)
		}
	}
}

// keepSearchFile is one look of the worker. It asks the database nothing while
// nothing has been written, but for one look a minute.
func (c *Catalog) keepSearchFile(ctx context.Context, now time.Time) {
	f := &c.searchFile
	ix := f.index.Load()
	if ix == nil {
		c.startSearchFile(ctx)
		return
	}
	if now.UnixNano() < f.restUntil.Load() {
		return
	}
	if !f.mu.TryLock() {
		return // it is still being filled; the next look comes soon
	}
	defer f.mu.Unlock()
	if f.index.Load() != ix {
		return
	}
	f.stoodBack = false
	if err := c.lookAtSearchChanges(ctx, ix, now); err != nil {
		c.searchFileFailed(ctx, ix, now, err)
		return
	}
	f.rest, f.failing = 0, time.Time{}
}

func (c *Catalog) lookAtSearchChanges(ctx context.Context, ix *searchfile.Index, now time.Time) error {
	f := &c.searchFile
	gen := c.writeGen.Load()
	if (gen != f.gen || now.Sub(f.looked) >= time.Minute) && now.Sub(f.ranked) >= searchRanksEvery {
		f.lap.wanted = f.lap.wanted || gen != f.gen
		f.gen, f.looked = gen, now
		names, applied := ix.Snapshot().Names(), ix.State().Applied
		done, err := c.followSearchChanges(ctx, ix, 10*searchFollowBatch)
		if err != nil {
			f.looked = time.Time{}
			return err
		}
		switch {
		case !done:
			f.looked = time.Time{}
		case ix.Snapshot().Names() == names && ix.State().Applied != applied:
			f.ranked = now
		}
		f.lap.wanted = f.lap.wanted || ix.State().Applied != applied
	}
	if !now.Before(f.lap.next) && (f.lap.going || f.lap.wanted) {
		f.lap.next = now.Add(peopleLookEvery)
		if err := c.lookAtPeople(ctx, ix); err != nil {
			return err
		}
		if !f.lap.going {
			f.lap.next = now.Add(peopleLapRest)
		}
	}
	state := ix.State()
	save := now.Sub(f.saved) >= searchSaveEvery && state.Saved != state.Applied
	// Once a day the server shows that it is there, whether or not anything
	// changed: the others clear the journal without one that is gone.
	seen := now.Sub(f.worded) >= 24*time.Hour
	if !save && !seen && (state.Applied == state.Since || now.Sub(f.worded) < searchWordEvery) {
		return nil
	}
	if done, err := c.settleSearchFile(ctx, ix, save); err != nil || !done {
		return err // the next look tries it again
	}
	f.worded = now
	if save {
		f.saved = now
	}
	return nil
}

// settleSearchFile gives the database the file's next word, and with save also
// the position from which the journal is still needed.
func (c *Catalog) settleSearchFile(ctx context.Context, ix *searchfile.Index, save bool) (done bool, err error) {
	f := &c.searchFile
	// With a new word the file forgets which they are.
	if done, err := c.readDoubtfulTitles(ctx, ix); err != nil || !done {
		return false, err
	}
	if save {
		if err := c.compareSearchSeries(ctx, ix); err != nil {
			return false, err
		}
		if _, err := ix.SaveMemory(ctx); err != nil {
			return false, err
		}
	}
	day, err := c.databaseDay(ctx)
	if err != nil {
		return false, err
	}
	state := ix.State()
	name := c.searchReaderPrefix() + strconv.FormatInt(day, 10)
	f.released.Store(state.Saved)
	var taken int64
	if err := store.RunBackgroundTx(ctx, c.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE `+titleChangeConsumers+` SET name=?,epoch=?,pos=? WHERE name=? AND epoch IN (?,?)`,
			name, state.Next, state.Saved, f.name, state.Word, state.Next)
		if err != nil {
			return err
		}
		if taken, err = result.RowsAffected(); err != nil || taken == 0 {
			return err
		}
		// Servers that stayed away too long. The day is in their name.
		rows, err := tx.QueryContext(ctx, `SELECT name FROM `+titleChangeConsumers+` WHERE substr(name,1,?)=?`, len(searchConsumerPrefix), searchConsumerPrefix)
		if err != nil {
			return err
		}
		var gone []string
		for rows.Next() {
			var other string
			if err := rows.Scan(&other); err != nil {
				rows.Close()
				return err
			}
			if seen, err := strconv.ParseInt(other[strings.LastIndexByte(other, '@')+1:], 10, 64); err == nil && seen < day-searchConsumerDays {
				gone = append(gone, other)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, other := range gone {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+titleChangeConsumers+` WHERE name=?`, other); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return false, err
	}
	if taken == 0 {
		return false, errSearchFileLost
	}
	f.name = name
	if err := ix.TakeWord(ctx, newSearchWord()); err != nil {
		return false, err
	}
	if save {
		return true, pruneTitleChanges(ctx, c.db)
	}
	return true, nil
}

// searchFileFailed gives a file that failed a rest, or ends it when it is of no
// use any more: the next look makes a new one. The caller holds searchFile.mu.
func (c *Catalog) searchFileFailed(ctx context.Context, ix *searchfile.Index, now time.Time, err error) {
	if ctx.Err() != nil {
		return
	}
	f := &c.searchFile
	if f.failing.IsZero() {
		f.failing = now
	}
	if !errors.Is(err, errSearchFileLost) && !searchfile.Damaged(err) && now.Sub(f.failing) < searchFileGivenUp {
		rest := f.nextRest()
		f.restUntil.Store(now.Add(rest).UnixNano())
		c.log.Warn("search: could not bring the file of names up to date; it is tried again", "again_in", rest, "err", err)
		return
	}
	c.log.Warn("search: the file of names is of no use any more and is made again", "err", err)
	f.index.Store(nil)
	f.failing, f.round = time.Time{}, searchRound{}
	if removed := errors.Join(ix.Close(), searchfile.Remove(f.path)); removed != nil {
		c.log.Warn("search: could not delete the old file of names", "err", removed)
	}
}

// closeSearchFile closes the file with the catalogue.
func (c *Catalog) closeSearchFile() {
	f := &c.searchFile
	f.mu.Lock()
	defer f.mu.Unlock()
	if ix := f.index.Swap(nil); ix != nil {
		if err := ix.Close(); err != nil {
			c.log.Warn("search: close the file of names", "err", err)
		}
	}
	f.closed = true
}

// StoredSearchReady reports whether the search file answers. Right after a start it
// waits for the file to be opened, or where it is made, after an update, for the first
// titles to be in it: then a search finds what is there and says that more is coming.
// Only where no file can be made is a search answered the way the previous release
// answered it, from the title index and the full-text tables. That search scores a
// bounded number of candidates (searchMaxCandidates) and counts the window it read, so
// its total is never marked exact.
func (c *Catalog) StoredSearchReady(ctx context.Context) (bool, error) {
	ix, err := c.namesIndex(ctx)
	if err != nil {
		return false, err
	}
	if ix == nil {
		c.searchAwaited.Store(true)
		return false, nil
	}
	if c.searchAwaited.CompareAndSwap(true, false) {
		// Only the search in libraries of own files (localSearchNameKeys)
		// still uses the title index: without one, give its memory back.
		var own bool
		if err := c.metadataReader(ctx).QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM libraries_catalogue_members WHERE source_id LIKE 'local:%')`).Scan(&own); err == nil && !own {
			c.searchIx.ix.Store(nil)
		}
	}
	return true, nil
}

// HoldSearchFile makes searches answer as they do while the file is being made,
// until release is called. Only tests call it.
func (c *Catalog) HoldSearchFile() (release func()) {
	c.searchFile.held.Store(true)
	return func() { c.searchFile.held.Store(false) }
}
