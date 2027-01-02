package livetv

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func TestRecordingMaintenanceSkipsUnrelatedFile(t *testing.T) {
	for _, mode := range []string{"deferred", "timed", "quota"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			s := testService(t, Options{Node: "entry", WorkAllowed: func() bool { return false }, DVR: func() DVRSettings { return DVRSettings{Dir: dir, PeerFiles: true, MaxBytes: 2} }})
			d := s.recorder
			st := d.store
			rule := dvr.Rule{UserID: 1, Title: "News", SlotMinute: -1, Enabled: true, Keep: dvr.Keep{Mode: dvr.KeepDays, N: 1}}
			if err := st.SaveRule(ctx, &rule); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "news.ts")
			if err := os.WriteFile(path, []byte("different file"), 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "deferred" {
				if _, err := s.o.DB.ExecContext(ctx, "INSERT INTO livetv_dvr_removals(id,path,size_bytes,retry_ms) VALUES('old',?,4,0)", path); err != nil {
					t.Fatal(err)
				}
				if err := d.retryRecordingRemovals(ctx, nil); err != nil {
					t.Fatal(err)
				}
				pending, err := st.PendingRecordingRemovals(ctx)
				if err != nil || len(pending) != 1 {
					t.Fatal(pending, err)
				}
			} else {
				rec := dvr.Recording{ID: "old", JobID: "old", UserID: 1, Writer: "worker", RuleID: rule.ID, SizeBytes: 4, Status: dvr.JobCompleted, Path: path, Created: time.Now().Add(-72 * time.Hour), MediaPrefix: &dvr.MediaPrefix{Size: 4, Hash: fmt.Sprintf("%x", sha256.Sum256([]byte("news")))}}
				if err := st.SaveRecording(ctx, &rec); err != nil {
					t.Fatal(err)
				}
				if mode == "timed" {
					_ = d.applyRuleRetention(ctx, rule)
				} else {
					_, _ = d.cleanStorage(ctx, 0)
				}
				_, row := st.Recording(ctx, rec.ID)
				if row != nil {
					t.Fatal(row)
				}
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != "different file" {
				t.Error("unrelated file removed", err)
			}
		})
	}
}

func TestDeferredUnlinkPastMissingFiles(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s := testService(t, Options{Node: "writer", WorkAllowed: func() bool { return false }, DVR: func() DVRSettings { return DVRSettings{Dir: dir, PeerFiles: true} }})
	st := s.recorder.store
	for i := 0; i <= dvr.RetentionBatchSize; i++ {
		id := fmt.Sprintf("job%03d", i)
		rec := dvr.Recording{ID: id, JobID: id, UserID: 1, Path: filepath.Join(dir, id+".ts"), SizeBytes: 4, MediaPrefix: &dvr.MediaPrefix{Size: 4, Hash: fmt.Sprintf("%x", sha256.Sum256([]byte("news")))}, Status: dvr.JobCompleted}
		if i == dvr.RetentionBatchSize {
			rec.Writer = "writer"
			if err := os.WriteFile(rec.Path, []byte("news"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.SaveRecording(ctx, &rec); err != nil {
			t.Fatal(err)
		}
		if err := st.QueuePeerRemoval(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		if err := s.recorder.retryRecordingRemovals(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, fmt.Sprintf("job%03d.ts", dvr.RetentionBatchSize))); !os.IsNotExist(err) {
		t.Error("64 missing legacy files keep the known writer from seeing its queued file after three passes")
	}
	var unchanged int
	if err := s.o.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM livetv_dvr_removals WHERE retry_ms=0").Scan(&unchanged); err != nil || unchanged != dvr.RetentionBatchSize {
		t.Fatal(unchanged, err)
	}
	// The first volume comes back after the cursor passed its entry.
	first := filepath.Join(dir, "job000.ts")
	if err := os.WriteFile(first, []byte("news"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recorder.retryRecordingRemovals(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Error("cursor did not return to the first file", err)
	}
}
