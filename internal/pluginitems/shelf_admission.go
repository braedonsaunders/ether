package pluginitems

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

const shelfAdmissionColumns = "item_ref,level,released,added_at,rating,sort_title,year,idx,track_order,movie,visible,label_band"
const shelfAdmissionProjection = "i.item_ref,i.level,i.released,i.added_at,i.rating,i.sort_title,i.year,i.idx,i.track_order"
const shelfAdmissionItemUpdateVersion = 84

func init() {
	for _, d := range []store.Dialect{store.SQLite, store.Postgres} {
		ddl := shelfAdmissionDDL(d)
		if d == store.SQLite {
			store.Register("pluginitems", 81, ddl)
			store.Register("pluginitems", shelfAdmissionItemUpdateVersion, shelfAdmissionItemUpdateTrigger(d))
		} else {
			store.RegisterDialect("pluginitems", 81, d, ddl)
			store.RegisterDialect("pluginitems", shelfAdmissionItemUpdateVersion, d, shelfAdmissionItemUpdateTrigger(d))
		}
	}
	// The admission index is derived. A restored catalogue is served by
	// the exact SQL policy until the next policy write publishes a generation.
	viewerTables := []string{"plugin_shelf_admission_viewer", "plugin_shelf_admission_recording_viewer"}
	store.RegisterViewerPurge("pluginitems", viewerTables, purgeShelfAdmissionViewer)
	store.RegisterViewerMerge("pluginitems", viewerTables, mergeShelfAdmissionViewer)
	store.RegisterLocalTable("plugin_shelf_admission")
	store.RegisterLocalTable("plugin_shelf_admission_facet")
	store.RegisterLocalTable(shelfCollectionAdmissionTable)
	store.RegisterLocalTable("plugin_shelf_admission_policy")
	store.RegisterLocalTable("plugin_shelf_admission_viewer")
	store.RegisterLocalTable("plugin_shelf_admission_dirty")
	store.RegisterRestore("pluginitems_shelf_admission", func(ctx context.Context, tx *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		libraries, err := shelfLibraryIDs(ctx, tx, "SELECT DISTINCT library_id FROM plugin_shelf_admission_policy ORDER BY library_id")
		if err != nil {
			return nil, err
		}
		if err := lockShelfLibraries(ctx, tx, store.RestoreDialect(ctx), libraries); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM plugin_shelf_admission_viewer; DELETE FROM plugin_shelf_admission_recording_viewer;"); err != nil {
			return nil, err
		}
		if err := pruneShelfAdmissionRows(ctx, tx, 0); err != nil {
			return nil, err
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM plugin_shelf_admission_dirty")
			return err
		}, nil
	}, "plugin_shelf_admission", "plugin_shelf_admission_facet", shelfCollectionAdmissionTable, "plugin_shelf_admission_policy", "plugin_shelf_admission_recording_viewer", "plugin_shelf_admission_viewer", "plugin_shelf_admission_dirty", shelfFacetCountTable)
}

