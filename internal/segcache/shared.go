package segcache

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("segcache", 1, `
CREATE TABLE segcache_pool (id INTEGER PRIMARY KEY CHECK(id=1), token TEXT NOT NULL, used INTEGER NOT NULL DEFAULT 0);
CREATE TABLE segcache_segments (release_id TEXT NOT NULL, segment INTEGER NOT NULL, file TEXT NOT NULL, size INTEGER NOT NULL, touched INTEGER NOT NULL, PRIMARY KEY(release_id,segment));
CREATE INDEX segcache_segments_age ON segcache_segments(touched);
CREATE TABLE segcache_releases (release_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', size INTEGER NOT NULL DEFAULT 0, plays INTEGER NOT NULL DEFAULT 0, played INTEGER NOT NULL DEFAULT 0, bytes INTEGER NOT NULL DEFAULT 0, segments INTEGER NOT NULL DEFAULT 0, touched INTEGER NOT NULL DEFAULT 0);
CREATE TABLE segcache_pins (release_id TEXT NOT NULL, reason TEXT NOT NULL, owner TEXT NOT NULL, expires INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(release_id,reason,owner));
CREATE TABLE segcache_files (file TEXT PRIMARY KEY, created INTEGER NOT NULL);
`)
	store.Register("segcache", 2, `
ALTER TABLE segcache_releases ADD COLUMN file TEXT NOT NULL DEFAULT '';
ALTER TABLE segcache_releases ADD COLUMN provenance TEXT NOT NULL DEFAULT '';
`)
	// Retention and the heartbeat orphan scan. The partial index holds only
	// releases with no cached segments, so segment writes never maintain it.
	store.Register("segcache", 3, `
CREATE INDEX segcache_releases_empty ON segcache_releases(touched) WHERE segments=0;
CREATE INDEX segcache_segments_file ON segcache_segments(file);
CREATE INDEX segcache_files_created ON segcache_files(created);
`)
	// In-flight segment writes share the pool budget with retained media.
	store.Register("segcache_admission", 1, `CREATE TABLE segcache_writes(id TEXT PRIMARY KEY, bytes INTEGER NOT NULL, expires INTEGER NOT NULL);`)
	store.Register("segcache_admission", 2, `ALTER TABLE segcache_segments ADD COLUMN touched_nanos INTEGER NOT NULL DEFAULT 0;`)

	// Evicted bytes whose files are still being unlinked (one row per
	// eviction pass), so free-space measurements on any node count them as
	// free. Its own component keeps the segcache numbering independent.
	store.Register("segcache_reclaim", 1, `CREATE TABLE segcache_reclaim(id TEXT PRIMARY KEY, node TEXT NOT NULL, bytes INTEGER NOT NULL, at INTEGER NOT NULL);`)
}

// reclaimStale is how long an unfinished reclaim record counts: a node that
// died mid-unlink must not hold the floor open for ever.
const reclaimStale = 10 * 60 // seconds

type sharedCache struct {
	beforeUnlink func() // tests: runs between an eviction's commit and its unlinks

	db    *sql.DB
	node  string
	token string
	c     *Cache
	// Guarded by c.mu. Only this process's active transient pins are renewed.
	active  map[string]map[string]bool
	touches map[sharedTouch]time.Time // pending recency updates, guarded by c.mu
}

type sharedTouch struct {
	id      string
	segment int
	file    string
}

