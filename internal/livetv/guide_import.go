package livetv

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A source refresh writes only what changed. Re-importing an unchanged guide
// rewrites no row, so it costs no WAL or write-gate time and does not move the
// viewer-policy epoch that every row write on these tables advances. A
// changed rating changes a programme's stored data, so it is written (and
// moves the epoch) like any other change.

// importWrites counts what one import wrote.
type importWrites struct {
	ProgrammesWritten, ProgrammesDeleted, ProgrammesKept int
	ChannelsWritten, ChannelsDeleted                     int
	GuideChannelsWritten, GuideChannelsDeleted           int
}

func (w importWrites) changed() bool {
	return w.ProgrammesWritten+w.ProgrammesDeleted+w.ChannelsWritten+w.ChannelsDeleted+w.GuideChannelsWritten+w.GuideChannelsDeleted > 0
}

// programmePlan is an incoming guide encoded for writeProgrammes, prepared
// before the import takes the writer.
type programmePlan struct {
	in    map[programmeKey]*programmeIn
	order []programmeKey
}

type programmeIn struct {
	end  int64
	data []byte
	key  string // catch-up title key
	seen bool
}

func planProgrammes(ps []Programme) (programmePlan, error) {
	ps = dedupeProgrammes(ps)
	p := programmePlan{in: make(map[programmeKey]*programmeIn, len(ps)), order: make([]programmeKey, 0, len(ps))}
	for _, pr := range ps {
		b, err := json.Marshal(pr)
		if err != nil {
			return p, err
		}
		k := guideProgrammeKey(pr)
		p.order = append(p.order, k)
		p.in[k] = &programmeIn{end: pr.End.UnixMilli(), data: b, key: programmeTitleKey(pr.Item.Title)}
	}
	return p, nil
}

// guideImportWriter writes one batch in either the SQLite import transaction
// or a short PostgreSQL transaction.
type guideImportWriter func(func(*sql.Tx) error) error

func inGuideImportTx(tx *sql.Tx) guideImportWriter {
	return func(write func(*sql.Tx) error) error { return write(tx) }
}

func (s *Service) postgresGuideWriter(ctx context.Context, sourceID string) guideImportWriter {
	return func(write func(*sql.Tx) error) error {
		for {
			if err := yieldGuideImport(ctx); err != nil {
				return err
			}
			retry, err := s.postgresGuideBatch(ctx, sourceID, write)
			if !retry {
				return err
			}
		}
	}
}

func yieldGuideImport(ctx context.Context) error {
	timer := time.NewTimer(5 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Service) postgresGuideBatch(ctx context.Context, sourceID string, write func(*sql.Tx) error) (retry bool, err error) {
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if locked, err := tryImportChannelWriter(ctx, tx); err != nil || !locked {
		return err == nil, err
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '250ms'`); err != nil {
		return false, err
	}
	// Source deletion shares the channel writer lock. Stop cleanly if the
	// source was removed between commits. The refresh lease excludes another
	// import of the same source while these batches are in progress.
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_sources WHERE id=?)`, sourceID).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, core.ErrNotFound
	}
	if err := write(tx); err != nil {
		var state interface{ SQLState() string }
		if errors.As(err, &state) && (state.SQLState() == "55P03" || state.SQLState() == "40P01") {
			return true, nil
		}
		return false, err
	}
	return false, tx.Commit()
}

func writeProgrammes(ctx context.Context, tx *sql.Tx, batch int, sourceID string, plan programmePlan, now time.Time, archiveSince map[string]int64, saved func(int)) (importWrites, error) {
	return applyProgrammes(ctx, tx, inGuideImportTx(tx), batch, 0, sourceID, plan, now, archiveSince, saved)
}

