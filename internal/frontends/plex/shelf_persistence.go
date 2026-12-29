package plex

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/writequeue"
)

const (
	shelfPendingLimit = 256 // plus at most one equally bounded active batch
	shelfCoalesce     = 20 * time.Millisecond
	shelfWriteTimeout = time.Second
	shelfSaveLimit    = 2 * time.Minute // then a batch is dropped: an app asks again
	// shelfClearBatch is how many shelves one turn removes at most, shelfClearRows how many
	// of their member rows, and shelfClearRest the shortest time to the next turn while there
	// are more. An update from a release that stored each list again and again leaves some
	// ten thousand, and a million member rows.
	shelfClearBatch = 16
	shelfClearRows  = 512
	shelfClearRest  = 250 * time.Millisecond
	shelfClearPause = 5           // times as long as the turn took, if that is more: a busy disk
	shelfClearDelay = time.Minute // after the start, which has more urgent work
	shelfClearEvery = 10 * time.Minute
	// A turn that holds the database's writer for longer than shelfClearLong is followed by
	// one half as large. One that needs more than shelfClearLimit is given up for that, so
	// however slow the disk is, there is a size that gets done.
	shelfClearLong  = 150 * time.Millisecond
	shelfClearLimit = 400 * time.Millisecond
)

var errShelvesTooSlow = errors.New("plex: the database takes too long to store these shelves")

// shelfKeysInOneRow is the member_count of a shelf whose keys are only in keys_json. A
// row for each of them in plex_shelf_members, and two indexes, took twelve times the
// space: three quarters of what the database of a server in use grew by. The rows of
// older shelves are read until they expire.
const shelfKeysInOneRow = -1

type shelfWrite struct {
	generation, scope, path string
	keys                    []frontend.RatingKey
	expires                 int64
	hubID, hubPresentation  string
	hubSection              int
	hubParent               frontend.RatingKey
	hubPublishedAt          int64
}

type publishedShelfScope struct {
	scope, id string
	section   int
	parent    frontend.RatingKey
}
type shelfBatchKey struct{}
type shelfBatch struct{ records map[string]shelfWrite }
type shelfPersistence struct {
	mu          sync.Mutex
	pending     map[string]shelfWrite
	interrupted map[string]shelfWrite
	active      map[string]bool
	wake        chan struct{}
	idle        chan struct{} // closed after the last pending batch finishes, if observed
	commits     atomic.Uint64
	rows        atomic.Uint64
	dropped     atomic.Uint64
	clearRows   atomic.Int64  // of the next turn (clearShelves)
	clearLimit  time.Duration // shelfClearLimit, but in tests
}

func (s *Server) stageShelf(ctx context.Context, record shelfWrite) {
	if batch, ok := ctx.Value(shelfBatchKey{}).(*shelfBatch); ok {
		if batch.records == nil {
			batch.records = map[string]shelfWrite{}
		}
		batch.records[record.generation] = record
		return
	}
	s.enqueueShelves(map[string]shelfWrite{record.generation: record})
}