// OpenShared opens a NAS pool. The directory must already exist and be mounted.
// The server database owns the index, pins and accounting: local SQLite for a
// standalone server, shared PostgreSQL for a cluster. Media files have immutable,
// random names. No SQLite database is placed on the NAS.
// Each mount must expose the same marker created by the first pool member.
func OpenShared(dir string, budget int64, db *sql.DB, node string, logger *slog.Logger) (*Cache, error) {
	if db == nil || node == "" {
		return nil, errors.New("shared cache requires a database and node identity")
	}
	if !filepath.IsAbs(dir) {
		return nil, errors.New("shared cache requires an absolute mounted directory")
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("shared cache mount is unavailable: %s", dir)
	}
	if logger == nil {
		logger = slog.Default()
	}
	c := &Cache{dir: dir, logger: logger.With("component", "shared-cache"), budget: max(budget, 0), now: time.Now, protectTTL: defaultProtectTTL}
	s := &sharedCache{db: db, node: node, c: c, active: map[string]map[string]bool{}}
	c.shared = s
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var token string
		err := tx.QueryRowContext(ctx, `SELECT token FROM segcache_pool WHERE id=1`).Scan(&token)
		if errors.Is(err, sql.ErrNoRows) {
			token = randomName()
			// Never adopt a directory belonging to another cluster or a local cache.
			if _, e := os.Stat(filepath.Join(dir, "data")); e == nil {
				return errors.New("choose a dedicated empty directory for the shared cache; local caches are not adopted")
			}
			marker := filepath.Join(dir, ".ether-shared-cache")
			f, e := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if e != nil {
				return fmt.Errorf("initialize shared cache marker: %w", e)
			}
			_, e = f.WriteString(token)
			if e == nil {
				e = f.Sync()
			}
			ce := f.Close()
			if e == nil {
				e = ce
			}
			if e != nil {
				return e
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO segcache_pool(id,token) VALUES(1,?)`, token); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		s.token = token
		return s.checkMount()
	})
	if err != nil {
		return nil, err
	}
	c.dataDir = filepath.Join(dir, "shared-data")
	if err = os.MkdirAll(c.dataDir, 0755); err != nil {
		return nil, err
	}
	c.initEvictWorker(false)
	return c, nil
}
func randomName() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func (s *sharedCache) checkMount() error {
	b, err := os.ReadFile(filepath.Join(s.c.dir, ".ether-shared-cache"))
	if err != nil || string(b) != s.token {
		return errors.New("shared cache mount is unavailable or belongs to a different pool")
	}
	return nil
}
func (s *sharedCache) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = store.LockKey(ctx, store.DialectOf(s.db), tx, "segcache:pool"); err != nil {
		return err
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *sharedCache) context() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}
func (s *sharedCache) log(err error) {
	if err != nil {
		s.c.logger.Warn("shared cache operation", "err", err)
	}
}

// logRows logs a rows iteration error with the operation that produced
// the cursor, so a partial read is attributable in the log.
func (s *sharedCache) logRows(op string, err error) {
	if err != nil {
		s.c.logger.Warn("shared cache "+op+" not fully loaded", "err", err)
	}
}
func (s *sharedCache) path(file string) string {
	return filepath.Join(s.c.dataDir, file[:2], file+".seg")
}
func validFile(file string) bool {
	if len(file) != 32 {
		return false
	}
	_, err := hex.DecodeString(file)
	return err == nil
}
func (s *sharedCache) get(ctx context.Context, id string, seg int) ([]byte, bool) {
	if s.closed() {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var file string
	var size, touched int64
	err := s.db.QueryRowContext(ctx, `SELECT file,size,touched FROM segcache_segments WHERE release_id=? AND segment=?`, id, seg).Scan(&file, &size, &touched)
	if err != nil || !validFile(file) || ctx.Err() != nil {
		return s.miss()
	}
	if s.checkMount() != nil || ctx.Err() != nil {
		return s.miss()
	}
	b, err := readSegment(s.path(file), size)
	if err != nil || ctx.Err() != nil {
		return s.miss()
	}
	s.c.mu.Lock()
	if now := time.Now(); !s.c.closed && now.Unix()-touched >= 60 {
		if s.touches == nil {
			s.touches = make(map[sharedTouch]time.Time)
		}
		s.touches[sharedTouch{id, seg, file}] = now
	}
	s.c.metrics.Hits++
	s.c.metrics.ServedBytes += int64(len(b))
	s.c.mu.Unlock()
	return b, true
}

// flushTouches batches recent hits off the request path. Match the immutable
// file name so a queued hit cannot refresh a replacement.
func (s *sharedCache) flushTouches(ctx context.Context) error {
	s.c.mu.Lock()
	touches := s.touches
	s.touches = nil
	s.c.mu.Unlock()
	if len(touches) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	releases := make(map[string]int64)
	for key, at := range touches {
		sec, ns := at.Unix(), at.Nanosecond()
		if _, err = tx.ExecContext(ctx, `UPDATE segcache_segments SET touched=?,touched_nanos=? WHERE release_id=? AND segment=? AND file=? AND (touched<? OR (touched=? AND touched_nanos<?))`, sec, ns, key.id, key.segment, key.file, sec, sec, ns); err != nil {
			return err
		}
		releases[key.id] = max(releases[key.id], sec)
	}
	for id, at := range releases {
		if _, err = tx.ExecContext(ctx, `UPDATE segcache_releases SET touched=? WHERE release_id=? AND touched<?`, at, id, at); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *sharedCache) peek(id string, seg, n int) ([]byte, int64, bool) {
	if s.closed() {
		return nil, 0, false
	}
	ctx, cancel := s.context()
	defer cancel()
	var file string
	var size int64
	err := s.db.QueryRowContext(ctx, `SELECT file,size FROM segcache_segments WHERE release_id=? AND segment=?`, id, seg).Scan(&file, &size)
	if err != nil || !validFile(file) || size < 0 || s.checkMount() != nil {
		return nil, 0, false
	}
	prefix, err := peekSegment(s.path(file), size, n)
	if err != nil {
		return nil, 0, false
	}
	return prefix, size, true
}

func (s *sharedCache) miss() ([]byte, bool) {
	s.c.mu.Lock()
	s.c.metrics.Misses++
	s.c.mu.Unlock()
	return nil, false
}
func (s *sharedCache) has(id string, seg int) bool {
	if s.closed() {
		return false
	}
	ctx, cancel := s.context()
	defer cancel()
	var file string
	if s.db.QueryRowContext(ctx, `SELECT file FROM segcache_segments WHERE release_id=? AND segment=?`, id, seg).Scan(&file) != nil || !validFile(file) || s.checkMount() != nil {
		return false
	}
	_, err := os.Stat(s.path(file))
	return err == nil
}
func (s *sharedCache) put(id string, seg int, head, b []byte, lease string) error {
	n := int64(len(head)) + int64(len(b))
	if lease != "" {
		defer func() {
			if lease != "" {
				s.c.endReservation(lease, n)
			}
		}()
	}
	if err := validKey(id, seg); err != nil {
		return err
	}
	s.c.mu.Lock()
	closed, off, budget := s.c.closed, s.c.policy.Mode == "off", s.c.budget
	s.c.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if off {
		return nil
	}
	if budget > 0 && n > budget {
		return ErrTooLarge
	}
	if err := s.checkMount(); err != nil {
		return err
	}
	ctx, cancel := s.context()
	defer cancel()
	file := randomName()
	path := s.path(file)
	// Journal allocations before disk IO so a crash leaves discoverable garbage.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO segcache_files(file,created) VALUES(?,?)`, file, time.Now().Unix()); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	if err := writeSharedSegment(path, head, b); err != nil {
		return err
	}
	var err error
	var old string
	var used int64
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if lease != "" {
			result, err := tx.ExecContext(ctx, `DELETE FROM segcache_writes WHERE id=? AND expires>`+s.nowSQL(), lease)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return errors.New("segment write reservation expired")
			}
		}
		var size int64
		err := tx.QueryRowContext(ctx, `SELECT file,size FROM segcache_segments WHERE release_id=? AND segment=?`, id, seg).Scan(&old, &size)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		now := time.Now()
		if _, err = tx.ExecContext(ctx, `INSERT INTO segcache_segments(release_id,segment,file,size,touched,touched_nanos) VALUES(?,?,?,?,?,?) ON CONFLICT(release_id,segment) DO UPDATE SET file=excluded.file,size=excluded.size,touched=excluded.touched,touched_nanos=excluded.touched_nanos`, id, seg, file, n, now.Unix(), now.Nanosecond()); err != nil {
			return err
		}
		count := 0
		if old == "" {
			count = 1
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO segcache_releases(release_id,bytes,segments,touched) VALUES(?,?,?,?) ON CONFLICT(release_id) DO UPDATE SET bytes=segcache_releases.bytes+excluded.bytes,segments=segcache_releases.segments+excluded.segments,touched=excluded.touched`, id, n-size, count, time.Now().Unix()); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE segcache_pool SET used=used+? WHERE id=1`, n-size); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT used FROM segcache_pool WHERE id=1`).Scan(&used)
	})
	if err != nil {
		return err
	} // Never unlink on an ambiguous commit; GC resolves it.
	lease = "" // transferred to segcache_pool in the transaction above
	if old != "" {
		s.log(s.unlink(old))
	}
	if s.c.shouldWakeSharedEvict(used) {
		s.c.signalEvict()
	}
	return nil
}
func (s *sharedCache) unlink(file string) error {
	if !validFile(file) {
		return errors.New("invalid cache file")
	}
	if err := s.checkMount(); err != nil {
		return err
	}

	// Caller only supplies immutable versions that are no longer referenced.
	if err := os.Remove(s.path(file)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ctx, cancel := s.context()
	defer cancel()
	_, err := s.db.ExecContext(ctx, `DELETE FROM segcache_files WHERE file=?`, file)
	return err
}
func transient(reason string) bool {
	return reason == "playback:live" || reason == "playback:inprogress"
}
func (s *sharedCache) pin(id, reason string, add bool) error {
	if s.closed() {
		return ErrClosed
	}
	if id == "" || reason == "" {
		return errors.New("empty release or pin reason")
	}
	owner := ""
	expires := int64(0)
	if transient(reason) {
		owner = s.node
		expires = 1 // replaced with the database clock inside the transaction
	}
	ctx, cancel := s.context()
	defer cancel()
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		if owner != "" {
			var now int64
			err = tx.QueryRowContext(ctx, "SELECT "+s.nowSQL()).Scan(&now)
			if err != nil {
				return err
			}
			expires = now + 180
		}
		if add {
			_, err = tx.ExecContext(ctx, `INSERT INTO segcache_pins(release_id,reason,owner,expires) VALUES(?,?,?,?) ON CONFLICT(release_id,reason,owner) DO UPDATE SET expires=excluded.expires`, id, reason, owner, expires)
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM segcache_pins WHERE release_id=? AND reason=? AND owner=?`, id, reason, owner)
		}
		return err
	})
	if err == nil && owner != "" {
		s.c.mu.Lock()
		if add {
			if s.active[id] == nil {
				s.active[id] = map[string]bool{}
			}
			s.active[id][reason] = true
		} else {
			delete(s.active[id], reason)
			if len(s.active[id]) == 0 {
				delete(s.active, id)
			}
		}
		s.c.mu.Unlock()
	}
	return err
}
func (s *sharedCache) pins() map[string][]string {
	ctx, cancel := s.context()
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT release_id,reason FROM segcache_pins WHERE expires=0 OR expires>`+s.nowSQL()+` ORDER BY reason`)
	if err != nil {
		s.log(err)
		return nil
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var id, reason string
		if rows.Scan(&id, &reason) == nil {
			out[id] = append(out[id], reason)
		}
	}
	s.logRows("pins", rows.Err())
	return out
}
func (s *sharedCache) usage() (int64, int64) {
	ctx, cancel := s.context()
	defer cancel()
	var n int64
	s.log(s.db.QueryRowContext(ctx, `SELECT used FROM segcache_pool WHERE id=1`).Scan(&n))
	s.c.mu.Lock()
	b := s.c.budget
	s.c.mu.Unlock()
	return n, b
}
func (s *sharedCache) releaseBytes(id string) int64 {
	ctx, cancel := s.context()
	defer cancel()
	var n int64
	s.log(s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT bytes FROM segcache_releases WHERE release_id=?),0)`, id).Scan(&n))
	return n
}