// applyProgrammes compares exact stored bytes and retains omitted, ended
// programmes inside their archive windows. PostgreSQL reads by primary-key
// pages, releasing its connection between pages and before all writes.
func applyProgrammes(ctx context.Context, read queryer, writeBatch guideImportWriter, batch, pageSize int, sourceID string, plan programmePlan, now time.Time, archiveSince map[string]int64, saved func(int)) (importWrites, error) {
	var w importWrites
	in, order := plan.in, plan.order
	nowMS := now.UnixMilli()
	var gone []programmeKey
	var rekey []titleKeyRow
	var after programmeKey
	haveAfter := false
	for {
		q := `SELECT channel_id, start_ms, end_ms, data, title_key FROM livetv_programmes WHERE source_id=?`
		args := []any{sourceID}
		if pageSize > 0 {
			if haveAfter {
				q += ` AND (channel_id,start_ms) > (?,?)`
				args = append(args, after.channel, after.start)
			}
			q += ` ORDER BY channel_id,start_ms LIMIT ?`
			args = append(args, pageSize)
		}
		rows, err := read.QueryContext(ctx, q, args...)
		if err != nil {
			return w, err
		}
		count := 0
		for rows.Next() {
			var k programmeKey
			var end int64
			var data []byte
			var key sql.NullString
			if err := rows.Scan(&k.channel, &k.start, &end, &data, &key); err != nil {
				rows.Close()
				return w, err
			}
			after, haveAfter = k, true
			count++
			cur, ok := in[k]
			switch {
			case !ok:
				if since, archived := archiveSince[k.channel]; archived && end <= nowMS && end >= since {
					w.ProgrammesKept++
					if !key.Valid {
						if stored, readable := storedTitleKey(data); readable {
							rekey = append(rekey, titleKeyRow{source: sourceID, channel: k.channel, start: k.start, key: stored})
						}
					}
					continue
				}
				gone = append(gone, k)
			case cur.end == end && bytes.Equal(cur.data, data) && key.String == cur.key:
				cur.seen = true
				w.ProgrammesKept++
			}
		}
		if err := rows.Close(); err != nil {
			return w, err
		}
		if err := rows.Err(); err != nil {
			return w, err
		}
		if pageSize == 0 || count < pageSize {
			break
		}
		if err := yieldGuideImport(ctx); err != nil {
			return w, err
		}
	}
	// A kept row written without its key (a restore, or an older node during
	// an upgrade) is keyed here; an incoming row whose stored key differs is
	// rewritten below.
	for keys := range slices.Chunk(rekey, batch) {
		if err := writeBatch(func(tx *sql.Tx) error { return updateTitleKeys(ctx, tx, keys) }); err != nil {
			return w, err
		}
	}
	var write []programmeKey
	for _, k := range order {
		if !in[k].seen {
			write = append(write, k)
		}
	}
	for start := 0; start < len(write); start += batch {
		end := min(start+batch, len(write))
		marks := make([]string, 0, end-start)
		args := make([]any, 0, (end-start)*6)
		for _, k := range write[start:end] {
			p := in[k]
			marks = append(marks, "(?,?,?,?,?,?)")
			args = append(args, sourceID, k.channel, k.start, p.end, p.data, p.key)
		}
		if err := writeBatch(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data,title_key) VALUES `+strings.Join(marks, ",")+`
			ON CONFLICT(source_id,channel_id,start_ms) DO UPDATE SET end_ms=excluded.end_ms, data=excluded.data, title_key=excluded.title_key`, args...)
			return err
		}); err != nil {
			return w, err
		}
		w.ProgrammesWritten += end - start
		if saved != nil {
			saved(w.ProgrammesKept + w.ProgrammesWritten)
		}
	}
	// Publish replacements before removing omitted airings so an
	// interrupted PostgreSQL import retains the old coverage where possible.
	for start := 0; start < len(gone); start += batch {
		end := min(start+batch, len(gone))
		marks := make([]string, 0, end-start)
		args := []any{sourceID}
		for _, k := range gone[start:end] {
			marks = append(marks, "(?,?)")
			args = append(args, k.channel, k.start)
		}
		if err := writeBatch(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM livetv_programmes WHERE source_id=? AND (channel_id,start_ms) IN (`+strings.Join(marks, ",")+`)`, args...)
			return err
		}); err != nil {
			return w, err
		}
		w.ProgrammesDeleted += end - start
	}

	return w, nil
}

