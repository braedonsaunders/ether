package livetv

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const guideImportBatch = 100

// Guide staging and cleanup have their own short SQLite writer turns.
// Start with a small sample and learn the cost from time inside the writer,
// including commit. A slow turn cuts the next batch immediately.
const (
	guideImportStartRows  = 8
	guideImportHoldTarget = 150 * time.Millisecond
)

type guideImportPace struct {
	next int
	// bulk keeps the write-ahead log within its budget (store.RunChunkTx),
	// however long that takes. An import, which somebody may be waiting for,
	// waits only guideImportLogWait for it.
	bulk bool
	held time.Duration // the last batch's turn
}

// guideImportLogWait is how long one import waits in total for the write-ahead
// log. A database copy, backup or check can keep the log for much longer, and
// the import then goes on writing beside it.
const guideImportLogWait = 2 * time.Minute

func (p *guideImportPace) rows() int {
	if p.next == 0 {
		return guideImportStartRows
	}
	return p.next
}

func (p *guideImportPace) observe(rows int, held time.Duration) {
	next := rows + (rows+1)/2
	if held > 0 {
		next = min(next, int(int64(rows)*int64(guideImportHoldTarget)/int64(held)))
	}
	p.next = min(max(next, 1), guideImportBatch)
}

// Generation keys occupy the existing tables' source_id key space. This
// keeps their window, title and full-text indexes usable during staging.
const guideGenerationSchema = `
CREATE TABLE livetv_guide_generations (
 storage_id TEXT PRIMARY KEY,
 source_id TEXT NOT NULL,
 active INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX livetv_guide_generations_source ON livetv_guide_generations(source_id, active);
CREATE INDEX livetv_guide_generations_retired ON livetv_guide_generations(source_id) WHERE active=0;
CREATE UNIQUE INDEX livetv_guide_generations_active ON livetv_guide_generations(source_id) WHERE active=1;
CREATE INDEX livetv_numbers_seen ON livetv_numbers(seen_ms);
`

func init() {
	sqliteDDL := guideGenerationDDL(false)
	store.Register("livetv", 41, sqliteDDL)
	store.RegisterDialect("livetv", 41, store.Postgres, guideGenerationDDL(true))
}

func guideGenerationDDL(postgres bool) string {
	ddl := guideGenerationSchema
	guideColumns := "guide_id, name, logo, names"
	if postgres {
		guideColumns += ", search_name, search_id, search_names"
	}
	for _, table := range []struct{ name, columns string }{
		{"programmes", "channel_id, start_ms, end_ms, data, title_key"},
		{"guide_channels", guideColumns},
	} {
		physical := "livetv_" + table.name
		ddl += fmt.Sprintf(`
CREATE VIEW livetv_active_%s AS
 SELECT p.source_id, %s FROM %s p
 WHERE NOT EXISTS (SELECT 1 FROM livetv_guide_generations g WHERE g.storage_id=p.source_id)
 AND NOT EXISTS (SELECT 1 FROM livetv_guide_generations g WHERE g.source_id=p.source_id AND g.active=1)
 UNION ALL
 SELECT g.source_id, %s FROM livetv_guide_generations g
 JOIN %s p ON p.source_id=g.storage_id WHERE g.active=1;
`, table.name, table.columns, physical, table.columns, physical)
	}
	return ddl
}

type guideGeneration struct {
	source, current, staged string
	writes                  importWrites
	upsertProgrammes        []generationProgramme
	deleteProgrammes        []programmeKey
	upsertChannels          map[string]guideChannelRow
	deleteChannels          []string
	loginChanged            bool
}

// Use this expression with a source already bound by the caller's query.
// Resolving the partition before a keyed read keeps the existing indexes
// usable for point lookups and batched guide windows.
func guideStorageFor(source string) string {
	return `COALESCE((SELECT storage_id FROM livetv_guide_generations
		WHERE source_id=` + source + ` AND active=1),
		CASE WHEN NOT EXISTS (SELECT 1 FROM livetv_guide_generations WHERE storage_id=` + source + `)
		THEN ` + source + ` END)`
}

