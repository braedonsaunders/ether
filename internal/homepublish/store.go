// Package homepublish stores completed Home artifacts shared by all nodes.
package homepublish

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("home_publish", 1, `
CREATE TABLE home_publish_revision (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  revision BIGINT NOT NULL,
  library_revision BIGINT NOT NULL DEFAULT 0
);
INSERT INTO home_publish_revision (id, revision) VALUES (1, 0);
CREATE TABLE home_published (
  kind TEXT NOT NULL,
  scope TEXT NOT NULL,
  revision BIGINT NOT NULL,
  fetched_at BIGINT NOT NULL,
  document TEXT NOT NULL,
  viewer_id BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (kind, scope)
);
CREATE INDEX home_published_viewer ON home_published(viewer_id) WHERE viewer_id > 0;
`)
	store.Register("home_publish", 2, `
CREATE INDEX home_published_pending ON home_published(revision) WHERE revision = 0;
`)
	tables := []string{"home_published"}
	store.RegisterViewerPurge("home_publish", tables, deleteViewerArtifacts)
	store.RegisterViewerMerge("home_publish", tables, func(ctx context.Context, tx *sql.Tx, from, into int64) error {
		if err := deleteViewerArtifacts(ctx, tx, from); err != nil {
			return err
		}
		return deleteViewerArtifacts(ctx, tx, into)
	})
}

func deleteViewerArtifacts(ctx context.Context, tx *sql.Tx, id int64) error {
	result, err := tx.ExecContext(ctx, "DELETE FROM home_published WHERE viewer_id = ? AND viewer_id > 0", id)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE home_publish_revision SET revision = revision + 1 WHERE id = 1")
	return err
}

const storedLimit = 32 << 20
const decodedLimit = 96 << 20

// documentVersion identifies the on-disk codec and DTO schema. Keep artifact
// kinds and keys stable so refreshed output replaces incompatible documents.
const documentVersion = 1

type envelope struct {
	Version int             `json:"version"`
	Payload json.RawMessage `json:"payload"`
}

// envelopeStart is how an envelope of this version begins.
var envelopeStart = fmt.Appendf(nil, `{"version":%d,"payload":`, documentVersion)

type Stamp struct {
	Revision uint64
	At       time.Time
	Invalid  bool // a row exists but its document cannot be served
}

func Revision(ctx context.Context, db *sql.DB) (uint64, error) {
	var revision uint64
	err := db.QueryRowContext(ctx, "SELECT revision FROM home_publish_revision WHERE id = 1").Scan(&revision)
	return revision, err
}

func LibraryRevision(ctx context.Context, db *sql.DB) (uint64, error) {
	var revision uint64
	err := store.WorkDB(ctx, db).QueryRowContext(ctx, "SELECT library_revision FROM home_publish_revision WHERE id = 1").Scan(&revision)
	return revision, err
}

// LibraryChanged marks a committed library change without replacing any
// usable output. Every node will observe it when serving the next Home.
func LibraryChanged(ctx context.Context, db *sql.DB) error {
	_, err := store.WorkDB(ctx, db).ExecContext(ctx, `
UPDATE home_publish_revision
SET revision = revision + 1, library_revision = library_revision + 1 WHERE id = 1`)
	return err
}

func Read[T any](ctx context.Context, db *sql.DB, kind, scope string, known uint64, dst *T) (Stamp, error) {
	var stamp Stamp
	var at int64
	var document string
	err := store.WorkDB(ctx, db).QueryRowContext(ctx, `
SELECT revision, fetched_at, CASE WHEN revision = ? THEN '' ELSE document END
FROM home_published WHERE kind = ? AND scope = ?`, known, kind, scope).Scan(&stamp.Revision, &at, &document)
	if errors.Is(err, sql.ErrNoRows) {
		return Stamp{}, nil
	}
	if err != nil {
		return Stamp{}, err
	}
	stamp.At = time.Unix(0, at)
	if stamp.Revision == known {
		return stamp, nil
	}
	if !decode(document, dst) {
		return Stamp{Invalid: true}, nil
	}
	return stamp, nil
}

