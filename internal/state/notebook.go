package state

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// The notebook is a small file beside a standalone server's database. What people
// save waits in memory (pendingWrites) while something holds SQLite's only writer,
// behind an index of a large library for minutes, and the app has been told that it
// is saved. So whatever has waited for notebookAfter is written down here, and taken
// up again when the server starts.
//
// Written down means appended before the app is answered, for as long as that takes
// less than notebookPatience: from then on the save outlives the end of the process,
// however it comes. The file is synced right after, which on a disk that is behind
// takes as long as everybody else's sync: only losing the power in between loses it.
// Some systems hold a write to a page that is being synced; that costs the one save
// its patience, no more.
//
// The file is one stretch: a head with a number, then a line for each save. When
// nothing waits any more and the database says so, a new head with a new number at
// the front ends all lines behind it, for the number is part of a line's sum. The
// file has its full size from the start, so it also works on a full disk.
//
// What the database has already is not written twice. The queue notes the numbers of
// the entries it has stored in the same transaction (notebookMark).
const (
	// NotebookName is the file's name in the data directory.
	NotebookName = "waiting-saves"
	// notebookAside is where lines are kept that must not be applied, with a number
	// behind it for each after the first.
	notebookAside = NotebookName + ".old"
	// notebookHeld is where they stand until a restored backup has started.
	notebookHeld = NotebookName + ".restore"

	notebookVersion = 1
	notebookHead    = 512     // bytes for the head
	notebookSize    = 4 << 20 // some ten thousand saves
	// notebookMarks is the end of the file that is left to marks and ratings. The
	// next position replaces the one before; a mark comes once.
	notebookMarks = notebookSize / 4

	notebookAfter    = 100 * time.Millisecond
	notebookPatience = time.Second

	notebookMarkKey = "state_waiting_saves" // in catalog_meta
)

var (
	notebookMagic = []byte("ETHERSAV")
	notebookSums  = crc32.MakeTable(crc32.Castagnoli)

	errNotebookFull    = errors.New("the file is full")
	errNotebookVersion = errors.New("another version of Ether wrote it")
)

type notebook struct {
	p       *pendingWrites
	path    string
	file    *os.File
	id      string // of the database
	trouble func(error)

	// Of the goroutine that writes:
	use uint64 // the number in the head, 0 without one
	at  int64  // where the next line goes

	last    atomic.Uint64 // the highest number of a line, 0 for none
	failing atomic.Bool   // the last lines could not be written
	armed   atomic.Bool

	work, flush   chan struct{}
	quit          chan struct{}
	wrote, synced chan struct{} // closed when the goroutines have ended

	mu   sync.Mutex
	turn chan struct{} // closed when the goroutine has gone round once more
}

// notebookMark is what the database says about the queue's numbers: everything below
// Low has been dealt with, and of the entries named in Done everything up to there.
type notebookMark struct {
	ID   string            `json:"id"`
	Low  uint64            `json:"low,omitempty"`
	Done map[string]uint64 `json:"done,omitempty"`
}

func (m notebookMark) settled(k progressKey, seq uint64) bool {
	return seq < m.Low || seq <= m.Done[k.name()]
}

func (k progressKey) name() string {
	return strconv.FormatInt(k.user, 36) + "/" + strconv.FormatInt(int64(k.key), 36) + "/" + string(k.own)
}

// NotebookReport is what ReplayNotebook found.
type NotebookReport struct {
	// Waiting saves of the last run are in the queue again.
	Waiting int
	// Aside are the files with AsideSaves lines, or lines that this version cannot
	// read, which are not applied.
	Aside      string
	AsideSaves int
}