func guideStorageParam() string {
	return `(SELECT ` + guideStorageFor("ch.source_id") + ` FROM (SELECT CAST(? AS TEXT) AS source_id) ch)`
}

func currentGuideStorage(ctx context.Context, q store.Querier, source string) (string, error) {
	var id string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(
		(SELECT storage_id FROM livetv_guide_generations WHERE source_id=? AND active=1), ?)`, source, source).Scan(&id)
	return id, err
}

// prepareGuideGeneration compares against one published guide. The refresh
// lease serializes imports for this source. The publication transaction also
// checks the lineup revision used to compute archive retention.
func (s *Service) prepareGuideGeneration(ctx context.Context, src Source, plan programmePlan, g XMLGuide, archiveSince map[string]int64, saved func(int)) (guideGeneration, error) {
	gen := guideGeneration{source: src.ID}
	db := s.o.DB
	var err error
	gen.current, err = currentGuideStorage(ctx, db, src.ID)
	if err != nil {
		return gen, err
	}
	want, err := planGuideChannels(g)
	if err != nil {
		return gen, err
	}
	var legacyRetired bool
	if gen.current == src.ID {
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_guide_generations WHERE storage_id=?)`, src.ID).Scan(&legacyRetired); err != nil {
			return gen, err
		}
	}
	if legacyRetired {
		gen.current = ""
	}
	programmes, err := gen.compareProgrammes(ctx, db, src.UpdatedAt, plan, archiveSince)
	if err != nil {
		return gen, err
	}
	if err = gen.compareGuideChannels(ctx, db, want); err != nil {
		return gen, err
	}
	logins, changed, err := s.prepareImportLoginRows(ctx, src, gen.current)
	if err != nil {
		return gen, err
	}
	gen.loginChanged = changed
	delta := len(gen.upsertProgrammes) + len(gen.deleteProgrammes) + len(gen.upsertChannels) + len(gen.deleteChannels)
	if delta <= guideImportBatch && !gen.loginChanged && !legacyRetired {
		return gen, nil
	}
	// The guide before the last one goes first: one old guide beside the new one
	// is all that is ever stored.
	if err := s.awaitGuideCleanup(ctx, src.ID); err != nil {
		return gen, err
	}
	gen.staged = "guide-generation:" + randomID()
	if _, err := db.ExecContext(ctx, `INSERT INTO livetv_guide_generations(storage_id,source_id) VALUES(?,?)`, gen.staged, src.ID); err != nil {
		return gen, err
	}
	logWait := guideImportLogWait
	if err := stageGuideImportRows(ctx, db, programmes, `INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data,title_key) VALUES `,
		"(?,?,?,?,?,?)", &logWait, func(args []any, p generationProgramme) []any {
			return append(args, gen.staged, p.channel, p.start, p.end, p.data, p.title)
		}, saved); err != nil {
		return gen, err
	}
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	if err := stageGuideImportRows(ctx, db, ids, `INSERT INTO livetv_guide_channels(source_id,guide_id,name,logo,names) VALUES `,
		"(?,?,?,?,?)", &logWait, func(args []any, id string) []any {
			r := want[id]
			return append(args, gen.staged, id, r.name, r.logo, r.names)
		}, nil); err != nil {
		return gen, err
	}
	if err := stageGuideImportRows(ctx, db, logins, `INSERT INTO livetv_login_streams(source_id,login_id,stream_key,url) VALUES `,
		"(?,?,?,?)", &logWait, func(args []any, login importLoginRow) []any {
			return append(args, gen.staged, login.id, login.key, login.sealed)
		}, nil); err != nil {
		return gen, err
	}
	return gen, nil
}

type generationProgramme struct {
	programmeKey
	end   int64
	data  []byte
	title sql.NullString
}