// One screen is offered atomically. Queue admission never waits for SQL or
// capacity: coalesce duplicate identities and drop a new batch on overload.
func (s *Server) enqueueShelves(records map[string]shelfWrite) bool {
	w := s.shelfWriter
	if len(records) == 0 || s.runtimeDB() == nil || w == nil || s.ctx.Err() != nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if s.ctx.Err() != nil {
		return false
	}
	added := 0
	for key := range records {
		if _, ok := w.pending[key]; !ok && !w.active[key] {
			added++
		}
	}
	if len(w.pending)+added > shelfPendingLimit {
		w.dropped.Add(uint64(added))
		s.log.Warn("Plex shelf persistence queue full", "generations", added)
		return false
	}
	for key, record := range records {
		if w.active[key] {
			continue
		}
		if prior, ok := w.pending[key]; !ok || prior.expires < record.expires || prior.hubPublishedAt < record.hubPublishedAt {
			w.pending[key] = record
		}
	}
	if len(w.pending) > 0 {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
	return true
}

func (s *Server) writeShelves() {
	defer s.wg.Done()
	w := s.shelfWriter
	clearing := time.NewTimer(shelfClearDelay)
	defer clearing.Stop()
	waiting := true // for the next clearing. A quiet server has none.
	failed := shelfClearRest
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-clearing.C:
			began := time.Now()
			more, err := s.clearShelves()
			if waiting = more || err != nil; err != nil {
				// Something else has the database, or it takes no writes. It goes on after that.
				failed = min(2*failed, shelfClearEvery)
				clearing.Reset(failed)
			} else if failed = shelfClearRest; more {
				clearing.Reset(max(shelfClearRest, shelfClearPause*time.Since(began)))
			}
			continue
		case <-w.wake:
		}
		if !waiting {
			waiting = true
			clearing.Reset(shelfClearEvery)
		}
		timer := time.NewTimer(shelfCoalesce)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		w.mu.Lock()
		batch := w.pending
		w.pending = map[string]shelfWrite{}
		for key := range batch {
			w.active[key] = true
		}
		select {
		case <-w.wake:
		default:
		}
		w.mu.Unlock()
		if len(batch) == 0 {
			continue
		}
		err := s.saveShelves(s.ctx, batch)
		if err != nil && s.ctx.Err() == nil {
			s.log.Warn("persist shelf batch", "generations", len(batch), "err", err)
		}
		w.mu.Lock()
		if err != nil && s.ctx.Err() != nil {
			w.interrupted = batch
		}
		for key := range batch {
			delete(w.active, key)
		}
		if len(w.pending) == 0 && w.idle != nil {
			close(w.idle)
			w.idle = nil
		}
		w.mu.Unlock()
	}
}

// saveShelves stores a batch once the database can be written. If it is the batch that takes
// too long, it is stored in halves, and one shelf that does so alone is dropped.
func (s *Server) saveShelves(ctx context.Context, batch map[string]shelfWrite) error {
	ctx, cancel := context.WithTimeout(ctx, shelfSaveLimit)
	defer cancel()
	tooSlow := 0
	err := writequeue.Retry(ctx, shelfWriteTimeout, func(attempt context.Context) error {
		began, err := s.persistShelfBatch(attempt, batch)
		if err != nil && began && attempt.Err() != nil && ctx.Err() == nil {
			if tooSlow++; tooSlow == 3 {
				return errShelvesTooSlow
			}
		}
		return err
	})
	if len(batch) < 2 || !errors.Is(err, errShelvesTooSlow) {
		return err
	}
	halves := [2]map[string]shelfWrite{{}, {}}
	n := 0
	for key, record := range batch {
		halves[n%2][key] = record
		n++
	}
	return errors.Join(s.saveShelves(ctx, halves[0]), s.saveShelves(ctx, halves[1]))
}

// The worker has stopped before the server hands its active and queued
// batches over to the shutdown drain.
func (s *Server) drainShelves() {
	w := s.shelfWriter
	if w == nil {
		return
	}
	w.mu.Lock()
	interrupted, pending := w.interrupted, w.pending
	w.interrupted, w.pending = nil, nil
	w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	for _, batch := range []map[string]shelfWrite{interrupted, pending} {
		if len(batch) != 0 {
			err = errors.Join(err, s.saveShelves(ctx, batch))
		}
	}
	if err != nil {
		s.log.Warn("Plex shelves still pending at shutdown", "err", err)
	}
}