// ReplayNotebook takes up what the last run of this server had not stored yet, and
// writes down from now on what waits. It is called once, before anybody is served and
// after everything is there that stores a save. trouble is told when saves cannot be
// written down, and with nil when they can again.
func (s *State) ReplayNotebook(ctx context.Context, dir string, trouble func(error)) (report NotebookReport, err error) {
	p := s.pending
	if p == nil {
		return report, nil
	}
	mark, err := s.readNotebookMark(ctx)
	if err != nil {
		return report, fmt.Errorf("state: notebook: %w", err)
	}
	b := &notebook{p: p, path: filepath.Join(dir, NotebookName), id: mark.ID, trouble: trouble, turn: make(chan struct{}),
		work: make(chan struct{}, 1), flush: make(chan struct{}, 1), quit: make(chan struct{}), wrote: make(chan struct{}), synced: make(chan struct{})}
	lines, head, err := readNotebookFile(b.path)
	// Without a mark the database is a new one, unless it could not take one.
	foreign := head.ID != mark.ID && (mark.ID != "" || head.Marked)
	if errors.Is(err, errNotebookVersion) || len(lines) > 0 && foreign {
		if err := setAside(dir, NotebookName); err != nil {
			return report, fmt.Errorf("state: notebook: %w", err)
		}
		lines, head = nil, notebookHeader{}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, fmt.Errorf("state: notebook: %w", err)
	}
	report.Aside, report.AsideSaves = asideNotebooks(dir, mark)
	if b.file, err = os.OpenFile(b.path, os.O_RDWR|os.O_CREATE, 0o600); err != nil {
		return report, fmt.Errorf("state: notebook: %w", err)
	}
	if b.id == "" {
		b.id = rand.Text()
		if head.ID != "" && !foreign {
			b.id = head.ID
		}
		// Without the row the first entry stored writes it (settle).
		brief, cancel := context.WithTimeout(ctx, 2*time.Second)
		if err := writeNotebookMark(brief, s.db, notebookMark{ID: b.id}); err != nil {
			s.log.Debug("state: notebook: the database takes no mark yet", "err", err)
		} else {
			mark.ID = b.id
		}
		cancel()
	}
	if len(lines) > 0 {
		b.use, b.at = head.Use, head.end
		b.last.Store(slices.MaxFunc(lines, func(a, b noteLine) int { return cmp.Compare(a.Number, b.Number) }).Number)
	}
	report.Waiting = p.takeUp(lines, mark)
	p.book.Store(b)
	go b.write()
	go b.sync()
	p.signal()
	return report, nil
}