func (s *sharedCache) releaseCacheStates(ctx context.Context, ids []string) map[string]core.ReleaseCacheState {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `SELECT release_id,bytes,size,played FROM segcache_releases WHERE release_id IN (`+strings.Repeat("?,", len(ids)-1)+"?)", args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make(map[string]core.ReleaseCacheState, len(ids))
	for rows.Next() {
		var id string
		var played int64
		var state core.ReleaseCacheState
		if err := rows.Scan(&id, &state.Bytes, &state.Size, &played); err != nil {
			return nil
		}
		if played > 0 {
			state.LastPlayed = time.Unix(played, 0)
		}
		out[id] = state
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

type sharedProvenance struct {
	Source    string            `json:"source,omitempty"`
	Indexer   string            `json:"indexer,omitempty"`
	Origin    string            `json:"origin,omitempty"`
	RatingKey core.RatingKey    `json:"ratingKey,omitempty"`
	CachedAt  time.Time         `json:"cachedAt,omitzero"`
	Causes    []core.CacheCause `json:"causes,omitempty"`
}

func (s *sharedCache) recordProvenance(p core.CacheProvenance) {
	if p.ReleaseID == "" {
		return
	}
	s.c.mu.Lock()
	off := s.c.closed || (p.Play && s.c.policy.Mode == "off")
	now := s.c.now()
	s.c.mu.Unlock()
	if off {
		return
	}
	ctx, cancel := s.context()
	defer cancel()
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var raw string
		var plays, played int64
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(provenance,''),plays,played FROM segcache_releases WHERE release_id=?`, p.ReleaseID).Scan(&raw, &plays, &played)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var prov sharedProvenance
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &prov); err != nil {
				s.log(err)
				prov = sharedProvenance{}
			}
		}
		if prov.CachedAt.IsZero() {
			prov.CachedAt = now
		}
		if p.Source != "" {
			prov.Source = p.Source
		}
		if p.Indexer != "" {
			prov.Indexer = p.Indexer
		}
		if p.Origin != "" {
			prov.Origin = p.Origin
		}
		if p.RatingKey != 0 {
			prov.RatingKey = p.RatingKey
		}
		if p.Cause != "" {
			prov.Causes = mergeCause(prov.Causes, core.CacheCause{Code: p.Cause, FirstSeen: now, Shelf: p.Shelf})
		}
		body, err := json.Marshal(prov)
		if err != nil {
			return err
		}
		n, at := 0, int64(0)
		if p.Play {
			n = 1
			at = now.Unix()
		}
		// touched also marks a release without segments as recently described,
		// so Prune keeps it until its first segment lands.
		_, err = tx.ExecContext(ctx, `INSERT INTO segcache_releases(release_id,title,size,plays,played,file,provenance,touched) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(release_id) DO UPDATE SET touched=CASE WHEN segcache_releases.segments=0 THEN excluded.touched ELSE segcache_releases.touched END,title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE segcache_releases.title END,size=CASE WHEN excluded.size>0 THEN excluded.size ELSE segcache_releases.size END,plays=segcache_releases.plays+excluded.plays,played=CASE WHEN excluded.played>0 THEN excluded.played ELSE segcache_releases.played END,file=CASE WHEN excluded.file<>'' THEN excluded.file ELSE segcache_releases.file END,provenance=excluded.provenance`, p.ReleaseID, p.Title, p.Size, n, at, p.File, string(body), now.Unix())
		return err
	})
	s.log(err)
}
func (s *sharedCache) releases() []ReleaseUsage {
	ctx, cancel := s.context()
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `SELECT release_id,bytes,segments,touched,title,size,plays,played,file,provenance FROM segcache_releases WHERE segments>0 ORDER BY touched DESC`)
	if err != nil {
		s.log(err)
		return nil
	}
	var out []ReleaseUsage
	for rows.Next() {
		var r ReleaseUsage
		var touched, played int64
		var raw string
		if err = rows.Scan(&r.ReleaseID, &r.Bytes, &r.Segments, &touched, &r.Title, &r.Size, &r.Plays, &played, &r.file, &raw); err != nil {
			break
		}
		r.LastUsed = time.Unix(touched, 0)
		if played > 0 {
			r.LastPlayed = time.Unix(played, 0)
		}
		if raw != "" {
			var prov sharedProvenance
			if err := json.Unmarshal([]byte(raw), &prov); err != nil {
				s.log(err)
			} else {
				r.source = prov.Source
				r.indexer = prov.Indexer
				r.origin = prov.Origin
				r.ratingKey = prov.RatingKey
				r.cachedAt = prov.CachedAt
				r.causes = prov.Causes
			}
		}
		out = append(out, r)
	}
	s.logRows("releases", rows.Err())
	rows.Close()
	s.log(err)
	pins := s.pins()
	for i := range out {
		out[i].Pins = pins[out[i].ReleaseID]
		delete(pins, out[i].ReleaseID)
	}
	for id, p := range pins {
		out = append(out, ReleaseUsage{ReleaseID: id, Pins: p})
	}
	s.c.mu.Lock()
	policy, now := s.c.policy, s.c.now()
	s.c.mu.Unlock()
	for i := range out {
		out[i].Reason = reasonFor(&out[i], policy, now)
	}
	return out
}
func (s *sharedCache) releaseDetail(id string) (ReleaseDetail, bool) {
	ctx, cancel := s.context()
	defer cancel()
	var bytes, size int64
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT bytes,size,COALESCE(provenance,'') FROM segcache_releases WHERE release_id=?`, id).Scan(&bytes, &size, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		if len(s.pins()[id]) == 0 {
			return ReleaseDetail{}, false
		}
		return buildReleaseDetail(id, nil, 0, 0, time.Time{}), true
	}
	if err != nil {
		s.log(err)
		return ReleaseDetail{}, false
	}
	var first time.Time
	if raw != "" {
		var prov sharedProvenance
		if json.Unmarshal([]byte(raw), &prov) == nil {
			first = earliestTime(prov.CachedAt, prov.Causes)
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT segment,touched FROM segcache_segments WHERE release_id=? ORDER BY segment`, id)
	if err != nil {
		s.log(err)
		return ReleaseDetail{}, false
	}
	defer rows.Close()
	var keys []int
	var earliest int64
	for rows.Next() {
		var seg int
		var touched int64
		if rows.Scan(&seg, &touched) == nil {
			keys = append(keys, seg)
			if touched > 0 && (earliest == 0 || touched < earliest) {
				earliest = touched
			}
		}
	}
	s.logRows("release_detail", rows.Err())
	if len(keys) == 0 && len(s.pins()[id]) == 0 {
		return ReleaseDetail{}, false
	}
	if earliest > 0 {
		t := time.Unix(earliest, 0)
		if first.IsZero() || t.Before(first) {
			first = t
		}
	}
	return buildReleaseDetail(id, keys, bytes, size, first), true
}
func (s *sharedCache) remove(id string) error {
	_, err := s.evictWhere(id, false, false)
	return err
}
func (s *sharedCache) sweep(expire bool) {
	_, err := s.evictWhere("", expire, false)
	s.log(err)
}
func (s *sharedCache) sweepWatermarked() {
	for !s.closed() {
		more, err := s.evictWhere("", false, true)
		if err != nil {
			s.log(err)
			return
		}
		if !more {
			return
		}
	}
}
func (s *sharedCache) evictWhere(id string, expire bool, watermarked bool) (bool, error) {
	more, _, err := s.evictTarget(id, expire, watermarked, -1, time.Time{})
	return more, err
}
func (s *sharedCache) evictTarget(id string, expire, watermarked bool, need int64, cutoff time.Time) (bool, int64, error) {
	if err := s.checkMount(); err != nil {
		return false, 0, err
	}
	s.c.mu.Lock()
	budget, p, closed, pooled := s.c.budget, s.c.policy, s.c.closed, s.c.files != nil
	s.c.mu.Unlock()
	if closed {
		return false, 0, ErrClosed
	}
	prot, _ := s.c.protected()
	s.c.evictMu.Lock()
	defer s.c.evictMu.Unlock()
	var floorCap int64
	var floorOK bool
	if need < 0 && !(expire && pooled) {
		floorCap, floorOK = s.c.floorCap(s.sharedUsed)
	}
	s.flushPendingTouches()
	ctx, cancel := s.context()
	defer cancel()
	var files []string
	var reclaimed int64
	var reclaimID string
	var more bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var used int64
		if err := tx.QueryRowContext(ctx, `SELECT used FROM segcache_pool WHERE id=1`).Scan(&used); err != nil {
			return err
		}
		// The budget, or the free-space floor's cap on pool usage when lower.
		// The cap is absolute, so a pass that runs after another node's
		// eviction compares against the pool usage that eviction left.
		limit := usageLimit(budget, floorCap, floorOK)
		target := limit
		if need >= 0 {
			target = max(used-need, 0)
		} else if expire && pooled {
			target = -1 // expiry only; the pool ranks all eligible media under pressure
		}
		if watermarked {
			if limit < 0 {
				return nil
			}
			trigger := false
			if budget > 0 {
				high := highWatermark(budget)
				low := lowWatermark(budget)
				if low < target {
					target = low
				}
				if used >= high && used > target {
					trigger = true
				}
			}
			if floorOK && used > floorCap {
				trigger = true
			}
			if !trigger || used <= target {
				return nil
			}
		}
		within := func() bool { return target < 0 || used <= target }
		if id == "" && !expire && within() {
			return nil
		}
		// Segment-granular eviction, with a bounded batch per sweep. Shared pins
		// are checked in the same transaction as removal and accounting.
		q := `SELECT s.release_id,s.segment,s.file,s.size,s.touched,s.touched_nanos,COALESCE(r.plays,0),COALESCE(r.played,0) FROM segcache_segments s LEFT JOIN segcache_releases r ON r.release_id=s.release_id WHERE NOT EXISTS(SELECT 1 FROM segcache_pins p WHERE p.release_id=s.release_id AND (p.expires=0 OR p.expires>` + s.nowSQL() + `))`
		args := []any{}
		if id != "" {
			q += ` AND s.release_id=?`
			args = append(args, id)
		}
		if !cutoff.IsZero() {
			q += ` AND s.touched<=?`
			args = append(args, cutoff.Unix())
		}
		q += ` ORDER BY s.touched,s.touched_nanos`
		// When replay boosts or active sessions exclude candidates, keep
		// scanning until the batch contains eligible rows.
		if id == "" && len(prot) == 0 && (cutoff.IsZero() || p.Mode != "adaptive") {
			q += ` LIMIT 256`
		}
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		type candidate struct {
			id, file                                   string
			seg                                        int
			size, touched, nanos, plays, played, score int64
		}
		var cs []candidate
		for rows.Next() {
			var v candidate
			if err = rows.Scan(&v.id, &v.seg, &v.file, &v.size, &v.touched, &v.nanos, &v.plays, &v.played); err != nil {
				break
			}
			if prot[v.id] {
				continue
			}
			v.score = time.Unix(v.touched, v.nanos).UnixNano()
			if p.Mode == "adaptive" && time.Now().Unix()-v.played < 30*86400 {
				v.score += min(max(v.plays-1, 0), 8) * int64(p.ReplayBoost)
			}
			if !cutoff.IsZero() && v.score > cutoff.UnixNano() {
				continue
			}
			cs = append(cs, v)
			if id == "" && len(cs) == 256 {
				break
			}
		}
		re := rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if re != nil {
			return re
		}
		sort.Slice(cs, func(i, j int) bool { return cs[i].score < cs[j].score })
		deltas := map[string][2]int64{}
		for _, v := range cs {
			expired := expire && (p.Mode == "off" || (p.Retention > 0 && time.Since(time.Unix(v.touched, 0)) >= p.Retention))
			if id == "" && !expired && within() {
				continue
			}
			if watermarked && limit >= 0 && used <= limit && used == v.size {
				break
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM segcache_segments WHERE release_id=? AND segment=? AND file=?`, v.id, v.seg, v.file); err != nil {
				return err
			}
			d := deltas[v.id]
			d[0] += v.size
			d[1]++
			deltas[v.id] = d
			used -= v.size
			reclaimed += v.size
			files = append(files, v.file)
		}
		for id, d := range deltas {
			if _, err = tx.ExecContext(ctx, `UPDATE segcache_releases SET bytes=bytes-?,segments=segments-? WHERE release_id=?`, d[0], d[1], id); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE segcache_pool SET used=? WHERE id=1`, used); err != nil {
			return err
		}
		if reclaimed > 0 {
			// Until these files are unlinked the volume does not show the
			// space yet; floor measurements on any node count it as free.
			reclaimID = rand.Text()
			_, err = tx.ExecContext(ctx, `INSERT INTO segcache_reclaim(id,node,bytes,at) VALUES(?,?,?,`+s.nowSQL()+`)`, reclaimID, s.node, reclaimed)
			if (watermarked || need >= 0) && !within() {
				more = true
			}
		}
		return err
	})
	if err != nil {
		return false, 0, err
	}
	if s.beforeUnlink != nil {
		s.beforeUnlink()
	}
	var unlinkErr error
	for _, f := range files {
		if err := s.unlink(f); err != nil {
			unlinkErr = errors.Join(unlinkErr, err)
		}
	}
	if reclaimID != "" {
		ctx, cancel := s.context()
		_, err := s.db.ExecContext(ctx, `DELETE FROM segcache_reclaim WHERE id=?`, reclaimID)
		cancel()
		s.log(err)
	}
	s.c.mu.Lock()
	s.c.metrics.EvictedBytes += reclaimed
	s.c.mu.Unlock()
	return more, reclaimed, unlinkErr
}
func (s *sharedCache) flushPendingTouches() {
	ctx, cancel := s.context()
	defer cancel()
	s.log(s.flushTouches(ctx))
}

func (s *sharedCache) heartbeat() {
	s.flushPendingTouches()
	ctxGC, stopGC := s.context()
	_, gcErr := s.db.ExecContext(ctxGC, `DELETE FROM segcache_writes WHERE expires<=`+s.nowSQL())
	stopGC()
	s.log(gcErr)
	ctx, cancel := s.context()
	defer cancel()
	// Reclaim records of a node that died mid-unlink no longer count.
	_, err := s.db.ExecContext(ctx, `DELETE FROM segcache_reclaim WHERE at <= `+s.nowSQL()+`-?`, reclaimStale)
	s.log(err)
	s.c.mu.Lock()
	var pins [][2]string
	for id, rs := range s.active {
		for r := range rs {
			pins = append(pins, [2]string{id, r})
		}
	}
	s.c.mu.Unlock()
	for _, p := range pins {
		_, err := s.db.ExecContext(ctx, `UPDATE segcache_pins SET expires=`+s.nowSQL()+`+180 WHERE release_id=? AND reason=? AND owner=?`, p[0], p[1], s.node)
		s.log(err)
	}
	// Immutable abandoned allocations are safe to reclaim. Never scan or delete
	// another node's live temp files, and never recreate an unmounted NAS path.
	if s.checkMount() != nil {
		return
	}
	rows, err := s.db.QueryContext(ctx, `SELECT file FROM segcache_files f WHERE created<? AND NOT EXISTS(SELECT 1 FROM segcache_segments s WHERE s.file=f.file) LIMIT 256`, time.Now().Add(-24*time.Hour).Unix())
	if err != nil {
		return
	}
	var files []string
	for rows.Next() {
		var f string
		if rows.Scan(&f) == nil {
			files = append(files, f)
		}
	}
	s.logRows("heartbeat", rows.Err())
	rows.Close()
	for _, f := range files {
		s.log(s.unlink(f))
	}
}

// releaseRetention is how long a shared release row outlives its last
// segment. It matches the replay-boost window, so pruning never changes an
// eviction score.
const releaseRetention = 30 * 24 * time.Hour

// Prune deletes shared release rows that have no cached segments, no pins,
// and neither a touch nor a play within releaseRetention. A local cache keeps
// no rows and returns 0. The outer predicates are rechecked against a row a
// concurrent Put just refilled.
func (c *Cache) Prune(ctx context.Context) (int64, error) {
	if c == nil || c.shared == nil {
		return 0, nil
	}
	c.mu.Lock()
	now := c.now()
	c.mu.Unlock()
	nowSec := now.Unix()
	cutoff := now.Add(-releaseRetention).Unix()
	pins, err := store.PruneBatched(ctx, c.shared.db,
		`DELETE FROM segcache_pins WHERE (release_id,reason,owner) IN (SELECT release_id,reason,owner FROM segcache_pins WHERE expires>0 AND expires<=? LIMIT ?)`,
		nowSec)
	if err != nil {
		return pins, err
	}
	releases, err := store.PruneBatched(ctx, c.shared.db,
		`DELETE FROM segcache_releases WHERE segments=0 AND bytes=0 AND touched<? AND release_id IN (SELECT r.release_id FROM segcache_releases r WHERE r.segments=0 AND r.touched<? AND r.bytes=0 AND r.played<? AND NOT EXISTS(SELECT 1 FROM segcache_pins p WHERE p.release_id=r.release_id AND (p.expires=0 OR p.expires>?)) ORDER BY r.touched LIMIT ?)`,
		cutoff, cutoff, cutoff, nowSec)
	return pins + releases, err
}

// CheckVolume verifies the shared cache volume's identity before another
// subsystem reads or writes its files. A local cache has no mount marker.
func (c *Cache) CheckVolume() error {
	if c.shared != nil {
		return c.shared.checkMount()
	}
	return nil
}

// Shared reports whether this cache uses the cluster's NAS pool.
func (c *Cache) Shared() bool { return c.shared != nil }

// StorageError is intentionally suitable for the owner UI and contains no credentials.
func (c *Cache) StorageError() string {
	if c.shared != nil {
		if err := c.shared.checkMount(); err != nil {
			return err.Error()
		}
		ctx, cancel := c.shared.context()
		defer cancel()
		if err := c.shared.db.PingContext(ctx); err != nil {
			return "Shared cache database is unavailable"
		}
	}
	return ""
}

// SharedPinTx joins a fenced preloader transaction. This package owns the pin
// SQL; the caller owns its lease check. Both locks live until the same commit.
func (c *Cache) SharedPinTx(ctx context.Context, tx *sql.Tx, id, reason string, add bool) error {
	if c.shared == nil {
		return errors.New("not a shared cache")
	}
	if err := store.LockKey(ctx, store.DialectOf(c.shared.db), tx, "segcache:pool"); err != nil {
		return err
	}
	var err error
	if add {
		_, err = tx.ExecContext(ctx, `INSERT INTO segcache_pins(release_id,reason,owner,expires) VALUES(?,?,'',0) ON CONFLICT(release_id,reason,owner) DO NOTHING`, id, reason)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM segcache_pins WHERE release_id=? AND reason=? AND owner=''`, id, reason)
	}
	return err
}