func (gen *guideGeneration) compareProgrammes(ctx context.Context, db *sql.DB, now time.Time, plan programmePlan, archiveSince map[string]int64) ([]generationProgramme, error) {
	rows, err := db.QueryContext(ctx, `SELECT channel_id,start_ms,end_ms,data,title_key FROM livetv_programmes WHERE source_id=?`, gen.current)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	programmes := make([]generationProgramme, 0, len(plan.order))
	seen := make(map[programmeKey]bool, len(plan.order))
	for rows.Next() {
		var p generationProgramme
		if err := rows.Scan(&p.channel, &p.start, &p.end, &p.data, &p.title); err != nil {
			return nil, err
		}
		incoming, exists := plan.in[p.programmeKey]
		if exists {
			seen[p.programmeKey] = true
			if p.end == incoming.end && bytes.Equal(p.data, incoming.data) && p.title.String == incoming.key {
				gen.writes.ProgrammesKept++
			} else {
				gen.writes.ProgrammesWritten++
				gen.upsertProgrammes = append(gen.upsertProgrammes, generationProgramme{p.programmeKey, incoming.end, incoming.data, sql.NullString{String: incoming.key, Valid: true}})
			}
		} else if since, archived := archiveSince[p.channel]; archived && p.end <= now.UnixMilli() && p.end >= since {
			gen.writes.ProgrammesKept++
			if !p.title.Valid {
				if title, ok := storedTitleKey(p.data); ok {
					p.title = sql.NullString{String: title, Valid: true}
					gen.writes.ProgrammesWritten++
					gen.upsertProgrammes = append(gen.upsertProgrammes, p)
				}
			}
			programmes = append(programmes, p)
		} else {
			gen.writes.ProgrammesDeleted++
			gen.deleteProgrammes = append(gen.deleteProgrammes, p.programmeKey)
		}
	}
	for _, key := range plan.order {
		p := plan.in[key]
		row := generationProgramme{key, p.end, p.data, sql.NullString{String: p.key, Valid: true}}
		if !seen[key] {
			gen.writes.ProgrammesWritten++
			gen.upsertProgrammes = append(gen.upsertProgrammes, row)
		}
		programmes = append(programmes, row)
	}
	return programmes, rows.Err()
}

func (gen *guideGeneration) compareGuideChannels(ctx context.Context, db *sql.DB, want map[string]guideChannelRow) error {
	rows, err := db.QueryContext(ctx, `SELECT guide_id,name,logo,names FROM livetv_guide_channels WHERE source_id=?`, gen.current)
	if err != nil {
		return err
	}
	defer rows.Close()
	gen.upsertChannels = make(map[string]guideChannelRow, len(want))
	for id, row := range want {
		gen.upsertChannels[id] = row
	}
	for rows.Next() {
		var id string
		var r guideChannelRow
		if err := rows.Scan(&id, &r.name, &r.logo, &r.names); err != nil {
			return err
		}
		if next, ok := want[id]; !ok {
			gen.writes.GuideChannelsDeleted++
			gen.deleteChannels = append(gen.deleteChannels, id)
		} else if next == r {
			delete(gen.upsertChannels, id)
		}
	}
	gen.writes.GuideChannelsWritten = len(gen.upsertChannels)
	return rows.Err()
}