// writeSourceChannels makes the source's stored channel rows equal cs (each
// already encoded): unchanged rows stay untouched.
// stored, when not nil, is the source's stored rows as tx holds them
// (importSnapshot.sourceRows); otherwise they are read here.
func writeSourceChannels(ctx context.Context, tx *sql.Tx, d store.Dialect, batch int, sourceID string, ids []string, data [][]byte, stored map[string][]byte, saved func(int)) (importWrites, error) {
	var w importWrites
	if stored == nil {
		rows, err := tx.QueryContext(ctx, `SELECT id, data FROM livetv_channels WHERE `+store.JSONText(d, "data", "sourceId")+`=?`, sourceID)
		if err != nil {
			return w, err
		}
		stored = map[string][]byte{}
		for rows.Next() {
			var id string
			var b []byte
			if err := rows.Scan(&id, &b); err != nil {
				rows.Close()
				return w, err
			}
			stored[id] = b
		}
		if err := rows.Close(); err != nil {
			return w, err
		}
		if err := rows.Err(); err != nil {
			return w, err
		}
	}
	keep := make(map[string]bool, len(ids))
	var write []int
	for i, id := range ids {
		keep[id] = true
		if old, ok := stored[id]; !ok || !bytes.Equal(old, data[i]) {
			write = append(write, i)
		}
	}
	var gone []string
	for id := range stored {
		if !keep[id] {
			gone = append(gone, id)
		}
	}
	for start := 0; start < len(gone); start += batch {
		end := min(start+batch, len(gone))
		marks := strings.TrimSuffix(strings.Repeat("?,", end-start), ",")
		args := make([]any, 0, end-start)
		for _, id := range gone[start:end] {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_channels WHERE id IN (`+marks+`)`, args...); err != nil {
			return w, err
		}
		w.ChannelsDeleted += end - start
	}
	for start := 0; start < len(write); start += batch {
		end := min(start+batch, len(write))
		marks := make([]string, 0, end-start)
		args := make([]any, 0, (end-start)*2)
		for _, i := range write[start:end] {
			marks = append(marks, "(?,?)")
			args = append(args, ids[i], data[i])
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES `+strings.Join(marks, ",")+` ON CONFLICT(id) DO UPDATE SET data=excluded.data`, args...); err != nil {
			return w, err
		}
		w.ChannelsWritten += end - start
	}
	if saved != nil {
		saved(len(ids))
	}
	return w, nil
}

type guideChannelRow struct{ name, logo, names string }

// writeGuideChannels makes the source's guide channel rows match g: named
// guide channels, plus programme-only channel IDs (named after themselves).
// Unchanged rows stay untouched.
func writeGuideChannels(ctx context.Context, read queryer, writeBatch guideImportWriter, batch int, sourceID string, g XMLGuide) (importWrites, error) {
	var w importWrites
	want, err := planGuideChannels(g)
	if err != nil {
		return w, err
	}
	rows, err := read.QueryContext(ctx, `SELECT guide_id, name, logo, names FROM livetv_guide_channels WHERE source_id=?`, sourceID)
	if err != nil {
		return w, err
	}
	var gone []string
	same := map[string]bool{}
	for rows.Next() {
		var id string
		var r guideChannelRow
		if err := rows.Scan(&id, &r.name, &r.logo, &r.names); err != nil {
			rows.Close()
			return w, err
		}
		if cur, ok := want[id]; !ok {
			gone = append(gone, id)
		} else if cur == r {
			same[id] = true
		}
	}
	if err := rows.Close(); err != nil {
		return w, err
	}
	if err := rows.Err(); err != nil {
		return w, err
	}
	var changed []string
	for id := range want {
		if !same[id] {
			changed = append(changed, id)
		}
	}
	for ids := range slices.Chunk(changed, batch) {
		args := make([]any, 0, len(ids)*5)
		for _, id := range ids {
			r := want[id]
			args = append(args, sourceID, id, r.name, r.logo, r.names)
		}
		marks := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?),", len(ids)), ",")
		if err := writeBatch(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO livetv_guide_channels(source_id,guide_id,name,logo,names) VALUES `+marks+`
				ON CONFLICT(source_id,guide_id) DO UPDATE SET name=excluded.name, logo=excluded.logo, names=excluded.names`, args...)
			return err
		}); err != nil {
			return w, err
		}
		w.GuideChannelsWritten += len(ids)
	}
	for ids := range slices.Chunk(gone, batch) {
		args := []any{sourceID}
		for _, id := range ids {
			args = append(args, id)
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		if err := writeBatch(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM livetv_guide_channels WHERE source_id=? AND guide_id IN (`+marks+`)`, args...)
			return err
		}); err != nil {
			return w, err
		}
		w.GuideChannelsDeleted += len(ids)
	}

	return w, nil
}