// ValidateSharedMount checks a proposed mount without creating a pool or moving
// bytes. A missing marker on an existing pool is a different/unmounted share.
func ValidateSharedMount(dir string, db *sql.DB) error {
	if db == nil {
		return errors.New("shared cache database is unavailable")
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return errors.New("mount the NAS directory on this node before saving")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var token string
	err = db.QueryRowContext(ctx, `SELECT token FROM segcache_pool WHERE id=1`).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		entries, e := os.ReadDir(dir)
		if e != nil {
			return e
		}
		if len(entries) > 0 {
			return errors.New("choose an empty dedicated directory for the new shared pool")
		}
		return nil
	}
	if err != nil {
		return errors.New("cannot verify the shared cache database")
	}
	b, err := os.ReadFile(filepath.Join(dir, ".ether-shared-cache"))
	if err != nil || string(b) != token {
		return errors.New("this directory does not expose this server's cache pool marker; mount the original NAS share")
	}
	return nil
}

func writeSharedSegment(path string, head, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	err = writeSegmentParts(f, head, b)
	if err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err == nil {
		err = ce
	}
	return err
}
func (s *sharedCache) closed() bool { s.c.mu.Lock(); defer s.c.mu.Unlock(); return s.c.closed }

func (s *sharedCache) nowSQL() string {
	if store.DialectOf(s.db) == store.Postgres {
		return "CAST(EXTRACT(EPOCH FROM clock_timestamp()) AS BIGINT)"
	}
	return "CAST(strftime('%s','now') AS INTEGER)"
}

// ReleaseSizes is a single metadata query regardless of shelf or segment count.
func (c *Cache) ReleaseSizes() map[string]int64 {
	out := map[string]int64{}
	if c.shared == nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		for id, r := range c.rels {
			out[id] = r.bytes
		}
		return out
	}
	ctx, cancel := c.shared.context()
	defer cancel()
	rows, err := c.shared.db.QueryContext(ctx, `SELECT release_id,bytes FROM segcache_releases WHERE bytes>0`)
	if err != nil {
		c.shared.log(err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int64
		if rows.Scan(&id, &n) == nil {
			out[id] = n
		}
	}
	c.shared.logRows("releaseSizes", rows.Err())
	return out
}