func (gen guideGeneration) publish(ctx context.Context, tx *sql.Tx) error {
	if gen.staged == "" {
		return gen.applyDelta(ctx, tx)
	}
	if gen.current == gen.source || gen.current == "" {
		// Record the legacy partition too so cleanup can resume after a crash.
		if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_guide_generations(storage_id,source_id) VALUES(?,?) ON CONFLICT(storage_id) DO NOTHING`, gen.source, gen.source); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE livetv_guide_generations SET active=0 WHERE storage_id=?`, gen.current); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE livetv_guide_generations SET active=1 WHERE storage_id=?`, gen.staged)
	return err
}

const (
	// guideCleanupWait is how long a refresh that needs a new guide waits for
	// the old ones to go. Removing goes on beside it after that.
	guideCleanupWait = 2 * time.Minute
	// guideWaitLeft is how much guide must be left for a due refresh to wait for
	// the removal instead, and guideWaitRetry how long it waits each time.
	guideWaitLeft  = 24 * time.Hour
	guideWaitRetry = 10 * time.Minute
)

func (s *Service) awaitGuideCleanup(ctx context.Context, source string) error {
	wait, cancel := context.WithTimeout(ctx, guideCleanupWait)
	defer cancel()
	if err := s.cleanGuideGenerations(wait, source); err != nil && wait.Err() == nil {
		return err
	}
	return ctx.Err()
}

// waitForGuideCleanup puts a due refresh off while guides from before are still
// being removed, as long as most channels have a day of guide left. Otherwise
// every refresh of a large guide would add another copy.
func (s *Service) waitForGuideCleanup(ctx context.Context, source string) bool {
	if store.DialectOf(s.o.DB) != store.SQLite {
		return false
	}
	now := s.o.Now()
	var wait bool
	err := s.o.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_guide_generations WHERE source_id=? AND active=0) AND
		(SELECT COUNT(ends)>0 AND 2*COUNT(CASE WHEN ends>=? THEN 1 END)>=COUNT(ends) FROM (
			SELECT (SELECT MAX(end_ms) FROM livetv_programmes p WHERE p.source_id=`+guideStorageParam()+` AND p.channel_id=c.guide) AS ends
			FROM (SELECT DISTINCT json_extract(data,'$.guideId') AS guide FROM livetv_channels
				WHERE coalesce(nullif(json_extract(data,'$.guideSourceId'),''),json_extract(data,'$.sourceId'))=?) c))`,
		source, now.Add(guideWaitLeft).UnixMilli(), source, source).Scan(&wait)
	if err != nil || !wait {
		s.guideWaits.Delete(source)
		return false
	}
	s.guideWaits.Store(source, now.Add(guideWaitRetry))
	s.startGuideCleanup()
	return true
}