// takeUp puts the lines of the last run into the queue, of each title the last.
func (p *pendingWrites) takeUp(lines []noteLine, mark notebookMark) (taken int) {
	last := make(map[progressKey]noteLine, len(lines))
	for _, l := range lines {
		if k := l.progressKey(); l.Number > last[k].Number {
			last[k] = l
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// A clock that was set back must not give out a number twice.
	p.seq = max(p.seq, mark.Low)
	for _, n := range mark.Done {
		p.seq = max(p.seq, n)
	}
	p.mark = mark
	for k, l := range last {
		p.seq = max(p.seq, l.Number)
		if _, newer := p.entries[k]; newer || mark.settled(k, l.Number) {
			continue
		}
		w := l.write()
		w.note = noteWritten
		p.entries[k] = w
		p.work.Add()
		taken++
	}
	p.s.gen.Add(1)
	return taken
}

func (p *pendingWrites) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// SetAsideNotebook keeps the lines of dir's notebook from being applied: an older
// version that doesn't know the file has run since. It is called with the directory's
// lock, before anything says that this version has run.
func SetAsideNotebook(dir string) error {
	lines, _, err := readNotebookFile(filepath.Join(dir, NotebookName))
	if errors.Is(err, os.ErrNotExist) || err == nil && len(lines) == 0 {
		return nil
	}
	if err != nil && !errors.Is(err, errNotebookVersion) {
		return err
	}
	return setAside(dir, NotebookName)
}

// setAside gives a file of dir a name of its own among those set aside before.
func setAside(dir, file string) error {
	name := filepath.Join(dir, notebookAside)
	for n := 2; ; n++ {
		if _, err := os.Lstat(name); errors.Is(err, os.ErrNotExist) {
			return os.Rename(filepath.Join(dir, file), name)
		} else if err != nil {
			return err
		}
		name = filepath.Join(dir, notebookAside+"."+strconv.Itoa(n))
	}
}

// asideNotebooks names the files set aside, now or before. One whose saves the
// database has after all goes.
func asideNotebooks(dir string, mark notebookMark) (names string, saves int) {
	var paths []string
	files, _ := os.ReadDir(dir)
	for _, file := range files {
		if strings.HasPrefix(file.Name(), notebookAside) {
			paths = append(paths, filepath.Join(dir, file.Name()))
		}
	}
	paths = slices.DeleteFunc(paths, func(path string) bool {
		lines, head, err := readNotebookFile(path)
		open := slices.DeleteFunc(lines, func(l noteLine) bool { return head.ID == mark.ID && mark.settled(l.progressKey(), l.Number) })
		saves += len(open)
		return err == nil && len(open) == 0 && os.Remove(path) == nil
	})
	return strings.Join(paths, ", "), saves
}

// HoldNotebook keeps the lines of dir's notebook while a restored backup, which is
// another database, has not started yet.
func HoldNotebook(dir string) error {
	held := filepath.Join(dir, notebookHeld)
	if _, err := os.Lstat(held); err == nil {
		return nil // of a start before this one
	}
	if err := os.Rename(filepath.Join(dir, NotebookName), held); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// SetAsideHeldNotebook is for a start that knows of no restore. What is still held can
// be the original database's, put back by a start that ended before it was done.
func SetAsideHeldNotebook(dir string) error {
	if _, err := os.Lstat(filepath.Join(dir, notebookHeld)); err != nil {
		return nil
	}
	return setAside(dir, notebookHeld)
}

// ReleaseNotebook ends HoldNotebook: the lines count again if the original database is
// back, and go with it otherwise.
func ReleaseNotebook(dir string, back bool) error {
	held := filepath.Join(dir, notebookHeld)
	err := error(nil)
	if back {
		err = os.Rename(held, filepath.Join(dir, NotebookName))
	} else {
		err = os.Remove(held)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ---------------------------------------------------------------------------
// The queue's side

type noteState uint8

const (
	noteNone    noteState = iota
	noteBegun             // being written down
	noteWritten           // in the file
	noteStored            // on its way into the database, not to be written down any more
)

// watchNotebook has what was just put here written down if it waits.
func (p *pendingWrites) watchNotebook() {
	if b := p.book.Load(); b != nil && !b.armed.Swap(true) {
		time.AfterFunc(notebookAfter, func() {
			b.armed.Store(false)
			if p.unwritten(0) {
				b.look()
			}
		})
	}
}

// unwritten reports an entry that has waited for that long and is not in the file.
func (p *pendingWrites) unwritten(after time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range p.entries {
		if (w.note == noteNone || w.note == noteBegun) && time.Since(w.put) >= after {
			return true
		}
	}
	return false
}

// writeDown returns when what waits is in the file. waited says that the caller has
// waited for the writer already; otherwise only a queue that stands makes it wait.
func (p *pendingWrites) writeDown(ctx context.Context, waited bool) {
	b := p.book.Load()
	if b == nil || !waited && !p.standsInLine() && !p.unwritten(notebookAfter) {
		return
	}
	timer := time.NewTimer(notebookPatience)
	defer timer.Stop()
	// While others don't fit this one still may. The first turn can have begun before
	// it came.
	for turns := 0; turns < 2 || !b.failing.Load(); turns++ {
		b.mu.Lock()
		turn := b.turn
		b.mu.Unlock()
		if !p.unwritten(0) {
			return
		}
		b.look()
		select {
		case <-turn:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		case <-b.quit:
			return
		}
	}
}

// settle notes in the transaction that stores them that these entries are done.
// after is called when it has ended.
func (p *pendingWrites) settle(ctx context.Context, tx *sql.Tx, keys []progressKey, writes []pendingWrite) (after func(committed bool), err error) {
	b := p.book.Load()
	if b == nil {
		return func(bool) {}, nil
	}
	p.mu.Lock()
	mark := notebookMark{ID: b.id, Low: p.seq + 1, Done: make(map[string]uint64)}
	done := make(map[progressKey]uint64, len(keys))
	for i, k := range keys {
		done[k] = writes[i].seq
	}
	var held []progressKey
	noted := b.last.Load() != 0
	for k, w := range p.entries {
		if seq, ends := done[k]; !ends || seq != w.seq {
			mark.Low = min(mark.Low, w.seq)
		} else if w.note == noteNone {
			w.note = noteStored
			p.entries[k] = w
			held = append(held, k)
		} else {
			noted = true
		}
	}
	for name, n := range p.mark.Done {
		mark.Done[name] = n
	}
	for k, n := range done {
		mark.Done[k.name()] = n
	}
	maps.DeleteFunc(mark.Done, func(_ string, n uint64) bool { return n < mark.Low })
	p.mu.Unlock()
	after = func(committed bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if committed {
			if noted {
				p.mark = mark
			}
			return
		}
		for _, k := range held {
			if w, ok := p.entries[k]; ok && w.note == noteStored {
				w.note = noteNone
				p.entries[k] = w
			}
		}
	}
	if noted {
		if err := writeNotebookMark(ctx, tx, mark); err != nil {
			after(false)
			return nil, err
		}
	}
	return after, nil
}

// settleRest has the database say that nothing waits any more, where the last entries
// have gone without the queue: with a mark that took them along, or refused.
func (p *pendingWrites) settleRest(ctx context.Context) error {
	b := p.book.Load()
	if b == nil || b.last.Load() == 0 {
		return nil
	}
	defer b.look() // a new head ends the lines
	if p.allSettled(b.last.Load()) {
		return nil
	}
	tx, err := p.s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	watchWriteBegan(ctx)
	settled, err := p.settle(ctx, tx, nil, nil)
	if err != nil {
		return err
	}
	err = tx.Commit()
	settled(err == nil)
	return err
}

// allSettled reports that the database has dealt with every number up to last.
func (p *pendingWrites) allSettled(last uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries) == 0 && p.mark.Low > last
}

func (s *State) readNotebookMark(ctx context.Context) (mark notebookMark, err error) {
	var raw string
	err = s.db.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, notebookMarkKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return mark, nil
	}
	if err != nil {
		return mark, err
	}
	return mark, json.Unmarshal([]byte(raw), &mark)
}

func writeNotebookMark(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, mark notebookMark) error {
	raw, err := json.Marshal(mark)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, notebookMarkKey, string(raw))
	return err
}

// ---------------------------------------------------------------------------
// The file

// look has the goroutine see whether there is something to do.
func (b *notebook) look() {
	select {
	case b.work <- struct{}{}:
	default:
	}
}

func (b *notebook) write() {
	defer close(b.wrote)
	if err := b.reserve(); err != nil {
		b.p.s.log.Warn("state: no room for the notebook of saves that wait", "path", b.path, "err", err)
	}
	for {
		select {
		case <-b.quit:
			return
		case <-b.work:
		}
		b.round()
	}
}

// round writes down what waits, or ends the lines when nothing does.
func (b *notebook) round() {
	lines := b.p.toWriteDown()
	var err error
	if len(lines) > 0 {
		err = b.append(lines)
	} else if last := b.last.Load(); last != 0 && b.p.allSettled(last) {
		if err = b.begin(); err == nil {
			b.last.Store(0)
		}
	}
	if b.failing.Swap(err != nil) != (err != nil) {
		if err != nil {
			b.p.s.log.Error("state: saves that wait are kept in memory only", "path", b.path, "err", err)
		} else {
			b.p.s.log.Info("state: saves that wait are written down again")
		}
		if b.trouble != nil {
			b.trouble(err)
		}
	}
	b.mu.Lock()
	close(b.turn)
	b.turn = make(chan struct{})
	b.mu.Unlock()
}

// toWriteDown returns the entries that are not in the file, in their order.
func (p *pendingWrites) toWriteDown() (lines []noteLine) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, w := range p.entries {
		if w.note == noteNone {
			w.note = noteBegun
			p.entries[k] = w
			lines = append(lines, newNoteLine(k, w))
		}
	}
	slices.SortFunc(lines, func(a, b noteLine) int { return cmp.Compare(a.Number, b.Number) })
	return lines
}

// noted sets what became of a line.
func (p *pendingWrites) noted(l noteLine, as noteState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := l.progressKey()
	if w, ok := p.entries[k]; ok && w.seq == l.Number && w.note == noteBegun {
		w.note = as
		p.entries[k] = w
	}
}

// reserve gives the file its size.
func (b *notebook) reserve() error {
	info, err := b.file.Stat()
	if err != nil || info.Size() >= notebookSize {
		return err
	}
	zeros := make([]byte, notebookSize-info.Size())
	if _, err := b.file.WriteAt(zeros, info.Size()); err != nil {
		return err
	}
	return b.file.Sync()
}

// begin writes a new head: no line counts any more.
func (b *notebook) begin() error {
	b.p.mu.Lock()
	marked := b.p.mark.ID != ""
	b.p.mu.Unlock()
	// Never the number of an earlier use, whose lines are still there.
	use := max(b.use, uint64(time.Now().UnixNano())) + 1
	data, err := json.Marshal(notebookHeader{Version: notebookVersion, Use: use, ID: b.id, Marked: marked})
	if err != nil {
		return err
	}
	head := appendFrame(slices.Clone(notebookMagic), 0, data)
	if _, err := b.file.WriteAt(append(head, make([]byte, notebookHead-len(head))...), 0); err != nil {
		return err
	}
	b.use, b.at = use, notebookHead
	b.want()
	return nil
}

// append writes lines behind those there are.
func (b *notebook) append(lines []noteLine) error {
	if b.use == 0 {
		if err := b.begin(); err != nil {
			for _, l := range lines {
				b.p.noted(l, noteNone)
			}
			return err
		}
	}
	var out []byte
	var written []noteLine
	var failed error
	for _, l := range lines {
		data, err := json.Marshal(l)
		if err == nil {
			room := notebookSize - b.at - int64(len(out)+len(data)+8)
			if room < 0 || room < notebookMarks && l.position() {
				err = errNotebookFull
			}
		}
		if err != nil {
			b.p.noted(l, noteNone)
			failed = err
			continue
		}
		out = appendFrame(out, b.use, data)
		written = append(written, l)
	}
	if len(written) == 0 {
		return failed
	}
	b.last.Store(max(b.last.Load(), written[len(written)-1].Number))
	as := noteWritten
	if _, err := b.file.WriteAt(out, b.at); err != nil {
		failed, as = err, noteNone
	} else {
		b.at += int64(len(out))
		b.want()
	}
	for _, l := range written {
		b.p.noted(l, as)
	}
	return failed
}

func (b *notebook) want() {
	select {
	case b.flush <- struct{}{}:
	default:
	}
}

// sync brings to the disk what was appended, one sync at a time.
func (b *notebook) sync() {
	defer close(b.synced)
	for {
		select {
		case <-b.quit:
			return
		case <-b.flush:
		}
		if err := b.file.Sync(); err != nil {
			b.p.s.log.Warn("state: notebook: sync", "err", err)
		}
	}
}

// closeNotebook ends the notebook when the queue has ended. What could not be stored
// stays in it for the next start.
func (p *pendingWrites) closeNotebook(ctx context.Context) {
	b := p.book.Swap(nil)
	if b == nil {
		return
	}
	close(b.quit)
	written, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		<-b.wrote
		b.round()
		if n := p.s.PendingWatchWrites(); n > 0 {
			p.s.log.Warn("state: saves that could not be stored wait for the next start", "saves", n, "path", b.path)
		}
		close(written)
		<-b.synced // it can be behind on a disk that is
		if err := errors.Join(b.file.Sync(), b.file.Close()); err != nil {
			p.s.log.Warn("state: notebook", "err", err)
		}
	}()
	// The last lines have a time of their own: ctx may have ended with the queue.
	select {
	case <-written:
	case <-time.After(notebookPatience):
	}
	select {
	case <-ended:
	case <-ctx.Done():
	}
}