func planGuideChannels(g XMLGuide) (map[string]guideChannelRow, error) {
	want := map[string]guideChannelRow{}
	for id, c := range g.Channels {
		if id == "" {
			continue
		}
		names := g.Names[id]
		if names == nil {
			names = []string{}
		}
		b, err := json.Marshal(names)
		if err != nil {
			return nil, err
		}
		name := strings.TrimSpace(c.Name)
		if name == "" {
			name = id
		}
		want[id] = guideChannelRow{name, c.Logo, string(b)}
	}
	for _, p := range g.Programmes {
		if _, ok := want[p.ChannelID]; !ok && p.ChannelID != "" {
			want[p.ChannelID] = guideChannelRow{p.ChannelID, "", "[]"}
		}
	}
	return want, nil
}

func init() {
	// A refresh's time is the schedule anchor, not policy: it lives outside
	// livetv_sources (whose writes advance the viewer-policy epoch), so an
	// unchanged refresh records it without rewriting the source.
	store.Register("livetv", 14, `CREATE TABLE livetv_source_refresh(id TEXT PRIMARY KEY, updated_ms BIGINT NOT NULL);`)
}

// writeImportedSource stores an imported source. The row (and its row lock)
// is written only when the source itself changed or a refresh error is to be
// cleared, and it reports whether it was; every import records its time in
// livetv_source_refresh. Callers hold lockSourceEdits for the source.
func (s *Service) writeImportedSource(ctx context.Context, tx *sql.Tx, src *Source) (bool, error) {
	written, err := s.writeImportedSourceConfig(ctx, tx, src)
	if err != nil {
		return false, err
	}
	return written, stampImportedSource(ctx, tx, *src)
}

func (s *Service) writeImportedSourceConfig(ctx context.Context, tx *sql.Tx, src *Source) (bool, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, src.ID).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	write := err != nil
	src.PlaybackCDNDomains = nil
	renamed := false
	src.AutoAddGuideTabs = false
	if !write {
		old, _, derr := s.decodeSource(raw)
		if derr == nil {
			if err := refreshGuideTabs(ctx, tx, old, src); err != nil {
				return false, err
			}
		}
		// The owner can edit playback grants while a provider import is in flight.
		if derr == nil && sourcePluginID(*src) == sourcePluginID(old) {
			src.PlaybackCDNDomains = old.PlaybackCDNDomains
		}
		if derr == nil && src.Priority == 0 && old.Priority > 0 {
			src.Priority = old.Priority
		}
		renamed = derr == nil && old.Name != src.Name
		write = derr != nil || old.LastError != "" || old.LastErrorAt != nil || old.RefreshFailures != 0 || !sameStoredSource(old, *src)
	}
	if write {
		b, err := s.encodeSource(*src)
		if err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO livetv_sources(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, src.ID, b); err != nil {
			return false, err
		}
		if renamed {
			if _, err = tx.ExecContext(ctx, `UPDATE livetv_channel_epoch SET generation=generation+1 WHERE id=1`); err != nil {
				return false, err
			}
		}
	}
	return write, nil
}

func stampImportedSource(ctx context.Context, tx *sql.Tx, src Source) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO livetv_source_refresh(id,updated_ms) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET updated_ms=excluded.updated_ms`, src.ID, src.UpdatedAt.UnixMilli())
	return err
}

// sameStoredSource compares what a source row holds apart from its refresh
// time. Secrets are compared opened: sealing them is randomised.
func sameStoredSource(a, b Source) bool {
	a, b = storedSource(a), storedSource(b)
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	ja, err1 := json.Marshal(a)
	jb, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(ja, jb)
}

// overlayRefreshStamps gives each source the time of its latest refresh,
// which an unchanged import records only in livetv_source_refresh.
func (s *Service) overlayRefreshStamps(ctx context.Context, srcs []Source) error {
	if len(srcs) == 0 {
		return nil
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT id, updated_ms FROM livetv_source_refresh`)
	if err != nil {
		return err
	}
	defer rows.Close()
	at := map[string]int64{}
	for rows.Next() {
		var id string
		var ms int64
		if err := rows.Scan(&id, &ms); err != nil {
			return err
		}
		at[id] = ms
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range srcs {
		if ms, ok := at[srcs[i].ID]; ok && ms > srcs[i].UpdatedAt.UnixMilli() {
			srcs[i].UpdatedAt = time.UnixMilli(ms).UTC()
		}
	}
	return nil
}