func shelfAdmissionDDL(d store.Dialect) string {
	ref, value, writer := "TEXT", "value", "0"
	if d == store.Postgres {
		ref, value, writer = `TEXT COLLATE "C"`, "(md5(value))", "txid_current()"
	}
	ddl := shelfRecordingAdmissionDDL + `
CREATE TABLE plugin_shelf_admission_policy (
	library_id BIGINT NOT NULL, policy_hash TEXT NOT NULL, predicate TEXT NOT NULL, arguments TEXT NOT NULL,
	movie_sql TEXT NOT NULL, cutoff_ts BIGINT NOT NULL, now_ts BIGINT NOT NULL, window_seconds BIGINT NOT NULL,
	allow_upcoming INTEGER NOT NULL, next_transition_at BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY(library_id,policy_hash)
);
CREATE INDEX plugin_shelf_admission_boundary ON plugin_shelf_admission_policy(next_transition_at) WHERE next_transition_at>0;
CREATE TABLE plugin_shelf_admission_viewer (
	viewer_id BIGINT NOT NULL, library_id BIGINT NOT NULL, view_id BIGINT NOT NULL, policy_hash TEXT NOT NULL,
	PRIMARY KEY(viewer_id,view_id)
);
CREATE INDEX plugin_shelf_admission_viewers ON plugin_shelf_admission_viewer(library_id,policy_hash);
CREATE TABLE plugin_shelf_admission_dirty (
	library_id BIGINT NOT NULL, item_ref ` + ref + ` NOT NULL, writer BIGINT NOT NULL DEFAULT (` + writer + `),
	PRIMARY KEY(library_id,item_ref,writer)
);
CREATE TABLE plugin_shelf_admission (
	library_id BIGINT NOT NULL, policy_hash TEXT NOT NULL, item_ref ` + ref + ` NOT NULL, level ` + ref + ` NOT NULL,
	released BIGINT NOT NULL, added_at BIGINT NOT NULL, rating DOUBLE PRECISION NOT NULL,
	sort_title ` + ref + ` NOT NULL, year BIGINT NOT NULL, idx BIGINT NOT NULL, track_order ` + ref + ` NOT NULL, movie INTEGER NOT NULL, visible INTEGER NOT NULL, label_band INTEGER NOT NULL,
	PRIMARY KEY(library_id,policy_hash,item_ref)
);
CREATE TABLE plugin_shelf_admission_facet (
	library_id BIGINT NOT NULL, policy_hash TEXT NOT NULL, collection_id BIGINT NOT NULL,
	item_ref ` + ref + ` NOT NULL, source_ref ` + ref + ` NOT NULL,
	level ` + ref + ` NOT NULL, field TEXT NOT NULL, kind TEXT NOT NULL, value TEXT NOT NULL,
	released BIGINT NOT NULL, added_at BIGINT NOT NULL, rating DOUBLE PRECISION NOT NULL,
	sort_title ` + ref + ` NOT NULL, year BIGINT NOT NULL, idx BIGINT NOT NULL, track_order ` + ref + ` NOT NULL,
	movie INTEGER NOT NULL, visible INTEGER NOT NULL, label_band INTEGER NOT NULL, order_num BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX plugin_shelf_admission_field_order ON plugin_shelf_admission_facet(library_id,policy_hash,collection_id,level,field,kind,` + value + `,visible,label_band,order_num,item_ref);
CREATE INDEX plugin_shelf_admission_date ON plugin_shelf_admission(library_id,policy_hash,movie,released,item_ref);
CREATE INDEX plugin_shelf_admission_item ON plugin_shelf_admission(library_id,item_ref);
CREATE INDEX plugin_shelf_admission_facet_item ON plugin_shelf_admission_facet(library_id,source_ref,policy_hash);
CREATE INDEX plugin_shelf_admission_facet_boundary ON plugin_shelf_admission_facet(library_id,policy_hash,movie,released);
CREATE INDEX plugin_shelf_admission_facet_date ON plugin_shelf_admission_facet(library_id,policy_hash,collection_id,level,field,kind,` + value + `,movie,released,item_ref);

`
	for _, field := range shelfRatingSorts {
		for _, dir := range []string{"ASC", "DESC"} {
			tie := "ASC"
			if field == "track_order" {
				tie = dir
			}
			ddl += "CREATE INDEX " + shelfAdmissionIndex(field, dir) + " ON plugin_shelf_admission(library_id,policy_hash,level,visible,label_band," +
				field + " " + dir + ",item_ref " + tie + ");\n"
			prefix := " ON plugin_shelf_admission_facet(library_id,policy_hash,collection_id,level,field,kind," + value + ",visible,label_band,"
			ddl += "CREATE INDEX " + shelfAdmissionFacetIndex(field, dir) + prefix + field + " " + dir + ",item_ref " + tie + ");\n"
			if dir == "DESC" && field != "released" && tie != dir {
				ddl += "CREATE INDEX " + shelfAdmissionFacetIndex(field, dir) + "_collection" + prefix + field +
					" DESC,item_ref DESC) WHERE collection_id>0;\n"
			}
		}
	}
	old := "INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref) VALUES(OLD.library_id,OLD.item_ref) ON CONFLICT DO NOTHING;"
	new := "INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref) VALUES(NEW.library_id,NEW.item_ref) ON CONFLICT DO NOTHING;"
	fieldMark := func(row string) string {
		return "INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref) SELECT library_id,item_ref FROM plugin_items WHERE item_ref=" + row + ".item_ref ON CONFLICT DO NOTHING;"
	}
	return ddl + shelfCollectionAdmissionDDL(ref) +
		collectionDerivedTrigger(d, "plugin_items", "INSERT", "shelf_admission_add", "", new) +
		collectionDerivedTrigger(d, "plugin_items", "DELETE", "shelf_admission_remove", "", old) +
		collectionDerivedTrigger(d, "plugin_item_fields", "INSERT", "shelf_admission_add", "", fieldMark("NEW")) +
		collectionDerivedTrigger(d, "plugin_item_fields", "DELETE", "shelf_admission_remove", "", fieldMark("OLD")) +
		collectionDerivedTrigger(d, "plugin_item_fields", "UPDATE OF item_ref,field,v_text,v_int,v_real", "shelf_admission_change", triggerColumnsChanged(d == store.Postgres, "item_ref,field,v_text,v_int,v_real"), fieldMark("OLD")+fieldMark("NEW"))
}

func shelfAdmissionItemUpdateTrigger(d store.Dialect) string {
	const relevant = "library_id,level,fields,year,released,rating,sort_title,added_at,idx,track_order,rating_level,browse_display_level,browse_rating_kind,seq,item_ref"
	const marks = `INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref)
		VALUES (OLD.library_id,OLD.item_ref),(NEW.library_id,NEW.item_ref) ON CONFLICT DO NOTHING;`
	return collectionDerivedTrigger(d, "plugin_items", "UPDATE OF "+relevant, "shelf_admission_change", triggerColumnsChanged(d == store.Postgres, relevant), marks)
}

func shelfAdmissionFacetIndex(field, dir string) string {
	return "plugin_shelf_admission_facet_" + field + "_" + strings.ToLower(dir)
}

func shelfAdmissionIndex(field, dir string) string {
	return "plugin_shelf_admission_" + field + "_" + strings.ToLower(dir)
}

type shelfAdmissionProgram struct {
	hash, where, encoded string
	args                 []any
	scopes               []shelfDeclaredScope
	sorts                []shelfCustomSort
	labels               shelfLabelProgram
	collectionID         int64
	watermark            shelfWatermark
}

