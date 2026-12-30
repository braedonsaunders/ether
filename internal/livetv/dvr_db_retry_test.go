package livetv

import (
	"bytes"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDVRRecorderRetriesPostgresAppend(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("requires PostgreSQL")
	}
	mockDVRFreeSpace(t)
	pieces := [][]byte{[]byte("first piece|"), []byte("second piece|"), []byte("third piece|")}
	for _, row := range []struct {
		name, state string
		failures    int
	}{
		{"one deadlock", "40P01", 1},
		{"ten deadlocks", "40P01", 10},
		{"serialization failure", "40001", 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			db := store.OpenTest(t)
			// Fail while committing the second append, after the recorder has
			// written it to disk. The sequence survives every aborted attempt.
			_, err := db.ExecContext(t.Context(), fmt.Sprintf(`
CREATE SEQUENCE dvr_failed_append;
CREATE FUNCTION dvr_test_append_failure() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF nextval('dvr_failed_append') <= %d THEN
    RAISE EXCEPTION USING ERRCODE = '%s', MESSAGE = 'test transaction rollback';
  END IF;
  RETURN NEW;
END; $$;
CREATE CONSTRAINT TRIGGER dvr_test_append_failure AFTER UPDATE ON livetv_dvr_recordings
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
WHEN (OLD.size_bytes = %d AND NEW.size_bytes = %d)
EXECUTE FUNCTION dvr_test_append_failure();`, row.failures, row.state, len(pieces[0]), len(pieces[0])+len(pieces[1])))
			if err != nil {
				t.Fatal(err)
			}
			rec := recordDVRClockWithDB(t, db, t.TempDir(), pieces, nil, 0, false)
			got, err := os.ReadFile(rec.Path)
			if err != nil {
				t.Fatal(err)
			}
			if want := bytes.Join(pieces, nil); !bytes.Equal(got, want) || rec.SizeBytes != int64(len(want)) {
				t.Errorf("recorded %q (%d bytes saved), want %q once", got, rec.SizeBytes, want)
			}
			if rec.Status != dvr.JobCompleted || rec.DurationMS != (3*dvrClockPieceDuration).Milliseconds() || rec.Gaps != 0 {
				t.Errorf("recording status %s, duration %d ms, gaps %d", rec.Status, rec.DurationMS, rec.Gaps)
			}
			var attempts int
			err = db.QueryRowContext(t.Context(), "SELECT last_value FROM dvr_failed_append").Scan(&attempts)
			if err != nil || attempts != row.failures+1 {
				t.Errorf("second append attempts %d, err %v, want %d", attempts, err, row.failures+1)
			}
		})
	}
}

func TestDVRPostgresRecordingTotalsLockOrder(t *testing.T) {
	rawURL := os.Getenv(store.TestPostgresEnv)
	if rawURL == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	db, err := store.OpenTestPostgres(store.WithMigrationCeiling(ctx, map[string]int{"livetv_dvr": 12}), rawURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := dvr.NewStore(db, nil)
	rec := dvr.Recording{ID: "test-order", UserID: 7, JobID: "job", Status: dvr.JobRecording, SizeBytes: 1}
	if err := s.SaveRecording(ctx, &rec); err != nil {
		t.Fatal(err)
	}
	// Seed a large existing recording library without firing the trigger
	// under test. Keep the two measured totals in descending heap order.
	_, err = db.ExecContext(ctx, `
ALTER TABLE livetv_dvr_recordings DISABLE TRIGGER livetv_dvr_recording_change;
INSERT INTO livetv_dvr_recordings(id,user_id,job_id,match_key,path,status,data,created_ms,updated_ms)
SELECT 'existing-'||n,8,'job-'||n,'','fixture.ts','recording','{}',0,0
FROM generate_series(1,100000) AS n;
ALTER TABLE livetv_dvr_recordings ENABLE TRIGGER livetv_dvr_recording_change;
CREATE INDEX dvr_test_reverse ON livetv_dvr_totals(user_id DESC);
CLUSTER livetv_dvr_totals USING dvr_test_reverse;
CREATE TABLE dvr_test_updates(n BIGSERIAL, user_id BIGINT NOT NULL);
CREATE FUNCTION dvr_test_update_order() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO dvr_test_updates(user_id) VALUES (OLD.user_id);
  RETURN NEW;
END; $$;
CREATE TRIGGER dvr_test_update_order AFTER UPDATE ON livetv_dvr_totals
FOR EACH ROW EXECUTE FUNCTION dvr_test_update_order();`)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	t.Logf("upgrade from DVR schema 12 with 100,000 existing recordings took %s", time.Since(start))
	// Roll back after inspecting each operation to keep the same heap order.
	for _, op := range []struct {
		sql  string
		want string
	}{
		{"UPDATE livetv_dvr_recordings SET size_bytes=2 WHERE id='test-order'", "0,7,0,7"},
		{"DELETE FROM livetv_dvr_recordings WHERE id='test-order'", "0,7"},
	} {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, `SET LOCAL enable_indexscan=off;
SET LOCAL enable_bitmapscan=off;
SET LOCAL enable_indexonlyscan=off;`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, op.sql); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := tx.QueryRowContext(ctx, "SELECT string_agg(user_id::text, ',' ORDER BY n) FROM dvr_test_updates").Scan(&got); err != nil || got != op.want {
			t.Errorf("%s acquired totals in order %q, err %v, want %q", op.sql, got, err, op.want)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}