type notebookHeader struct {
	Version int    `json:"version"`
	Use     uint64 `json:"use"`
	ID      string `json:"db"`
	// Marked says that the database had its mark by then.
	Marked bool  `json:"marked,omitempty"`
	end    int64 // of the lines
}

// appendFrame appends data with its length and its sum. use is part of the sum, so
// that nothing counts that an earlier use of the file has left.
func appendFrame(to []byte, use uint64, data []byte) []byte {
	to = binary.LittleEndian.AppendUint32(to, uint32(len(data)))
	to = binary.LittleEndian.AppendUint32(to, frameSum(use, data))
	return append(to, data...)
}

func frameSum(use uint64, data []byte) uint32 {
	return crc32.Update(crc32.Checksum(binary.LittleEndian.AppendUint64(nil, use), notebookSums), notebookSums, data)
}

// readFrame returns the data of the frame at the beginning of from, nil if there is
// no whole one.
func readFrame(from []byte, use uint64) []byte {
	if len(from) < 8 {
		return nil
	}
	n := int(binary.LittleEndian.Uint32(from))
	if n == 0 || n > len(from)-8 || binary.LittleEndian.Uint32(from[4:]) != frameSum(use, from[8:8+n]) {
		return nil
	}
	return from[8 : 8+n]
}

