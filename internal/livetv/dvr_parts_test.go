package livetv

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func TestDVRPartsAfterWriterLoss(t *testing.T) {
	for _, mode := range []string{"separate", "shared", "before-checkpoint", "expired"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			now, advance := dvrTestClock()
			first, next := t.TempDir(), t.TempDir()
			if mode == "shared" {
				next = first
			}
			opts := Options{Node: "writer", Now: now, Clustered: func() bool { return true }, DVR: func() DVRSettings { return DVRSettings{Dir: first, PeerFiles: true} }}
			a := testService(t, opts)
			opts.Node, opts.DB, opts.DVR = "other", a.o.DB, func() DVRSettings { return DVRSettings{Dir: next, PeerFiles: true} }
			b := testService(t, opts)
			j := dvr.Job{ID: "episode", UserID: 1, Programme: dvr.Programme{Title: "Series", ChannelID: "one", Start: now(), End: now().Add(10 * time.Minute)}}
			st := a.recorder.store
			if err := st.InsertJob(ctx, &j); err != nil {
				t.Fatal(err)
			}
			writer := &dvrRecorder{d: a.recorder, job: j}
			release := claimDVRFixture(t, writer)
			old, f, err := writer.open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString("before"); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if mode != "before-checkpoint" {
				old.MediaPrefix = &dvr.MediaPrefix{Size: 6, Hash: fmt.Sprintf("%x", sha256.Sum256([]byte("before")))}
				if err := writer.checkpoint(ctx, &old, dvrProgress{bytes: 6, duration: time.Minute}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := a.o.DB.ExecContext(ctx, "UPDATE livetv_dvr_leases SET until_ms=0 WHERE job_id=?", j.ID); err != nil {
				t.Fatal(err)
			}
			advance(ctx, 3*time.Minute)
			w := httptest.NewRecorder()
			b.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/dvr/jobs/"+j.ID, nil))
			var visible dvr.Job
			if err := json.Unmarshal(w.Body.Bytes(), &visible); err != nil || visible.Status == "recording" || visible.ID != j.ID {
				t.Error("console after lease loss", w.Body.String(), err)
			}
			if mode == "expired" {
				advance(ctx, 10*time.Minute)
			}
			other := &dvrRecorder{d: b.recorder, job: j}
			defer claimDVRFixture(t, other)()
			release()
			if mode == "expired" {
				other.finishOrphan(ctx)
			} else {
				rec, out, err := other.open(ctx)
				if err != nil || out == nil {
					t.Fatal("takeover", err)
				}
				if _, err := out.WriteString("after"); err != nil {
					t.Fatal(err)
				}
				if err := out.Close(); err != nil {
					t.Fatal(err)
				}
				if err := writer.checkpoint(ctx, &old, dvrProgress{}); !errors.Is(err, dvr.ErrLeaseLost) {
					t.Fatal("stale writer", err)
				}
				if mode == "shared" {
					if rec.ID != old.ID {
						t.Fatal("split shared file")
					}
					checkRecordingPart(t, old.Path+dvrPartialSuffix, "beforeafter")
					return
				}
				if rec.ID == old.ID || rec.Path == old.Path || rec.Writer != "other" {
					t.Fatal("reused recording", rec)
				}
				other.finish(ctx, rec, dvrProgress{duration: time.Minute, bytes: 5, gaps: rec.Gaps}, nil)
				checkRecordingPart(t, rec.Path, "after")
				got, err := st.Job(ctx, j.ID)
				if err != nil || got.Status != dvr.JobPartial || got.RecordingID != rec.ID {
					t.Fatal(got, err)
				}
			}
			checkRecordingPart(t, old.Path+dvrPartialSuffix, "before")
			if err := a.recorder.sweepStorage(ctx); err != nil {
				t.Fatal(err)
			}
			checkRecordingPart(t, old.Path, "before")
			recovered, err := st.Recording(ctx, old.ID)
			if err != nil || recovered.Status != dvr.JobPartial || recovered.SizeBytes != 6 || recovered.Gaps == 0 {
				t.Fatal(recovered, err)
			}
			got, err := st.Job(ctx, j.ID)
			if err != nil || got.Status != dvr.JobPartial || (got.RecordingID == old.ID) != (mode == "expired") {
				t.Fatal(got, err)
			}
		})
	}
}

func checkRecordingPart(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Clean(path))
	if err != nil || string(got) != want {
		t.Fatalf("%s: got %q, want %q (%v)", path, got, want, err)
	}
}

func TestDVRPartAfterWriterReturns(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s := testService(t, Options{Node: "writer", DVR: func() DVRSettings { return DVRSettings{Dir: dir, PeerFiles: true} }})
	d := s.recorder
	now := time.Now()
	j := dvr.Job{ID: "cut", UserID: 1, Programme: dvr.Programme{Title: "News", ChannelID: "news", Start: now.Add(-2 * time.Hour), End: now.Add(-time.Hour)}}
	if err := d.store.InsertJob(ctx, &j); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: d, job: j}
	release := claimDVRFixture(t, r)
	old, f, err := r.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("old"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// A server that failed to close the job on another disk left these rows.
	old.SizeBytes, old.DurationMS = 3, 60000
	old.Writer = ""
	old.MediaPrefix = &dvr.MediaPrefix{Size: 3, Hash: fmt.Sprintf("%x", sha256.Sum256([]byte("old")))}
	r.waitForMedia(ctx, old)
	release()
	if err := d.sweepStorage(ctx); err != nil {
		t.Fatal(err)
	}
	checkRecordingPart(t, old.Path, "old")
	got, err := d.store.Job(ctx, j.ID)
	if err != nil || got.Status != dvr.JobPartial {
		t.Fatal(got, err)
	}
}