// finishImportedGuide plans against the newly committed guide without
// holding a writer. If another lineup edit wins the race, plan again from
// that revision instead of writing stale channel or owner settings.
func (s *Service) finishImportedGuide(ctx context.Context, write guideImportWriter, src Source, stored []Channel, batch int, guideChanged, stamp bool) (bool, []string, error) {
	for {
		var generation int64
		if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&generation); err != nil {
			return false, nil, err
		}
		rows, err := s.o.DB.QueryContext(ctx, `SELECT id,data FROM livetv_channels WHERE `+store.JSONText(store.DialectOf(s.o.DB), "data", "kind")+`='iptv' ORDER BY id`)
		if err != nil {
			return false, nil, err
		}
		all, err := decodeChannelRows(rows)
		if err != nil {
			return false, nil, err
		}
		sortChannels(all)
		updates, invalidated, err := s.planAutoBackups(ctx, s.o.DB, all)
		if err != nil {
			return false, nil, err
		}
		if len(updates) == 0 && !guideChanged && !stamp {
			return false, nil, nil
		}
		var current int64
		err = write(func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&current); err != nil || current != generation {
				return err
			}
			if err := writeAutoBackupUpdates(ctx, tx, batch, updates); err != nil {
				return err
			}
			if guideChanged || len(updates) > 0 {
				if err := bumpImportedGuideEpoch(ctx, tx); err != nil {
					return err
				}
			}
			if stamp {
				return stampImportedSource(ctx, tx, src)
			}
			return nil
		})
		if err != nil {
			return false, nil, err
		}
		if current == generation {
			applyAutoBackupUpdates(stored, updates)
			return len(updates) > 0, invalidated, nil
		}
	}
}

func (s *Service) publishPartialGuideImport(ctx context.Context, sourceID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	err := s.postgresGuideWriter(ctx, sourceID)(func(tx *sql.Tx) error {
		return bumpImportedGuideEpoch(ctx, tx)
	})
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		s.logger().Warn("Could not refresh the Live TV guide after an interrupted import", "source", sourceID, "error", err)
	}
}

func bumpImportedGuideEpoch(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE livetv_channel_epoch SET generation=generation+1 WHERE id=1`)
	return err
}

// beginImportLineup checks the snapshot under the channel writer lock. On
// PostgreSQL a busy writer or a stale snapshot is retried after releasing
// the connection, so decoding a fresh lineup never holds the writer.
func (s *Service) beginImportLineup(ctx context.Context, d store.Dialect, sourceID string, snapshot *importSnapshot) (*sql.Tx, *importSnapshot, error) {
	for {
		tx, err := s.o.DB.BeginTx(ctx, nil)
		if err != nil {
			return nil, nil, err
		}
		if d != store.Postgres {
			return tx, snapshot, nil
		}
		locked, err := tryImportChannelWriter(ctx, tx)
		if err != nil {
			tx.Rollback()
			return nil, nil, err
		}
		if locked {
			var generation int64
			err := tx.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&generation)
			if err == nil && generation == snapshot.gen {
				return tx, snapshot, nil
			}
			tx.Rollback()
			if err != nil {
				return nil, nil, err
			}
			snapshot, err = readImportSnapshot(ctx, s.o.DB, sourceID)
			if err != nil {
				return nil, nil, err
			}
		} else {
			tx.Rollback()
		}
		if err := yieldGuideImport(ctx); err != nil {
			return nil, nil, err
		}
	}
}

func tryImportChannelWriter(ctx context.Context, tx *sql.Tx) (bool, error) {
	var locked bool
	err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(CAST(? AS BIGINT))`, store.LockHash(channelWriterLockKey)).Scan(&locked)
	return locked, err
}