// retiredGuides lists a source's unpublished partitions. The caller holds the
// refresh lease, so none belongs to an import that is still writing it.
func (s *Service) retiredGuides(ctx context.Context, source string) (ids []string, err error) {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT storage_id FROM livetv_guide_generations WHERE source_id=? AND active=0`, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Service) cleanGuideGenerations(ctx context.Context, source string) error {
	ids, err := s.retiredGuides(ctx, source)
	if err != nil {
		return err
	}
	return s.deleteGuides(ctx, source, ids)
}

// deleteGuides removes retired partitions, which no import takes up again. Each
// DELETE uses the source_id index and releases the writer promptly.
func (s *Service) deleteGuides(ctx context.Context, source string, ids []string) (err error) {
	db := s.o.DB
	if len(ids) == 0 {
		return nil
	}
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_sources WHERE id=?)`, source).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		// Keep the retirement markers until the deleted source's watch rows
		// are gone, so a later cleanup can resume after interruption.
		if _, err := deleteGuideImportBatches(ctx, db, "livetv_catchup_watch", "guide_source=?", source); err != nil {
			return err
		}
	}
	var deleted int64
	defer func() {
		// The current guide's size is the one of its last import.
		var current sql.NullInt64
		_ = db.QueryRowContext(context.WithoutCancel(ctx), `SELECT json_extract(data,'$.programmeCount') FROM livetv_sources WHERE id=?`, source).Scan(&current)
		s.logger().Info("removed old Live TV guides", "source", source, "old_guides", len(ids),
			"programmes_deleted", deleted, "current_programmes", current.Int64, "complete", err == nil)
	}()
	for _, id := range ids {
		for _, table := range []string{"livetv_programmes", "livetv_guide_channels", "livetv_login_streams"} {
			n, err := deleteGuideImportBatches(ctx, db, table, "source_id=?", id)
			if table == "livetv_programmes" {
				deleted += n
			}
			if err != nil {
				return err
			}
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM livetv_guide_generations WHERE storage_id=? AND active=0`, id); err != nil {
			return err
		}
	}
	return nil
}

func deleteGuideImportBatches(ctx context.Context, db *sql.DB, table, where string, key any) (deleted int64, err error) {
	pace := guideImportPace{bulk: true}
	for {
		limit := pace.rows()
		n, err := pace.exec(ctx, db, limit, `DELETE FROM `+table+` WHERE rowid IN
			(SELECT rowid FROM `+table+` WHERE `+where+` LIMIT ?)`, key, limit)
		if err != nil {
			return deleted, err
		}
		deleted += n
		if n < int64(limit) {
			return deleted, nil
		}
		// Leave the disk and the processor to others for as long.
		select {
		case <-ctx.Done():
			return deleted, ctx.Err()
		case <-time.After(pace.held):
		}
	}
}

type importLoginRow struct{ id, key, sealed string }

func (s *Service) prepareImportLoginRows(ctx context.Context, src Source, storage string) ([]importLoginRow, bool, error) {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT login_id,stream_key,url FROM livetv_login_streams WHERE source_id=?`, storage)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	type streamKey struct{ id, key string }
	current := make(map[streamKey]string)
	for rows.Next() {
		var r importLoginRow
		if err := rows.Scan(&r.id, &r.key, &r.sealed); err != nil {
			return nil, false, err
		}
		current[streamKey{r.id, r.key}] = r.sealed
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	var logins []importLoginRow
	changed := false
	for id, streams := range src.loginStreams {
		for key, raw := range streams {
			sealed, exists := current[streamKey{id, key}]
			old, _, err := config.OpenWith(s.o.Sealer, sealed, "livetv_login_streams", src.ID, id, key)
			if !exists || err != nil || old != raw {
				changed = true
				sealed, err = config.SealWith(s.o.Sealer, raw, "livetv_login_streams", src.ID, id, key)
				if err != nil {
					return nil, false, err
				}
			}
			logins = append(logins, importLoginRow{id, key, sealed})
		}
	}
	return logins, changed || len(current) != len(logins), nil
}

// Small refreshes keep their row-level writes. The comparison runs before
// acquiring the writer, and publication applies at most one batch of changes.
func (gen guideGeneration) applyDelta(ctx context.Context, tx *sql.Tx) error {
	for _, p := range gen.deleteProgrammes {
		if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_programmes WHERE source_id=? AND channel_id=? AND start_ms=?`, gen.current, p.channel, p.start); err != nil {
			return err
		}
	}
	if len(gen.upsertProgrammes) > 0 {
		args := make([]any, 0, len(gen.upsertProgrammes)*6)
		for _, p := range gen.upsertProgrammes {
			args = append(args, gen.current, p.channel, p.start, p.end, p.data, p.title)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data,title_key) VALUES `+
			batchValues("(?,?,?,?,?,?)", len(gen.upsertProgrammes))+`
			ON CONFLICT(source_id,channel_id,start_ms) DO UPDATE SET end_ms=excluded.end_ms,data=excluded.data,title_key=excluded.title_key`, args...); err != nil {
			return err
		}
	}
	for _, id := range gen.deleteChannels {
		if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_guide_channels WHERE source_id=? AND guide_id=?`, gen.current, id); err != nil {
			return err
		}
	}
	if len(gen.upsertChannels) > 0 {
		args := make([]any, 0, len(gen.upsertChannels)*5)
		for id, r := range gen.upsertChannels {
			args = append(args, gen.current, id, r.name, r.logo, r.names)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_guide_channels(source_id,guide_id,name,logo,names) VALUES `+
			batchValues("(?,?,?,?,?)", len(gen.upsertChannels))+`
			ON CONFLICT(source_id,guide_id) DO UPDATE SET name=excluded.name,logo=excluded.logo,names=excluded.names`, args...); err != nil {
			return err
		}
	}
	return nil
}

func batchValues(tuple string, n int) string {
	return strings.TrimSuffix(strings.Repeat(tuple+",", n), ",")
}