// ReadWithDetail reads a document and, in the same statement, a companion
// kind published with it for the same scope. Each known revision skips a
// document the caller already holds, and withDetail false skips the
// companion's document. A missing companion has a zero stamp. detailRead
// reports whether the companion's document was decoded into detail.
func ReadWithDetail[T, D any](ctx context.Context, db *sql.DB, kind, detailKind, scope string, known, detailKnown uint64, withDetail bool, dst *T, detail *D) (stamp, detailStamp Stamp, detailRead bool, err error) {
	rows, err := store.WorkDB(ctx, db).QueryContext(ctx, `
SELECT kind, revision, fetched_at, CASE
 WHEN kind = ? THEN CASE WHEN revision = ? THEN '' ELSE document END
 WHEN ? = 1 AND revision <> ? THEN document ELSE '' END
FROM home_published WHERE kind IN (?, ?) AND scope = ?`,
		kind, known, store.BoolInt(withDetail), detailKnown, kind, detailKind, scope)
	if err != nil {
		return Stamp{}, Stamp{}, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var rowKind, document string
		var revision uint64
		var at int64
		if err := rows.Scan(&rowKind, &revision, &at, &document); err != nil {
			return Stamp{}, Stamp{}, false, err
		}
		read := Stamp{Revision: revision, At: time.Unix(0, at)}
		if rowKind == kind {
			stamp = read
			if revision != known && !decode(document, dst) {
				stamp = Stamp{Invalid: true}
			}
			continue
		}
		detailStamp = read
		if document == "" {
			continue
		}
		if detailRead = decode(document, detail); !detailRead {
			detailStamp = Stamp{Invalid: true}
		}
	}
	if err := rows.Err(); err != nil {
		return Stamp{}, Stamp{}, false, err
	}
	return stamp, detailStamp, detailRead, nil
}

// ReadScopes reads a kind's aggregate row and any number of its partitions in
// one statement. The stamp describes the aggregate, and is zero when it was
// never published. Missing partitions are absent from the result. Invalid is
// set when any row that was found cannot be served.
func ReadScopes[A, V any](ctx context.Context, db *sql.DB, kind string, scopes []string, aggregate *A) (Stamp, map[string]V, error) {
	wanted, arg := store.TextKeyRows(store.DialectOf(db), append([]string{""}, scopes...))
	rows, err := store.WorkDB(ctx, db).QueryContext(ctx, `
SELECT scope, revision, fetched_at, document
FROM home_published WHERE kind = ? AND scope IN (`+wanted+`)`, kind, arg)
	if err != nil {
		return Stamp{}, nil, err
	}
	defer rows.Close()
	var stamp Stamp
	invalid := false
	out := make(map[string]V, len(scopes))
	for rows.Next() {
		var scope, document string
		var revision uint64
		var at int64
		if err := rows.Scan(&scope, &revision, &at, &document); err != nil {
			return Stamp{}, nil, err
		}
		if scope == "" {
			var value A
			if !decode(document, &value) {
				invalid = true
				continue
			}
			*aggregate = value
			stamp = Stamp{Revision: revision, At: time.Unix(0, at)}
			continue
		}
		var value V
		if !decode(document, &value) {
			invalid = true
			continue
		}
		out[scope] = value
	}
	if err := rows.Err(); err != nil {
		return Stamp{}, nil, err
	}
	stamp.Invalid = invalid
	return stamp, out, nil
}

// ReadWithScope reads an aggregate and a viewer partition from one revision.
func ReadWithScope[A, V any](ctx context.Context, db *sql.DB, kind, scope string, aggregate *A, viewer *V) (Stamp, error) {
	var stamp Stamp
	var at int64
	var base, scoped string
	err := store.WorkDB(ctx, db).QueryRowContext(ctx, `
SELECT base.revision, base.fetched_at, base.document, COALESCE(scoped.document, '')
FROM home_published base
LEFT JOIN home_published scoped ON scoped.kind = base.kind AND scoped.scope = ? AND scoped.revision = base.revision
WHERE base.kind = ? AND base.scope = ''`, scope, kind).Scan(&stamp.Revision, &at, &base, &scoped)
	if errors.Is(err, sql.ErrNoRows) {
		return Stamp{}, nil
	}
	if err != nil {
		return Stamp{}, err
	}
	var baseValue A
	var scopedValue V
	if !decode(base, &baseValue) || scoped != "" && !decode(scoped, &scopedValue) {
		return Stamp{Invalid: true}, nil
	}
	*aggregate, *viewer = baseValue, scopedValue
	stamp.At = time.Unix(0, at)
	return stamp, nil
}

func decode[T any](document string, dst *T) bool {
	raw, err := store.UnpackJSONText(document, decodedLimit)
	if err != nil {
		return false
	}
	var doc envelope
	if payload, ok := bytes.CutPrefix(raw, envelopeStart); ok && bytes.HasSuffix(payload, []byte("}")) {
		// As publish writes it. Reading the envelope apart would go over a
		// document of many megabytes twice more.
		doc = envelope{Version: documentVersion, Payload: payload[:len(payload)-1]}
	} else if err := json.Unmarshal(raw, &doc); err != nil {
		return false
	}
	if doc.Version != documentVersion || len(doc.Payload) == 0 || string(doc.Payload) == "null" {
		return false
	}
	// Decode into a temporary value so a corrupt payload cannot leave the
	// caller with fields that survived partial JSON decoding.
	var value T
	if err := json.Unmarshal(doc.Payload, &value); err != nil {
		return false
	}
	*dst = value
	return true
}