// readNotebookFile returns the lines up to the first that is not whole: there a kill,
// or losing the power, has ended them.
func readNotebookFile(path string) (lines []noteLine, head notebookHeader, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, head, err
	}
	if len(data) < notebookHead || !bytes.HasPrefix(data, notebookMagic) {
		return nil, head, nil
	}
	if raw := readFrame(data[len(notebookMagic):notebookHead], 0); raw == nil || json.Unmarshal(raw, &head) != nil {
		return nil, notebookHeader{}, nil
	}
	if head.Version != notebookVersion {
		return nil, head, errNotebookVersion
	}
	head.end = notebookHead
	for {
		raw := readFrame(data[head.end:], head.Use)
		var line noteLine
		if raw == nil || json.Unmarshal(raw, &line) != nil {
			return lines, head, nil
		}
		lines = append(lines, line)
		head.end += int64(8 + len(raw))
	}
}

// ---------------------------------------------------------------------------
// The lines

// noteLine is an entry of the queue in the file.
type noteLine struct {
	Number  uint64          `json:"n"`
	User    int64           `json:"u"`
	Key     core.RatingKey  `json:"k"`
	Own     watchActionKind `json:"own,omitempty"`
	Kind    watchActionKind `json:"kind"`
	Rating  float64         `json:"rating,omitempty"`
	Cleared bool            `json:"cleared,omitempty"`
	Exact   bool            `json:"exact,omitempty"`
	Hide    bool            `json:"hide,omitempty"`
	Item    core.RatingKey  `json:"item,omitempty"`
	About   string          `json:"about,omitempty"`
	Actions []noteAction    `json:"do"` // oldest first
}

