package pluginitems

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const shelfCollectionAdmissionTable = "plugin_shelf_admission_collection"

func shelfCollectionAdmissionDDL(ref string) string {
	ddl := `CREATE TABLE plugin_shelf_admission_collection (
	library_id BIGINT NOT NULL, policy_hash TEXT NOT NULL, collection_id BIGINT NOT NULL,
	item_ref ` + ref + ` NOT NULL, source_ref ` + ref + ` NOT NULL, level ` + ref + ` NOT NULL,
	released BIGINT NOT NULL, added_at BIGINT NOT NULL, rating DOUBLE PRECISION NOT NULL,
	sort_title ` + ref + ` NOT NULL, year BIGINT NOT NULL, idx BIGINT NOT NULL, track_order ` + ref + ` NOT NULL,
	movie INTEGER NOT NULL, visible INTEGER NOT NULL,label_band INTEGER NOT NULL,
	PRIMARY KEY(library_id,policy_hash,collection_id,item_ref)
);
CREATE INDEX plugin_shelf_admission_collection_source ON plugin_shelf_admission_collection(library_id,source_ref,policy_hash);
CREATE INDEX plugin_shelf_admission_collection_date ON plugin_shelf_admission_collection(library_id,policy_hash,movie,released);
CREATE INDEX plugin_shelf_admission_collection_scope_date ON plugin_shelf_admission_collection(library_id,policy_hash,collection_id,level,movie,released,item_ref);
`
	for _, col := range shelfRatingSorts {
		for _, dir := range []string{"ASC", "DESC"} {
			tie := "ASC"
			if col != "released" {
				tie = dir
			}
			ddl += "CREATE INDEX " + shelfCollectionAdmissionIndex(col, dir) +
				" ON plugin_shelf_admission_collection(library_id,policy_hash,collection_id,level,visible,label_band," +
				col + " " + dir + ",item_ref " + tie + ");\n"
		}
	}
	return ddl
}

func shelfCollectionAdmissionIndex(col, dir string) string {
	return "plugin_shelf_admission_collection_" + col + "_" + strings.ToLower(dir)
}

func writeShelfCollectionAdmission(ctx context.Context, tx *sql.Tx, d store.Dialect, lib core.LibraryID, p shelfAdmissionProgram, dirty bool) error {
	w := p.watermark
	dateProjection := ",0,1"
	args := []any{p.hash}
	if w.movieSQL != "" {
		dateProjection = ",CASE WHEN " + w.movieSQL + " THEN 1 ELSE 0 END," +
			"CASE WHEN NOT (" + w.movieSQL + ") OR i.released<? OR (CAST(? AS INTEGER)=1 AND i.released>?) THEN 1 ELSE 0 END"
		args = append(args, w.cutoff, w.upcoming, w.now)
	}
	// The same policy applies to a collection entry. Its key can belong
	// to a picked part instead of the parent item that owns the fields.
	predicate := strings.ReplaceAll(p.where, pluginRatingKeySQL("i.seq"), "("+memberKeySQL(true)+")")
	labelSQL, labelArgs := p.labels.projection(d, memberKeySQL(true))
	args = append(args, labelArgs...)
	query := `INSERT INTO plugin_shelf_admission_collection(library_id,policy_hash,collection_id,source_ref,` + shelfAdmissionColumns + `)
		SELECT i.library_id,CAST(? AS TEXT),r.collection_id,i.item_ref,
		r.item_ref,i.level,r.released,r.added_at,r.rating,r.sort_title,r.year,r.idx,r.track_order` + dateProjection + "," + labelSQL +
		" FROM plugin_items i JOIN plugin_collection_items r ON r.source_ref=i.item_ref AND r.live=1 WHERE i.library_id=? AND (" + predicate + ")"
	args = append(append(args, lib), p.args...)
	if p.collectionID > 0 {
		query += " AND r.collection_id=?"
		args = append(args, p.collectionID)
	}
	if dirty {
		query += " AND i.item_ref IN (SELECT d.item_ref FROM plugin_shelf_admission_dirty d WHERE d.library_id=?)"
		args = append(args, lib)
	}
	_, err := tx.ExecContext(ctx, query, args...)
	return err
}

// Read the identifying values that affect admission before a collection
// replaces its rows. Order positions elsewhere in the collection do not
// force re-evaluation of unchanged shelf entries.
func collectionShelfMembers(ctx context.Context, tx *sql.Tx, id int64) (map[string]collectionShelfMember, error) {
	rows, err := tx.QueryContext(ctx, `SELECT item_ref,source_ref,sort_title,idx FROM plugin_collection_items
		WHERE collection_id=? AND live=1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]collectionShelfMember)
	for rows.Next() {
		var ref string
		var m collectionShelfMember
		if err := rows.Scan(&ref, &m.source, &m.title, &m.idx); err != nil {
			return nil, err
		}
		out[ref] = m
	}
	return out, rows.Err()
}

type collectionShelfMember struct {
	source, title string
	idx           int
}