// Do not freeze moving release dates or recording-copy exclusions into the
// policy. Date ranges seek the admission index and hidden keys remain live.
func shelfAdmissionPredicate(d store.Dialect, rank TitleRankPolicy) shelfAdmissionProgram {
	originalRank := rank
	viewer := &rank.Viewer
	viewer.Rules = viewer.Rules.PluginShelfStatic()
	labels := shelfLabelPolicy(rank)
	viewer.Movie.IncludeCollectionNames = nil
	viewer.Show.IncludeCollectionNames = nil
	viewer.HiddenKeys = nil
	viewer.RecordingViewer = 0
	viewer.DigitalOnly, viewer.AllowUpcoming = false, false
	viewer.ReleaseCutoff, viewer.Now = 0, 0
	rank.ProbeGenreByItem = true
	where, args := rank.predicate(d, pluginRatingKeySQL("i.seq"),
		positiveRankField(d == store.Postgres, []string{"popularity", "fans", "listeners"}, false),
		positiveRankField(d == store.Postgres, rank.DurationFields(), true))
	library, bind := compiledKindPolicySQL(rank.Decl, rank.LibraryPolicy.PluginShelfStatic(), d, false, 0)
	if library != "1=1" {
		where = "(" + where + ") AND (" + library + ")"
		args = append(args, bind...)
	}
	if rank.CollectionID > 0 {
		scope, bind := compiledKindPolicySQL(rank.Decl, rank.ScopePolicy.PluginShelfStatic(), d, false, 0)
		where = "(" + where + ") AND (" + scope + ")"
		args = append(args, bind...)
	}
	w := shelfReleaseWatermark(originalRank)
	if w.movieSQL != "" {
		where = "(" + where + ") AND (i.released>0 OR NOT (" + w.movieSQL + "))"
	}
	return digestShelfAdmission(shelfAdmissionProgram{where: where, args: args, scopes: declaredShelfScopes(rank.Decl, d == store.Postgres), labels: labels, sorts: declaredShelfSorts(rank.Decl), collectionID: rank.CollectionID, watermark: w})
}

type shelfAdmissionArguments struct {
	Policy       []any
	Scopes       []shelfDeclaredScope
	Sorts        []shelfCustomSort
	Labels       shelfLabelProgram
	CollectionID int64
}

func digestShelfAdmission(p shelfAdmissionProgram) shelfAdmissionProgram {
	raw, _ := json.Marshal(shelfAdmissionArguments{p.args, p.scopes, p.sorts, p.labels, p.collectionID})
	p.encoded = string(raw)
	w := p.watermark
	sum := sha256.Sum256(append([]byte(fmt.Sprintf("%s\x00%s/%d/%t\x00", p.where, w.movieSQL, w.window, w.upcoming)), raw...))
	p.hash = hex.EncodeToString(sum[:])
	return p
}

// PublishShelfAdmission builds an existing viewer's static policy generation
// using the same SQL predicate as Browse. Its ref and membership become
// visible together in one commit, on every node sharing the database.
func (s *Service) PublishShelfAdmission(ctx context.Context, viewer int64, lib, view core.LibraryID, rank TitleRankPolicy) error {
	if viewer <= 0 {
		return nil
	}
	program := shelfAdmissionPredicate(store.DialectOf(s.db), rank)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	d := store.DialectOf(s.db)
	if err := store.LockPluginShelfViewers(ctx, tx, d, viewer); err != nil {
		return err
	}
	var viewerExists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM auth_users WHERE id=?)", viewer).Scan(&viewerExists); err != nil || !viewerExists {
		return err
	}
	libraries, err := shelfLibraryIDs(ctx, tx, `SELECT library_id FROM plugin_shelf_admission_viewer WHERE viewer_id=? AND view_id=?`, viewer, view)
	if err != nil {
		return err
	}
	if err := maintainShelfAdmissions(ctx, tx, d, append(libraries, lib)...); err != nil {
		return err
	}
	var installed bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM plugin_kinds WHERE library_id=?)", lib).Scan(&installed); err != nil || !installed {
		return err
	}
	if err := ensureShelfAdmissionProgram(ctx, tx, d, lib, program); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_admission_viewer VALUES(?,?,?,?)
		ON CONFLICT(viewer_id,view_id) DO UPDATE SET policy_hash=excluded.policy_hash,library_id=excluded.library_id`, viewer, lib, view, program.hash); err != nil {
		return err
	}
	if err := publishShelfRecordingAdmission(ctx, tx, d, viewer, lib); err != nil {
		return err
	}
	for _, old := range libraries {
		if old != lib {
			if _, err := tx.ExecContext(ctx, "DELETE FROM plugin_shelf_admission_recording_viewer WHERE viewer_id=? AND view_id=? AND library_id=?", viewer, view, old); err != nil {
				return err
			}
			if err := pruneShelfAdmissionRows(ctx, tx, old); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.wakeShelfAdmissionClock()
	return nil
}

func ensureShelfAdmissionProgram(ctx context.Context, tx *sql.Tx, d store.Dialect, lib core.LibraryID, program shelfAdmissionProgram) error {
	var found bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM plugin_shelf_admission_policy WHERE library_id=? AND policy_hash=?)",
		lib, program.hash).Scan(&found); err != nil || found {
		return err
	}
	w := program.watermark
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_admission_policy
		(library_id,policy_hash,predicate,arguments,movie_sql,cutoff_ts,now_ts,window_seconds,allow_upcoming) VALUES(?,?,?,?,?,?,?,?,?)`,
		lib, program.hash, program.where, program.encoded, w.movieSQL, w.cutoff, w.now, w.window, store.BoolInt(w.upcoming)); err != nil {
		return err
	}
	if err := writeShelfAdmission(ctx, tx, d, lib, program, false); err != nil {
		return err
	}
	return nextShelfAdmissionTransition(ctx, tx, lib, program.hash, w)
}

func (s *Service) RemoveShelfAdmissionViewer(ctx context.Context, viewer int64) error {
	return s.removeShelfAdmissions(ctx, viewer, 0)
}

func (s *Service) removeShelfAdmissions(ctx context.Context, viewer int64, lib core.LibraryID) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	d := store.DialectOf(s.db)
	if err := store.LockPluginShelfViewers(ctx, tx, d, viewer); err != nil {
		return err
	}
	libraries := []core.LibraryID{lib}
	if lib == 0 {
		libraries, err = viewerShelfLibraryIDs(ctx, tx, viewer)
		if err != nil {
			return err
		}
	}
	if err := removeViewerShelfLibraries(ctx, tx, d, viewer, libraries); err != nil {
		return err
	}
	return tx.Commit()
}