type Artifact struct {
	Kind, Scope string
	Value       any
	ViewerID    int64
}

func Publish(ctx context.Context, db *sql.DB, kind, scope string, at time.Time, value any) (uint64, error) {
	return PublishAll(ctx, db, at, Artifact{Kind: kind, Scope: scope, Value: value})
}

func PublishAll(ctx context.Context, db *sql.DB, at time.Time, artifacts ...Artifact) (uint64, error) {
	return publish(ctx, db, "", at, artifacts)
}

// ReplaceKind atomically replaces an aggregate and all of its indexed
// partitions so a viewer who dropped out of the aggregate has no old data.
func ReplaceKind(ctx context.Context, db *sql.DB, kind string, at time.Time, artifacts ...Artifact) (uint64, error) {
	return publish(ctx, db, kind, at, artifacts)
}

// readReplaced reads the documents that publish is about to replace. SQLite walks through
// each to free its pages. On a slow disk with little of the database in memory that took
// half a minute, and everybody who saved something waited. What it does not read here the
// write reads itself.
func readReplaced(ctx context.Context, db *sql.DB, replaceKind string, artifacts []Artifact) {
	if store.DialectOf(db) != store.SQLite {
		return
	}
	read := func(where string, args ...any) {
		var letters sql.NullInt64 // to count them all of it is read
		_ = store.WorkDB(ctx, db).QueryRowContext(ctx, "SELECT SUM(length(document)) FROM home_published WHERE "+where, args...).Scan(&letters)
	}
	if replaceKind != "" {
		read("kind = ?", replaceKind)
	}
	for _, artifact := range artifacts {
		if artifact.Kind != replaceKind {
			read("kind = ? AND scope = ?", artifact.Kind, artifact.Scope)
		}
	}
}

func encode(db *sql.DB, artifact Artifact) (string, error) {
	pack := store.PackRepeatedJSONText
	if store.DialectOf(db) == store.Postgres {
		// During an update a server of the release before stands beside this one,
		// and would drop a document that it cannot read.
		pack = store.PackJSONText
	}
	payload, err := json.Marshal(artifact.Value)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(envelope{Version: documentVersion, Payload: payload})
	if err != nil {
		return "", err
	}
	document := pack(raw, storedLimit, decodedLimit)
	if document == "" {
		return "", fmt.Errorf("Home output %s exceeds storage limit", artifact.Kind)
	}
	return document, nil
}

// Renew saves again what was published with revision, when only its age and what goes with
// that are new. Pages made with it stay as they are. It reports false when something else
// has been published since.
func Renew(ctx context.Context, db *sql.DB, revision uint64, at time.Time, artifact Artifact) (bool, error) {
	document, err := encode(db, artifact)
	if err != nil {
		return false, err
	}
	readReplaced(ctx, db, "", []Artifact{artifact})
	result, err := store.WorkDB(ctx, db).ExecContext(ctx, `
UPDATE home_published SET fetched_at = ?, document = ? WHERE kind = ? AND scope = ? AND revision = ?`,
		at.UnixNano(), document, artifact.Kind, artifact.Scope, revision)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

func publish(ctx context.Context, db *sql.DB, replaceKind string, at time.Time, artifacts []Artifact) (uint64, error) {
	documents := make([]string, len(artifacts))
	for i, artifact := range artifacts {
		document, err := encode(db, artifact)
		if err != nil {
			return 0, err
		}
		documents[i] = document
	}
	readReplaced(ctx, db, replaceKind, artifacts)
	tx, err := store.WorkDB(ctx, db).BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if replaceKind != "" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM home_published WHERE kind = ?", replaceKind); err != nil {
			return 0, err
		}
	}
	for i, artifact := range artifacts {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO home_published (kind, scope, revision, fetched_at, document, viewer_id) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (kind, scope) DO UPDATE SET
revision = excluded.revision, fetched_at = excluded.fetched_at, document = excluded.document,
viewer_id = excluded.viewer_id`,
			artifact.Kind, artifact.Scope, 0, at.UnixNano(), documents[i], artifact.ViewerID); err != nil {
			return 0, err
		}
	}
	// Staged rows are private to this transaction. Take the shared
	// revision lock after the document writes and stamp the indexed rows
	// before commit, so a reader cannot see a mixed publication.
	var revision uint64
	if err := tx.QueryRowContext(ctx, `
UPDATE home_publish_revision SET revision = revision + 1 WHERE id = 1 RETURNING revision`).Scan(&revision); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE home_published SET revision = ? WHERE revision = 0", revision); err != nil {
		return 0, err
	}
	return revision, tx.Commit()
}