type noteAction struct {
	Kind          watchActionKind             `json:"kind,omitempty"`
	At            int64                       `json:"at"` // Unix nanoseconds
	Offset        time.Duration               `json:"offset,omitempty"`
	Duration      time.Duration               `json:"duration,omitempty"`
	State         string                      `json:"state,omitempty"`
	TimelineState string                      `json:"timeline,omitempty"`
	Origin        *Origin                     `json:"origin,omitempty"`
	SkipResume    bool                        `json:"skipResume,omitempty"`
	DiscAuthored  bool                        `json:"disc,omitempty"`
	Published     bool                        `json:"published,omitempty"`
	PlexTree      bool                        `json:"plex,omitempty"`
	Counts        bool                        `json:"counts,omitempty"`
	Offline       *frontend.OfflineProgress   `json:"offline,omitempty"`
	Patch         *frontend.ItemPlaybackPatch `json:"patch,omitempty"`
	Reading       *core.ReadingProgress       `json:"reading,omitempty"`
}

func (l noteLine) progressKey() progressKey { return progressKey{l.User, l.Key, l.Own} }

// position reports a save that the next of its kind replaces.
func (l noteLine) position() bool {
	return l.Own == "" && len(l.Actions) == 1 && l.Kind == watchProgress
}

func newNoteLine(k progressKey, w pendingWrite) noteLine {
	l := noteLine{Number: w.seq, User: k.user, Key: k.key, Own: k.own, Kind: w.kind, Rating: w.rating, Cleared: w.cleared, Exact: w.exact, Hide: w.hide, Item: w.item, About: w.about}
	for a := &w.progress; a != nil; a = a.before {
		note := noteAction{Kind: a.kind, At: a.at.UnixNano(), Offset: a.offset, Duration: a.duration, State: a.state, TimelineState: a.timelineState,
			SkipResume: a.skipResume, DiscAuthored: a.discAuthored, Published: a.publishLocalMark, PlexTree: a.plexTree, Counts: a.counts, Offline: a.offline, Patch: a.patch, Reading: a.reading}
		if a.origin != (Origin{}) {
			note.Origin = &a.origin
		}
		l.Actions = append(l.Actions, note)
	}
	slices.Reverse(l.Actions)
	return l
}

func (l noteLine) write() pendingWrite {
	w := pendingWrite{kind: l.Kind, seq: l.Number, rating: l.Rating, cleared: l.Cleared, exact: l.Exact, hide: l.Hide, item: l.Item, about: l.About, put: time.Now()}
	var before *progressWrite
	for _, a := range l.Actions {
		action := progressWrite{kind: a.Kind, at: time.Unix(0, a.At).UTC(), offset: a.Offset, duration: a.Duration, state: a.State, timelineState: a.TimelineState,
			skipResume: a.SkipResume, discAuthored: a.DiscAuthored, publishLocalMark: a.Published, plexTree: a.PlexTree, counts: a.Counts, offline: a.Offline, patch: a.Patch, reading: a.Reading, before: before}
		if a.Origin != nil {
			action.origin = *a.Origin
		}
		if action.manual() || l.progressKey().onHome() {
			action.membershipSeq = l.Number
		}
		w.progress = action
		before = &action
	}
	w.received = w.progress.at
	return w
}