// A durable account purge removes both viewer references and prunes
// unreferenced policies in the account deletion transaction.
func purgeShelfAdmissionViewer(ctx context.Context, tx *sql.Tx, viewerID int64) error {
	libraries, err := viewerShelfLibraryIDs(ctx, tx, viewerID)
	if err != nil {
		return err
	}
	d, err := store.ViewerTransactionDialect(ctx, tx)
	if err != nil {
		return err
	}
	if err := maintainShelfAdmissions(ctx, tx, d, libraries...); err != nil {
		return err
	}
	return removeViewerShelfLibraries(ctx, tx, d, viewerID, libraries)
}

func mergeShelfAdmissionViewer(ctx context.Context, tx *sql.Tx, from, into int64) error {
	fromLibraries, err := viewerShelfLibraryIDs(ctx, tx, from)
	if err != nil {
		return err
	}
	libraries, err := shelfLibraryIDs(ctx, tx, `SELECT DISTINCT library_id FROM state_recording_hidden
		WHERE user_id IN (?,?) ORDER BY library_id`, from, into)
	if err != nil {
		return err
	}
	d, err := store.ViewerTransactionDialect(ctx, tx)
	if err != nil {
		return err
	}
	if err := lockShelfLibraries(ctx, tx, d, append(libraries, fromLibraries...)); err != nil {
		return err
	}
	return removeViewerShelfLibraries(ctx, tx, d, from, fromLibraries)
}

func viewerShelfLibraryIDs(ctx context.Context, tx *sql.Tx, viewer int64) ([]core.LibraryID, error) {
	return shelfLibraryIDs(ctx, tx, `SELECT library_id FROM plugin_shelf_admission_viewer WHERE viewer_id=?
		UNION SELECT library_id FROM plugin_shelf_admission_recording_viewer WHERE viewer_id=? ORDER BY library_id`, viewer, viewer)
}

func removeViewerShelfLibraries(ctx context.Context, tx *sql.Tx, d store.Dialect, viewer int64, libraries []core.LibraryID) error {
	if err := lockShelfLibraries(ctx, tx, d, libraries); err != nil {
		return err
	}
	for _, library := range libraries {
		for _, table := range []string{"plugin_shelf_admission_viewer", "plugin_shelf_admission_recording_viewer"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE viewer_id=? AND library_id=?", viewer, library); err != nil {
				return err
			}
		}
		if err := pruneShelfAdmissionRows(ctx, tx, library); err != nil {
			return err
		}
	}
	return nil
}

func shelfLibraryIDs(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]core.LibraryID, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var libraries []core.LibraryID
	for rows.Next() {
		var library core.LibraryID
		if err := rows.Scan(&library); err != nil {
			return nil, err
		}
		libraries = append(libraries, library)
	}
	return libraries, rows.Err()
}

func lockShelfLibraries(ctx context.Context, tx *sql.Tx, d store.Dialect, libraries []core.LibraryID) error {
	slices.Sort(libraries)
	for _, library := range slices.Compact(libraries) {
		if err := lockShelfLibrary(ctx, tx, d, library); err != nil {
			return err
		}
	}
	return nil
}

// Writers touching more than one library take these locks in library ID
// order. Independent plugin libraries never serialize on a shared row.
func lockShelfLibrary(ctx context.Context, tx *sql.Tx, d store.Dialect, library core.LibraryID) error {
	return store.LockKey(ctx, d, tx, fmt.Sprintf("plugin-shelf-admission:%d", library))
}

func pruneShelfAdmissionRows(ctx context.Context, tx *sql.Tx, library core.LibraryID) error {
	query := `DELETE FROM plugin_shelf_admission_policy AS p
		WHERE NOT EXISTS(SELECT 1 FROM plugin_shelf_admission_viewer v WHERE v.library_id=p.library_id AND v.policy_hash=p.policy_hash)
		AND NOT EXISTS(SELECT 1 FROM plugin_shelf_admission_recording_viewer v WHERE v.library_id=p.library_id AND v.policy_hash=p.policy_hash)`
	var args []any
	if library > 0 {
		query += " AND p.library_id=?"
		args = append(args, library)
	}
	rows, err := tx.QueryContext(ctx, query+" RETURNING library_id,policy_hash", args...)
	if err != nil {
		return err
	}
	type stalePolicy struct {
		library core.LibraryID
		hash    string
	}
	var stale []stalePolicy
	for rows.Next() {
		var p stalePolicy
		if err := rows.Scan(&p.library, &p.hash); err != nil {
			rows.Close()
			return err
		}
		stale = append(stale, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, policy := range stale {
		for _, table := range []string{"plugin_shelf_admission", "plugin_shelf_admission_facet", shelfCollectionAdmissionTable, shelfFacetCountTable} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE library_id=? AND policy_hash=?", policy.library, policy.hash); err != nil {
				return err
			}
		}
	}
	return nil
}

