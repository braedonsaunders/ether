package homepublish

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

type sampleDocument struct {
	Title string
}

func TestSQLitePublicationWritesOnlyFinalRevision(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite document write count")
	}
	ctx := t.Context()
	at := time.Unix(1234, 567)
	value := sampleDocument{Title: strings.Repeat("large publication document ", 5000)}
	changes := func() int64 {
		t.Helper()
		var count int64
		if err := db.QueryRowContext(ctx, "SELECT total_changes()").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	publish := func(at time.Time, value sampleDocument, wantChanges int64) uint64 {
		t.Helper()
		before := changes()
		revision, err := Publish(ctx, db, "sample", "", at, value)
		if err != nil {
			t.Fatal(err)
		}
		if got := changes() - before; got != wantChanges {
			t.Fatalf("changed %d rows, want %d", got, wantChanges)
		}
		var read sampleDocument
		stamp, err := Read(ctx, db, "sample", "", 0, &read)
		if err != nil || stamp.Invalid || stamp.Revision != revision || !stamp.At.Equal(at) || read != value {
			t.Fatalf("stored stamp=%+v, value matches=%t, err=%v", stamp, read == value, err)
		}
		return revision
	}
	first := publish(at, value, 2)
	if repeat := publish(at, value, 0); repeat != first {
		t.Fatalf("repeat revision %d, want %d", repeat, first)
	}
	value.Title += "changed"
	changed := publish(at, value, 2)
	if changed <= first {
		t.Fatalf("content revision %d did not advance from %d", changed, first)
	}
	if refreshed := publish(at.Add(time.Minute), value, 2); refreshed <= changed {
		t.Fatalf("freshness revision %d did not advance from %d", refreshed, changed)
	}
}

func TestSQLiteReplacementRetainsCurrentScopesAndRemovesObsoleteOnes(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite replacement reuse")
	}
	ctx := t.Context()
	at := time.Unix(1234, 0)
	const kind = "scoped"
	base := Artifact{Kind: kind, Value: sampleDocument{Title: "aggregate"}}
	kept := Artifact{Kind: kind, Scope: "7", Value: sampleDocument{Title: "kept"}, ViewerID: 7}
	removed := Artifact{Kind: kind, Scope: "8", Value: sampleDocument{Title: "removed"}, ViewerID: 8}
	replace := func(artifacts ...Artifact) uint64 {
		t.Helper()
		revision, err := ReplaceKind(ctx, db, kind, at, artifacts...)
		if err != nil {
			t.Fatal(err)
		}
		return revision
	}
	first := replace(base, kept, removed)
	if repeat := replace(removed, base, kept); repeat != first {
		t.Fatalf("repeat revision %d, want %d", repeat, first)
	}
	// A duplicate scope must not hide the obsolete row from replacement.
	next := replace(base, kept, kept)
	if next <= first {
		t.Fatalf("replacement revision %d did not advance from %d", next, first)
	}
	var aggregate, viewer sampleDocument
	stamp, err := ReadWithScope(ctx, db, kind, kept.Scope, &aggregate, &viewer)
	if err != nil || stamp.Invalid || stamp.Revision != next || aggregate.Title != "aggregate" || viewer.Title != "kept" {
		t.Fatalf("kept scope: stamp=%+v aggregate=%+v viewer=%+v err=%v", stamp, aggregate, viewer, err)
	}
	stamp, err = ReadWithScope(ctx, db, kind, removed.Scope, &aggregate, &viewer)
	if err != nil || stamp.Invalid || stamp.Revision != next || viewer != (sampleDocument{}) {
		t.Fatalf("removed scope: stamp=%+v viewer=%+v err=%v", stamp, viewer, err)
	}
}

func TestPublicationDecodeMissCanBeOverwritten(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	now := time.Unix(1234, 567)
	for _, tc := range []struct {
		name, document string
	}{
		{"previous version", `{"version":999,"payload":{"Title":"old"}}`},
		{"pre-envelope data", `"Z29i"`},
		{"bad payload", `{"version":1,"payload":{"Title":19}}`},
		{"broken compression", "gzip:invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rev, err := Publish(ctx, db, "sample", tc.name, now, sampleDocument{Title: "first"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "UPDATE home_published SET document=? WHERE kind=? AND scope=?",
				tc.document, "sample", tc.name); err != nil {
				t.Fatal(err)
			}
			value := sampleDocument{Title: "unchanged"}
			stamp, err := Read(ctx, db, "sample", tc.name, 0, &value)
			if err != nil || !stamp.Invalid || stamp.Revision != 0 || value.Title != "unchanged" {
				t.Fatalf("invalid publication mutated the reader: stamp=%+v value=%+v err=%v", stamp, value, err)
			}
			next, err := Publish(ctx, db, "sample", tc.name, now, sampleDocument{Title: "recovered"})
			if err != nil || next <= rev {
				t.Fatalf("replace revision=%d after %d: %v", next, rev, err)
			}
			stamp, err = Read(ctx, db, "sample", tc.name, rev, &value)
			if err != nil || stamp.Invalid || stamp.Revision != next || !stamp.At.Equal(now) || value.Title != "recovered" {
				t.Fatalf("replacement stamp=%+v value=%+v err=%v", stamp, value, err)
			}
		})
	}
}

func TestViewerPurgeRemovesOnlyOwnedArtifactsAndInvalidatesHome(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	now := time.Unix(1234, 0)
	value := sampleDocument{Title: "stored"}
	rev, err := PublishAll(ctx, db, now,
		Artifact{Kind: "recommendations", Scope: "7", Value: value, ViewerID: 7},
		Artifact{Kind: "taste", Scope: "7", Value: value, ViewerID: 7},
		Artifact{Kind: "recommendations", Scope: "8", Value: value, ViewerID: 8},
		Artifact{Kind: "recommendations", Scope: "-1", Value: value})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := store.PurgeViewer(ctx, tx, 7); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	current, err := Revision(ctx, db)
	if err != nil || current <= rev {
		t.Fatalf("purge revision=%d after %d: %v", current, rev, err)
	}
	for _, tc := range []struct {
		kind, scope string
		want        uint64
	}{{"recommendations", "7", 0}, {"taste", "7", 0}, {"recommendations", "8", rev}, {"recommendations", "-1", rev}} {
		var decoded sampleDocument
		stamp, err := Read(ctx, db, tc.kind, tc.scope, 0, &decoded)
		if err != nil || stamp.Invalid || stamp.Revision != tc.want {
			t.Fatalf("%s/%s: stamp=%+v, want revision=%d, err=%v", tc.kind, tc.scope, stamp, tc.want, err)
		}
	}
}