// endedShelves returns the names of shelves whose time is over, limit at most. A listed shelf
// that has more time left than such a one gets is from a release that named it by its source's
// revision: nobody asks for it again but a screen that was open during the update.
func endedShelves(ctx context.Context, db *sql.DB, now, renamed int64, limit int) ([]any, error) {
	rows, err := db.QueryContext(ctx, `
 SELECT generation FROM (SELECT generation FROM plex_shelf_generations WHERE expires_at<? ORDER BY expires_at LIMIT ?) ended
 UNION ALL
 SELECT generation FROM (SELECT generation FROM plex_shelf_generations WHERE expires_at>? AND hub_id='' ORDER BY expires_at LIMIT ?) renamed
 LIMIT ?`, now, limit, renamed, limit, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []any
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// clearShelves removes a part of the shelves whose time is over, and reports whether there
// are more. The member rows of a shelf from an older release go first, in pieces: there can
// be hundreds of thousands. What a turn removes is read before it takes the database's
// writer, so that nobody waits for the disk with it.
func (s *Server) clearShelves() (more bool, err error) {
	w, db := s.shelfWriter, s.runtimeDB()
	if db == nil || w == nil {
		return false, nil
	}
	db = frontend.BackgroundDatabase(db)
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()
	size := int(w.clearRows.Load())
	if size == 0 {
		size = shelfClearRows
	}
	shelves := min(max(size*shelfClearBatch/shelfClearRows, 1), shelfClearBatch)
	now := s.now().Unix()
	renamed := now + int64((listedShelfRetention+time.Hour)/time.Second)
	names, err := endedShelves(ctx, db, now, renamed, shelves)
	if err != nil {
		return false, err
	}
	if len(names) == 0 {
		s.expireShelfCache(now)
		return false, nil
	}
	in := `(` + strings.TrimSuffix(strings.Repeat("?,", len(names)), ",") + `)`
	members := `SELECT generation,ordinal,rating_key FROM plex_shelf_members WHERE generation IN ` + in + ` LIMIT ?`
	if !frontend.PostgresDatabase(db) {
		var read sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT (SELECT SUM(length(keys_json)) FROM plex_shelf_generations WHERE generation IN `+in+`)+
 (SELECT COUNT(*) FROM (`+members+`) gone CROSS JOIN plex_shelf_members k INDEXED BY plex_shelf_members_key
 ON k.generation=gone.generation AND k.rating_key=gone.rating_key AND k.ordinal=gone.ordinal)`,
			slices.Concat(names, names, []any{size})...).Scan(&read); err != nil {
			return false, err
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	began := time.Now()
	if size > 1 { // the smallest turn has the time that it takes
		limit := w.clearLimit
		if limit == 0 {
			limit = shelfClearLimit
		}
		giveUp := time.AfterFunc(limit, cancel)
		defer giveUp.Stop()
	}
	removed, err := func() (removed int64, err error) {
		do := func(query string, args ...any) (n int64) {
			if err != nil {
				return 0
			}
			var result sql.Result
			if result, err = tx.ExecContext(ctx, query, args...); err == nil {
				n, err = result.RowsAffected()
			}
			return n
		}
		// Nobody may read one of which a part is gone, and one that somebody has stored again
		// since stays.
		do(`UPDATE plex_shelf_generations SET expires_at=0 WHERE generation IN `+in+` AND expires_at>? AND hub_id=''`,
			slices.Concat(names, []any{renamed})...)
		removed = do(`DELETE FROM plex_shelf_members WHERE (generation,ordinal) IN (
 SELECT m.generation,m.ordinal FROM plex_shelf_members m WHERE m.generation IN (
  SELECT generation FROM plex_shelf_generations WHERE generation IN `+in+` AND expires_at<?) LIMIT ?)`,
			slices.Concat(names, []any{now, size})...)
		do(`DELETE FROM plex_shelf_generations WHERE generation IN `+in+` AND expires_at<?
 AND NOT EXISTS (SELECT 1 FROM plex_shelf_members m WHERE m.generation=plex_shelf_generations.generation)`,
			slices.Concat(names, []any{now})...)
		if err == nil {
			err = tx.Commit()
		}
		return removed, err
	}()
	took := time.Since(began)
	if err != nil {
		if ctx.Err() == nil || s.ctx.Err() != nil || size == 1 {
			return true, err
		}
		w.clearRows.Store(int64(max(size/2, 1)))
		return true, nil
	}
	switch {
	case took > shelfClearLong:
		w.clearRows.Store(int64(max(size/2, 1)))
	case took < shelfClearLong/4:
		w.clearRows.Store(int64(min(2*size, shelfClearRows)))
	}
	s.expireShelfCache(now)
	return removed == int64(size) || len(names) == shelves, nil
}

func (s *Server) expireShelfCache(cutoff int64) {
	s.shelfMu.Lock()
	defer s.shelfMu.Unlock()
	for key, generation := range s.shelfGenerations {
		if generation.expires < cutoff {
			s.shelfBytes -= generation.bytes
			delete(s.shelfGenerations, key)
		}
	}
	for key, cut := range s.shelfCuts {
		if _, ok := s.shelfGenerations[cut.generation]; !ok && !cut.pinned {
			delete(s.shelfCuts, key)
		}
	}
}

func (s *Server) noteShelfPersistence(record shelfWrite, expires int64) {
	s.shelfMu.Lock()
	if g, ok := s.shelfGenerations[record.generation]; ok {
		g.persisted = true
		g.expires = expires
		s.shelfGenerations[record.generation] = g
	}
	s.shelfMu.Unlock()
}

// Read first: after a restart or eviction, an unknown local generation can
// already exist in the shared store. Such a batch must not acquire the writer.
//
// began says that it got as far as writing. What it takes the place of is not removed here
// if that has member rows: they can be too many for one transaction (clearShelves).
func (s *Server) persistShelfBatch(ctx context.Context, batch map[string]shelfWrite) (began bool, err error) {
	if len(batch) == 0 {
		return false, nil
	}
	cutoff := s.now().Unix()
	args := make([]any, 0, len(batch)+2)
	args = append(args, cutoff, cutoff)
	for key := range batch {
		args = append(args, key)
	}
	type storedGeneration struct {
		expires, publishedAt, newestAt int64
	}
	existing := map[string]int64{}
	stored := map[string]storedGeneration{}
	rows, err := s.runtimeDB().QueryContext(ctx, `
SELECT g.generation,g.expires_at,g.hub_published_at,COALESCE((
 SELECT MAX(h.hub_published_at) FROM plex_shelf_generations h
 WHERE h.hub_id<>'' AND h.scope=g.scope AND h.hub_id=g.hub_id AND h.hub_section=g.hub_section
 AND h.hub_parent=g.hub_parent AND h.expires_at>=?
),g.hub_published_at)
FROM plex_shelf_generations g WHERE g.expires_at>=? AND g.generation IN (`+strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")+`)`, args...)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var key string
		var entry storedGeneration
		if err := rows.Scan(&key, &entry.expires, &entry.publishedAt, &entry.newestAt); err != nil {
			rows.Close()
			return false, err
		}
		stored[key] = entry
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	work := make([]shelfWrite, 0, len(batch))
	hasGenerated := false
	for key, record := range batch {
		if entry, ok := stored[key]; ok {
			// Returning to a retained cut promotes it without copying any
			// ordinals. Repeated reads of the newest cut do no writer work.
			if record.hubID == "" || entry.publishedAt == entry.newestAt || record.hubPublishedAt <= entry.newestAt {
				s.noteShelfPersistence(record, entry.expires)
				continue
			}
		}
		work = append(work, record)
		hasGenerated = hasGenerated || record.hubID != "" && !collectionShelf(record.hubID)
	}
	if len(work) == 0 {
		return false, nil
	}
	tx, err := s.runtimeDB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Serialize PostgreSQL publishers so a prune sees the generations
	// committed by another node. SQLite already serializes write transactions.
	if hasGenerated && frontend.PostgresDatabase(s.runtimeDB()) {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(CAST(? AS TEXT), 0))`, "ether:plex-generated-shelves"); err != nil {
			return true, err
		}
	}
	slices.SortFunc(work, func(a, b shelfWrite) int { return cmp.Compare(a.hubPublishedAt, b.hubPublishedAt) })
	generated := map[publishedShelfScope]struct{}{}
	var changed uint64
	for _, record := range work {
		data, err := json.Marshal(record.keys)
		if err != nil {
			return true, err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO plex_shelf_generations
 (generation,scope,path,keys_json,expires_at,member_count,hub_id,hub_section,hub_parent,hub_published_at,hub_presentation)
 VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(generation) DO UPDATE SET
 scope=excluded.scope,path=excluded.path,keys_json=excluded.keys_json,expires_at=excluded.expires_at,member_count=excluded.member_count,
 hub_id=excluded.hub_id,hub_section=excluded.hub_section,hub_parent=excluded.hub_parent,hub_published_at=excluded.hub_published_at,
 hub_presentation=excluded.hub_presentation WHERE plex_shelf_generations.expires_at<?`, // over, and not removed yet
			record.generation, record.scope, record.path, string(data), record.expires, shelfKeysInOneRow,
			record.hubID, record.hubSection, record.hubParent, record.hubPublishedAt, record.hubPresentation, cutoff)
		if err != nil {
			return true, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return true, err
		}
		if n == 0 {
			if record.hubID != "" {
				updated, err := tx.ExecContext(ctx, `UPDATE plex_shelf_generations
 SET hub_published_at=?, expires_at=? WHERE generation=? AND EXISTS (
 SELECT MAX(other.hub_published_at) FROM plex_shelf_generations other
 WHERE other.hub_id<>'' AND other.scope=? AND other.hub_id=? AND other.hub_section=? AND other.hub_parent=?
 HAVING MAX(other.hub_published_at)>plex_shelf_generations.hub_published_at AND MAX(other.hub_published_at)<?
 )`, record.hubPublishedAt, record.expires, record.generation, record.scope, record.hubID,
					record.hubSection, record.hubParent, record.hubPublishedAt)
				if err != nil {
					return true, err
				}
				if promoted, err := updated.RowsAffected(); err != nil {
					return true, err
				} else if promoted > 0 && !collectionShelf(record.hubID) {
					generated[publishedShelfScope{record.scope, record.hubID, record.hubSection, record.hubParent}] = struct{}{}
				}
			}
			if err := tx.QueryRowContext(ctx, `SELECT expires_at FROM plex_shelf_generations WHERE generation=?`, record.generation).Scan(&record.expires); err != nil {
				return true, err
			}
		}
		if n > 0 && record.hubID != "" && !collectionShelf(record.hubID) {
			generated[publishedShelfScope{record.scope, record.hubID, record.hubSection, record.hubParent}] = struct{}{}
		}
		existing[record.generation] = record.expires
		changed += uint64(n)
	}
	for hub := range generated {
		const superseded = `
 WHERE scope=? AND hub_id=? AND hub_id<>'' AND hub_section=? AND hub_parent=? AND expires_at>=?
 AND generation NOT IN (
  SELECT generation FROM plex_shelf_generations
  WHERE scope=? AND hub_id=? AND hub_id<>'' AND hub_section=? AND hub_parent=?
  ORDER BY hub_published_at DESC,generation DESC LIMIT 2
 ) AND `
		const members = `EXISTS (SELECT 1 FROM plex_shelf_members m WHERE m.generation=plex_shelf_generations.generation) RETURNING generation`
		for _, query := range []string{
			`UPDATE plex_shelf_generations SET expires_at=0` + superseded + members,
			`DELETE FROM plex_shelf_generations` + superseded + `NOT ` + members,
		} {
			rows, err := tx.QueryContext(ctx, query, hub.scope, hub.id, hub.section, hub.parent, cutoff, hub.scope, hub.id, hub.section, hub.parent)
			if err != nil {
				return true, err
			}
			for rows.Next() {
				var generation string
				if err := rows.Scan(&generation); err != nil {
					rows.Close()
					return true, err
				}
				delete(existing, generation)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return true, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return true, err
	}
	s.expireShelfCache(cutoff)
	s.shelfWriter.commits.Add(1)
	s.shelfWriter.rows.Add(changed)
	for _, record := range work {
		if expires, ok := existing[record.generation]; ok {
			s.noteShelfPersistence(record, expires)
		}
	}
	return true, nil
}