const shelfAdmissionFacetInsert = `INSERT INTO plugin_shelf_admission_facet
	(library_id,policy_hash,collection_id,item_ref,source_ref,level,field,kind,value,released,added_at,rating,sort_title,year,idx,track_order,movie,visible,label_band)
	SELECT DISTINCT a.library_id,a.policy_hash,a.collection_id,a.item_ref,a.source_ref,a.level,f.field,k.kind,
	CASE k.kind WHEN 'text' THEN f.v_text WHEN 'real' THEN CAST(f.v_real AS TEXT) ELSE CAST(f.v_int AS TEXT) END,
	a.released,a.added_at,a.rating,a.sort_title,a.year,a.idx,a.track_order,a.movie,a.visible,a.label_band
	FROM %s a JOIN plugin_item_fields f ON f.item_ref=a.source_ref
	CROSS JOIN (SELECT 'text' AS kind UNION ALL SELECT 'int' UNION ALL SELECT 'real') k
	WHERE ((k.kind='text' AND f.v_text<>'')
		OR (k.kind='int' AND (f.v_int<>0 OR f.v_text='')) OR (k.kind='real' AND f.v_text=''))
	AND `

func writeShelfAdmission(ctx context.Context, tx *sql.Tx, d store.Dialect, lib core.LibraryID, p shelfAdmissionProgram, dirty bool) error {
	if p.collectionID > 0 {
		if err := writeShelfCollectionAdmission(ctx, tx, d, lib, p, dirty); err != nil {
			return err
		}
		return writeShelfFacetProjections(ctx, tx, d, lib, p, dirty)
	}
	w := p.watermark
	projection := shelfAdmissionProjection + ",0,1"
	args := []any{p.hash}
	if w.movieSQL != "" {
		projection = shelfAdmissionProjection + ",CASE WHEN " + w.movieSQL + " THEN 1 ELSE 0 END," +
			"CASE WHEN NOT (" + w.movieSQL + ") OR i.released<? OR (CAST(? AS INTEGER)=1 AND i.released>?) THEN 1 ELSE 0 END"
		args = append(args, w.cutoff, store.BoolInt(w.upcoming), w.now)
	}
	labelSQL, labelArgs := p.labels.projection(d, pluginRatingKeySQL("i.seq"))
	projection += "," + labelSQL
	args = append(args, labelArgs...)
	query := "INSERT INTO plugin_shelf_admission(library_id,policy_hash," + shelfAdmissionColumns + ") " +
		"SELECT i.library_id,CAST(? AS TEXT)," + projection + " FROM plugin_items i WHERE i.library_id=? AND (" + p.where + ")"
	if dirty {
		query += " AND i.item_ref IN (SELECT d.item_ref FROM plugin_shelf_admission_dirty d WHERE d.library_id=?)"
	}
	args = append(append(args, lib), p.args...)
	if dirty {
		args = append(args, lib)
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	return writeShelfFacetProjections(ctx, tx, d, lib, p, dirty)
}

func shelfFacetSource(p shelfAdmissionProgram) string {
	if p.collectionID > 0 {
		return shelfCollectionAdmissionTable
	}
	return "(SELECT a.*, 0 AS collection_id,a.item_ref AS source_ref FROM plugin_shelf_admission a)"
}

func writeShelfFacetProjections(ctx context.Context, tx *sql.Tx, d store.Dialect, lib core.LibraryID, p shelfAdmissionProgram, dirty bool) error {
	facets := fmt.Sprintf(shelfAdmissionFacetInsert, shelfFacetSource(p)) + "a.library_id=? AND a.policy_hash=?"
	facetArgs := []any{lib, p.hash}
	if dirty {
		facets += " AND a.source_ref IN (SELECT d.item_ref FROM plugin_shelf_admission_dirty d WHERE d.library_id=?)"
		facetArgs = append(facetArgs, lib)
	}
	if _, err := tx.ExecContext(ctx, facets, facetArgs...); err != nil {
		return err
	}
	if err := writeShelfNumberBuckets(ctx, tx, lib, p, dirty); err != nil {
		return err
	}
	if err := writeDeclaredShelfScopes(ctx, tx, lib, p, dirty); err != nil {
		return err
	}
	if err := writeShelfCustomSorts(ctx, tx, lib, p, dirty); err != nil {
		return err
	}
	return addShelfFacetCounts(ctx, tx, d, lib, p, dirty)
}

func decodeShelfAdmissionArgs(p *shelfAdmissionProgram) error {
	dec := json.NewDecoder(bytes.NewBufferString(p.encoded))
	dec.UseNumber()
	var arguments shelfAdmissionArguments
	if err := dec.Decode(&arguments); err != nil {
		return err
	}
	p.args, p.scopes, p.sorts, p.labels, p.collectionID = arguments.Policy, arguments.Scopes, arguments.Sorts, arguments.Labels, arguments.CollectionID
	if err := shelfAdmissionSQLNumbers(p.args); err != nil {
		return err
	}
	for _, scope := range p.scopes {
		if err := shelfAdmissionSQLNumbers(scope.Args); err != nil {
			return err
		}
	}
	return nil
}

func shelfAdmissionSQLNumbers(args []any) error {
	for i, arg := range args {
		if n, ok := arg.(json.Number); ok {
			if v, err := n.Int64(); err == nil {
				args[i] = v
			} else {
				v, err := n.Float64()
				if err != nil {
					return err
				}
				args[i] = v
			}
		}
	}
	return nil
}

// PostgreSQL dirty keys include the writing transaction's ID. A publication
// cannot consume an uncommitted writer's mark, and two transactions that
// touch the same item can reach the library lock without waiting on a mark
// held by the other writer. SQLite serializes writers itself.
func maintainShelfAdmissions(ctx context.Context, tx *sql.Tx, d store.Dialect, lockLibraries ...core.LibraryID) error {
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT library_id FROM plugin_shelf_admission_dirty ORDER BY library_id")
	if err != nil {
		return err
	}
	dirtyLibraries := make([]int64, 0, 1)
	for rows.Next() {
		var id core.LibraryID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		dirtyLibraries = append(dirtyLibraries, int64(id))
		lockLibraries = append(lockLibraries, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if err := lockShelfLibraries(ctx, tx, d, lockLibraries); err != nil {
		return err
	}
	if len(dirtyLibraries) == 0 {
		return nil
	}
	set, bind := numberSet(d == store.Postgres, dirtyLibraries)
	type program struct {
		lib core.LibraryID
		shelfAdmissionProgram
	}
	rows, err = tx.QueryContext(ctx, `SELECT library_id,policy_hash,predicate,arguments,movie_sql,cutoff_ts,now_ts,window_seconds,allow_upcoming FROM plugin_shelf_admission_policy
		WHERE library_id IN (`+set+`)`, bind)
	if err != nil {
		return err
	}
	var programs []program
	for rows.Next() {
		var p program
		if err := rows.Scan(&p.lib, &p.hash, &p.where, &p.encoded, &p.watermark.movieSQL, &p.watermark.cutoff, &p.watermark.now, &p.watermark.window, &p.watermark.upcoming); err != nil {
			rows.Close()
			return err
		}
		if err := decodeShelfAdmissionArgs(&p.shelfAdmissionProgram); err != nil {
			rows.Close()
			return err
		}
		programs = append(programs, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if err := subtractShelfFacetCounts(ctx, tx, d, set, bind); err != nil {
		return err
	}
	for _, table := range []string{"plugin_shelf_admission", "plugin_shelf_admission_facet", shelfCollectionAdmissionTable} {
		ref := "item_ref"
		if table == shelfCollectionAdmissionTable || table == "plugin_shelf_admission_facet" {
			ref = "source_ref"
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+`
			WHERE (library_id,`+ref+`) IN (SELECT library_id,item_ref FROM plugin_shelf_admission_dirty WHERE library_id IN (`+set+`))`, bind); err != nil {
			return err
		}
	}
	for _, p := range programs {
		if err := writeShelfAdmission(ctx, tx, d, p.lib, p.shelfAdmissionProgram, true); err != nil {
			return fmt.Errorf("maintain shelf admission: %w", err)
		}
		if err := nextShelfAdmissionTransition(ctx, tx, p.lib, p.hash, p.watermark); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM plugin_shelf_admission_dirty WHERE library_id IN ("+set+")", bind)
	return err
}

type shelfAdmissionMemoKey struct{}

type shelfAdmissionRead struct {
	hash         string
	scope        string
	bands        []int
	levels       []string
	cutoff       int64
	now          int64
	current      shelfWatermark
	viewerRefs   string
	viewerArgs   []any
	viewerLevels []string
}

func (s *Service) shelfAdmissionForBrowse(ctx context.Context, q BrowseQuery, rank TitleRankPolicy) (shelfAdmissionRead, error) {
	if q.ParentRef != "" || q.MemberRefs != nil {
		return shelfAdmissionRead{}, nil
	}
	p := shelfAdmissionPredicate(store.DialectOf(s.db), rank)
	memo, _ := ctx.Value(shelfAdmissionMemoKey{}).(map[string]shelfAdmissionRead)
	if rank.Viewer.RecordingViewer > 0 {
		var hidden bool
		if err := s.catalogueReader(ctx).QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM state_recording_hidden WHERE user_id=? AND library_id=?)`, rank.Viewer.RecordingViewer, q.LibraryID).Scan(&hidden); err != nil {
			return shelfAdmissionRead{}, err
		}
		if hidden {
			p = withShelfRecordingAdmission(p, rank.Viewer.RecordingViewer)
		}
	}
	key := fmt.Sprintf("%d/%s", q.LibraryID, p.hash)
	read, checked := memo[key]
	if !checked {
		err := s.catalogueReader(ctx).QueryRowContext(ctx, `SELECT policy_hash,cutoff_ts,now_ts FROM plugin_shelf_admission_policy
			WHERE library_id=? AND policy_hash=?
			AND NOT EXISTS(SELECT 1 FROM plugin_shelf_admission_dirty WHERE library_id=?)`,
			q.LibraryID, p.hash, q.LibraryID).Scan(&read.hash, &read.cutoff, &read.now)
		if err != nil && err != sql.ErrNoRows {
			return shelfAdmissionRead{}, err
		}
		if read.hash != "" {
			read.bands, err = s.shelfLabelBands(ctx, p.labels)
			if err != nil {
				return shelfAdmissionRead{}, err
			}
		}
		if memo != nil {
			memo[key] = read
		}
	}
	read.current = p.watermark
	if len(p.scopes) != 0 {
		scope := declaredShelfScope(q, rank.Decl, store.DialectOf(s.db) == store.Postgres)
		if scope.Key != "" && slices.ContainsFunc(p.scopes, func(s shelfDeclaredScope) bool { return s.Key == scope.Key }) {
			read.scope = scope.Key
		}
	}
	switch {
	case q.Level != "":
		read.levels = []string{q.Level}
	case len(q.Levels) > 0:
		read.levels = q.Levels
	default:
		for _, levels := range rank.LevelTypes {
			read.levels = append(read.levels, levels...)
		}
		slices.Sort(read.levels)
	}
	if read.hash == "" {
		return read, nil
	}
	for _, policy := range []*libraryfilter.Filter{q.TabPolicy, q.Policy, q.ScopePolicy} {
		read.viewerRefs, read.viewerArgs = policy.PluginShelfViewerRefs(rank.ViewerID)
		if read.viewerRefs != "" {
			read.viewerLevels = read.levels
			return read, nil
		}
	}
	if q.CollectionID == 0 && !rank.Viewer.AllowOwnerIncludes {
		read.viewerRefs, read.viewerArgs = rank.Viewer.Rules.PluginShelfViewerRefs(rank.ViewerID)
		if read.viewerRefs != "" {
			read.viewerLevels = append(slices.Clone(rank.LevelTypes[core.TypeMovie]), rank.LevelTypes[core.TypeShow]...)
		}
	}
	return read, nil
}

func (p browseQueryPlan) shelfAdmissionPage(pg bool, cols, where string, args []any, order string, limit int) (string, []any) {
	field := strings.TrimPrefix(strings.Fields(order)[0], "i.")
	dir := "ASC"
	if strings.Contains(order, " DESC,") {
		dir = "DESC"
	}
	lookup := " CROSS JOIN plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1 ON i.item_ref=a.item_ref"
	if pg {
		lookup = " CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=a.item_ref LIMIT 1) i"
	}
	outerColumns := prefixedItemCols("i.")
	if field == "order_num" {
		outerColumns += ",i.order_num"
	}
	if p.collectionID > 0 {
		lookup = " JOIN plugin_collection_items r ON r.collection_id=a.collection_id AND r.item_ref=a.item_ref AND r.live=1"
		lookup = collectionEntryJoin(pg, lookup)
		fields := strings.Split(cols, ",")
		for i, field := range fields {
			field = strings.TrimSpace(field)
			fields[i] = collectionProjectedCols(field) + " AS " + strings.TrimPrefix(field, "i.")
		}
		cols = strings.Join(fields, ",") + ",a.item_ref AS shelf_token"
	}
	// A range-led arm reads only the driver's postings, so it needs no
	// per-row probe of the same range.
	rangeWhere, rangeArgs := where, args
	if p.driver != nil && p.driver.existsSQL != "" {
		where += p.driver.existsSQL
		args = append(append([]any(nil), args...), p.driver.existsArgs...)
	}
	cols = strings.ReplaceAll(cols, "i.order_num", "a.order_num")
	releaseColumn := strings.NewReplacer("i.released", "a.released", "r.released", "a.released")
	where, rangeWhere = releaseColumn.Replace(where), releaseColumn.Replace(rangeWhere)
	if p.collectionID > 0 && field != "released" && dir == "DESC" {
		order = strings.Replace(order, "i.item_ref ASC", "i.item_ref DESC", 1)
	}
	orderBy := strings.ReplaceAll(order, "i.", "a.")
	var arms []string
	var params []any
	read := p.shelfAdmission
	seeks := p.shelfFacet
	if read.scope != "" {
		seeks = []shelfFacetSeek{{kind: "declared", value: read.scope}}
	}
	if len(seeks) == 0 {
		seeks = []shelfFacetSeek{{}}
	}
	for _, level := range read.levels {
		viewerLed := read.viewerRefs != "" && slices.Contains(read.viewerLevels, level)
		rangeLed := !viewerLed && p.shelfRangeLed && p.driver != nil && p.driver.cteSQL != "" &&
			read.scope == "" && len(p.shelfFacet) == 0
		armWhere, armArgs := where, args
		if rangeLed {
			armWhere, armArgs = rangeWhere, rangeArgs
		}
		for _, seek := range seeks {
			facet := seek.kind != ""
			appendArm := func(index, extra string, bounds ...any) {
				table := "plugin_shelf_admission"
				var prefix string
				var prefixArgs []any
				if p.collectionID > 0 {
					table = shelfCollectionAdmissionTable
					prefix = "a.collection_id=? AND "
					prefixArgs = append(prefixArgs, p.collectionID)
				}
				if facet {
					table = "plugin_shelf_admission_facet"
					if p.collectionID == 0 {
						prefix += "a.collection_id=0 AND "
					} else {
						prefix += "a.collection_id>0 AND "
					}
					value := "?"
					if seek.cast != "" {
						value = "CAST(CAST(CAST(? AS TEXT) AS " + seek.cast + ") AS TEXT)"
					}
					prefix += "a.field=? AND a.kind=? AND a.value=" + value + " AND "
					prefixArgs = append(prefixArgs, seek.field, seek.kind, seek.value)
					if pg {
						prefix += "md5(a.value)=md5(CAST(" + value + " AS TEXT)) AND "
						prefixArgs = append(prefixArgs, seek.value)
					}
				}
				source := table + " a"
				var sourceArgs []any
				switch {
				case viewerLed || rangeLed:
					// Positive viewer rules on movies and shows can only match a
					// viewer activity key. Other levels use the ordinary seek.
					// Keeping the candidate set on the outside bounds this arm by
					// that viewer's activity even on mixed-level libraries.
					// A narrow numeric range leads the same way from its postings
					// (shelfRangePostingCeiling), which the driver lists distinct.
					viewerSource := "(SELECT DISTINCT item_ref FROM (" + read.viewerRefs + ") refs) v"
					candidateArgs := read.viewerArgs
					if rangeLed {
						viewerSource = "(" + p.driver.cteSQL + ") v"
						candidateArgs = p.driver.cteArgs
					}
					ref := "item_ref"
					lookupIndex := "sqlite_autoindex_plugin_shelf_admission_1"
					if facet {
						ref, lookupIndex = "source_ref", "plugin_shelf_admission_facet_item"
					} else if p.collectionID > 0 {
						ref, lookupIndex = "source_ref", "plugin_shelf_admission_collection_source"
					}
					if pg {
						source = viewerSource + " CROSS JOIN LATERAL (SELECT * FROM " + table +
							" WHERE library_id=? AND policy_hash=? AND " + ref + "=v.item_ref OFFSET 0) a"
						sourceArgs = append(sourceArgs, candidateArgs...)
						sourceArgs = append(sourceArgs, p.libraryID, read.hash)
					} else {
						source = viewerSource + " CROSS JOIN " + source + " INDEXED BY " + lookupIndex +
							" ON a." + ref + "=v.item_ref"
						sourceArgs = candidateArgs
					}
				case !pg:
					source += " INDEXED BY " + index
				}
				query := "SELECT " + cols + " FROM " + source + lookup +
					" WHERE a.library_id=? AND a.policy_hash=? AND a.level=? AND " + prefix + extra +
					" AND (" + armWhere + ") ORDER BY " + orderBy + " LIMIT ?"
				arms = append(arms, "SELECT * FROM ("+query+") band")
				params = append(params, sourceArgs...)
				params = append(params, p.libraryID, read.hash, level)
				params = append(params, prefixArgs...)
				params = append(params, bounds...)
				params = append(params, armArgs...)
				params = append(params, limit)
			}
			orderIndex, dateIndex := shelfAdmissionIndex(field, dir), "plugin_shelf_admission_date"
			if p.collectionID > 0 {
				orderIndex, dateIndex = shelfCollectionAdmissionIndex(field, dir), "plugin_shelf_admission_collection_scope_date"
			}
			if facet {
				orderIndex, dateIndex = shelfFacetIndexForOrder(field, dir), "plugin_shelf_admission_facet_date"
				if p.collectionID > 0 && dir == "DESC" && field != "released" && field != "track_order" && field != "order_num" {
					orderIndex += "_collection"
				}
			}
			for _, band := range read.bands {
				appendArm(orderIndex, "a.visible=1 AND a.label_band=?", band)
				// Until the timer publishes the new watermark, seek only
				// newly eligible dates and apply the same label band.
				if read.current.movieSQL != "" && read.current.cutoff > read.cutoff {
					appendArm(dateIndex, "a.movie=1 AND a.visible=0 AND a.label_band=? AND a.released>=? AND a.released<?",
						band, read.cutoff, read.current.cutoff)
				}
				if read.current.movieSQL != "" && read.current.upcoming && read.current.now < read.now {
					appendArm(dateIndex, "a.movie=1 AND a.visible=0 AND a.label_band=? AND a.released>? AND a.released<=?",
						band, read.current.now, read.now)
				}
			}
		}
	}
	if len(arms) > 40 {
		var grouped []string
		for start := 0; start < len(arms); start += 40 {
			grouped = append(grouped, "SELECT * FROM ("+strings.Join(arms[start:min(start+40, len(arms))], " UNION ALL ")+") seeks")
		}
		arms = grouped
	}
	if p.collectionID > 0 {
		outerOrder := strings.ReplaceAll(order, "i.item_ref", "i.shelf_token")
		return "SELECT " + outerColumns + " FROM (SELECT DISTINCT * FROM (" +
			strings.Join(arms, " UNION ALL ") + ") collection_arms) i ORDER BY " + outerOrder + " LIMIT ?", append(params, limit)
	}
	if len(arms) == 1 {
		return arms[0], params
	}
	return "SELECT DISTINCT * FROM (" + strings.Join(arms, " UNION ALL ") + ") i ORDER BY " + order + " LIMIT ?", append(params, limit)
}

func markShelfAdmissionKeys(ctx context.Context, tx *sql.Tx, d store.Dialect, keys []core.RatingKey) error {
	var seqs []int64
	for _, key := range keys {
		if parent, _, part := key.PluginPart(); part {
			key = parent
		} else if parent, _, chapter := key.PluginChapter(); chapter {
			key = parent
		}
		if seq := key.PluginSeq(); seq > 0 {
			seqs = append(seqs, seq)
		}
	}
	if len(seqs) == 0 {
		return nil
	}
	set, bind := numberSet(d == store.Postgres, seqs)
	_, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref)
		SELECT library_id,item_ref FROM plugin_items WHERE seq IN (`+set+`)
		UNION SELECT i.library_id,i.item_ref FROM plugin_item_parts p JOIN plugin_items i ON i.item_ref=p.item_ref
			WHERE p.seq IN (`+set+`)
		ORDER BY library_id,item_ref ON CONFLICT DO NOTHING`, bind, bind)
	return err
}

func init() {
	store.RegisterPluginShelfWrite(markShelfAdmissionKeys, func(ctx context.Context, tx *sql.Tx, d store.Dialect, keys []core.RatingKey) error {
		if err := markShelfAdmissionKeys(ctx, tx, d, keys); err != nil {
			return err
		}
		return maintainShelfAdmissions(ctx, tx, d)
	})
}

// PruneViewerShelfLibraries drops profile references after a grant is revoked.
func (s *Service) PruneViewerShelfLibraries(ctx context.Context, viewer int64, allowed []core.LibraryID) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	d := store.DialectOf(s.db)
	if err := store.LockPluginShelfViewers(ctx, tx, d, viewer); err != nil {
		return err
	}
	libraries, err := viewerShelfLibraryIDs(ctx, tx, viewer)
	if err != nil {
		return err
	}
	if err := lockShelfLibraries(ctx, tx, d, libraries); err != nil {
		return err
	}
	ids := make([]int64, len(allowed))
	for i, id := range allowed {
		ids[i] = int64(id)
	}
	set, arg := numberSet(d == store.Postgres, ids)
	for _, library := range libraries {
		for _, table := range []string{"plugin_shelf_admission_viewer", "plugin_shelf_admission_recording_viewer"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE viewer_id=? AND library_id=? AND view_id NOT IN ("+set+")", viewer, library, arg); err != nil {
				return err
			}
		}
		if err := pruneShelfAdmissionRows(ctx, tx, library); err != nil {
			return err
		}
	}
	return tx.Commit()
}