func stageGuideImportRows[T any](ctx context.Context, db *sql.DB, rows []T, query, tuple string, logWait *time.Duration, bind func([]any, T) []any, saved func(int)) error {
	var pace guideImportPace
	for count := 0; count < len(rows); {
		batch := rows[count:min(count+pace.rows(), len(rows))]
		args := make([]any, 0, len(batch)*strings.Count(tuple, "?"))
		for _, row := range batch {
			args = bind(args, row)
		}
		if *logWait > 0 {
			began := time.Now()
			wait, cancel := context.WithTimeout(ctx, *logWait)
			_ = store.WaitWALBudget(wait, db)
			cancel()
			*logWait -= time.Since(began)
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if _, err := pace.exec(ctx, db, len(batch), query+batchValues(tuple, len(batch)), args...); err != nil {
			return err
		}
		count += len(batch)
		if saved != nil {
			saved(count)
		}
	}
	return nil
}

func (p *guideImportPace) exec(ctx context.Context, db *sql.DB, rows int, query string, args ...any) (int64, error) {
	var began time.Time
	var changed int64
	run := store.RunBackgroundTx
	if p.bulk {
		run = store.RunChunkTx
	}
	err := run(ctx, db, func(tx *sql.Tx) error {
		began = time.Now()
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		changed, err = result.RowsAffected()
		return err
	})
	if err == nil {
		p.held = time.Since(began)
		p.observe(rows, p.held)
	}
	return changed, err
}

// SQLite admits short follow-up writes through the background writer gate.
func (s *Service) sqliteGuideWriter(ctx context.Context, sourceID string) guideImportWriter {
	return func(write func(*sql.Tx) error) error {
		return store.RunBackgroundTx(ctx, s.o.DB, func(tx *sql.Tx) error {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_sources WHERE id=?)`, sourceID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return core.ErrNotFound
			}
			return write(tx)
		})
	}
}

// startGuideCleanup asks guideCleanupLoop for a pass if there is an old guide.
func (s *Service) startGuideCleanup() {
	if store.DialectOf(s.o.DB) != store.SQLite {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var old bool
	if err := s.o.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_guide_generations WHERE active=0)`).Scan(&old); err == nil && !old {
		return
	}
	select {
	case s.guideCleanupWake <- struct{}{}:
	default: // a pass is asked for already
	}
}

// guideCleanupLoop removes old guides until none is left. It lives as long as
// the service, not as Live TV: whoever removes the last source has no channels
// any more, but still its guides. It holds no refresh lease while it deletes,
// which can take hours after many refreshes of a large guide, and the retired
// partitions stay marked, so a later pass or start goes on where it ended.
func (s *Service) guideCleanupLoop(ctx context.Context) {
	defer close(s.guideCleanupDone)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.guideCleanupWake:
			s.reclaimIdleGuides(ctx)
		}
	}
}

func (s *Service) cleanupSQLiteImport(ctx context.Context, src Source, pruneNumbers bool) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := s.pruneSQLiteCatchUpWatch(ctx, src.ID, src.UpdatedAt); err != nil && ctx.Err() == nil {
		s.logger().Warn("could not prune Live TV catch-up state", "source", src.ID, "error", err)
	}
	if pruneNumbers {
		if err := s.pruneImportedNumbers(ctx, src.UpdatedAt); err != nil && ctx.Err() == nil {
			s.logger().Warn("could not clean up old Live TV channel numbers", "source", src.ID, "error", err)
		}
	}
}

// Reclaim work left by a canceled import, process exit, or source deletion.
// Take the same lease as import to learn which partitions are unpublished.
func (s *Service) reclaimIdleGuides(ctx context.Context) {
	for ctx.Err() == nil {
		var source string
		err := s.o.DB.QueryRowContext(ctx, `SELECT g.source_id
			FROM livetv_guide_generations g
			WHERE g.active=0 AND NOT EXISTS (
				SELECT 1 FROM livetv_refresh_leases l WHERE l.id=g.source_id AND l.until_ms>?)
			ORDER BY g.source_id LIMIT 1`, s.o.Now().UnixMilli()).Scan(&source)
		if err != nil {
			return
		}
		release, err := s.acquireRefresh(ctx, source)
		if err != nil {
			return
		}
		ids, err := s.retiredGuides(ctx, source)
		release()
		if err == nil {
			err = s.deleteGuides(ctx, source, ids)
		}
		if err != nil {
			if ctx.Err() == nil {
				s.logger().Warn("could not clean up Live TV guide rows", "source", source, "error", err)
			}
			return
		}
	}
}
