package livetv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDVRSharedAppendReturnsWhenDatabaseSilentAtShutdown(t *testing.T) {
	rawURL := os.Getenv(store.TestPostgresEnv)
	if rawURL == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	wire, proxy := newDVRDatabaseWire(t, rawURL)
	db, err := store.OpenTestPostgres(ctx, proxy)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defer wire.switchTo("")
	dir := t.TempDir()
	s := testService(t, Options{DB: db, Clustered: func() bool { return true }, DVR: func() DVRSettings { return DVRSettings{Dir: dir} }})
	start := time.Now()
	job := dvr.Job{ID: "stop-on-silent-connection", UserID: 1, Programme: dvr.Programme{
		ID: "fixture", ChannelID: "fixture", Title: "Programme", Start: start, End: start.Add(time.Minute),
	}}
	if err := s.recorder.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: s.recorder, job: job}
	defer claimDVRFixture(t, r)()
	defer wire.switchTo("")
	recording, file, err := r.open(ctx)
	if err != nil || file == nil {
		t.Fatalf("opening initial recording: %v", err)
	}
	defer file.Close()
	var before, after int64
	if err := db.QueryRowContext(ctx, "SELECT until_ms FROM livetv_dvr_leases WHERE job_id=?", job.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	first := []byte("first|")
	progress := dvrProgress{bytes: int64(len(first)), duration: time.Second, capture: dvr.CaptureProgress{End: start.Add(time.Second)}}
	if _, err := r.writeProgress(ctx, file, &recording, progress, 0, first); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, "SELECT until_ms FROM livetv_dvr_leases WHERE job_id=?", job.ID).Scan(&after); err != nil || after <= before {
		t.Fatalf("the piece did not renew its lease: before %d, after %d, err %v", before, after, err)
	}
	// Start with a new TCP connection that the proxy accepts and holds.
	// A cached connection would just fail immediately when the wire cuts it.
	db.SetMaxIdleConns(0)
	wire.switchTo("silent")
	parent, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	next := progress
	next.bytes += int64(len("second|"))
	go func() {
		_, err := r.writeProgress(parent, file, &recording, next, progress.bytes, []byte("second|"))
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !dvrDatabaseError(err) {
			t.Errorf("silent shared append returned %v, want database timeout", err)
		}
	case <-time.After(5 * time.Second):
		wire.switchTo("")
		<-done
		t.Fatal("shared append held the recorder open during shutdown")
	}
	got, err := os.ReadFile(recording.Path + dvrPartialSuffix)
	if err != nil || string(got) != string(first) {
		t.Fatalf("shared file changed before the lease was confirmed: %q, %v", got, err)
	}

	t.Run("timeout after the file write", func(t *testing.T) {
		wire.switchTo("")
		db.SetMaxIdleConns(2)
		// Delay COMMIT only after a complete piece is on disk.
		_, err := db.ExecContext(ctx, `
CREATE SEQUENCE dvr_slow_commit;
CREATE FUNCTION dvr_test_slow_commit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF nextval('dvr_slow_commit') = 1 THEN PERFORM pg_sleep(5); END IF;
  RETURN NEW;
END; $$;
CREATE CONSTRAINT TRIGGER dvr_test_slow_commit AFTER UPDATE ON livetv_dvr_recordings
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
WHEN (NEW.size_bytes > OLD.size_bytes)
EXECUTE FUNCTION dvr_test_slow_commit();`)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.appendWithLease(ctx, file, &recording, progress, next, nil, []byte("second|")); err != nil || !r.databaseAway() {
			t.Fatalf("did not keep the appended bytes for another checkpoint: %v", err)
		}
		stat, err := file.Stat()
		if err != nil || stat.Size() != next.bytes || recording.SizeBytes != progress.bytes {
			t.Fatalf("timed-out COMMIT: file %v, checkpoint %d, err %v", stat, recording.SizeBytes, err)
		}
		if err := r.saveOfflineProgress(ctx, &core.User{ID: 1, IsOwner: true}, file, &recording, next); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(recording.Path + dvrPartialSuffix)
		if err != nil || string(got) != "first|second|" || recording.SizeBytes != next.bytes {
			t.Fatalf("recovered checkpoint: %q, %d bytes, err %v", got, recording.SizeBytes, err)
		}
	})
	t.Run("finish with a silent database", func(t *testing.T) {
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		db.SetMaxIdleConns(0)
		wire.switchTo("silent")
		defer wire.switchTo("")
		started := time.Now()
		r.finish(parent, recording, next, &core.User{ID: 1, IsOwner: true})
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("finish waited %s for the silent database", elapsed)
		}
		if _, err := os.Stat(recording.Path); !os.IsNotExist(err) {
			t.Fatalf("finish published without its lease: %v", err)
		}
		got, err := os.ReadFile(recording.Path + dvrPartialSuffix)
		if err != nil || string(got) != "first|second|" {
			t.Fatalf("finish changed the saved partial: %q, %v", got, err)
		}
	})
}

func TestDVRClusterKeepsBatchWhenCommitReplyIsLost(t *testing.T) {
	t.Run("same recorder", func(t *testing.T) { testDVRCommittedBatchReplyLost(t, false) })
	t.Run("peer takes over", func(t *testing.T) { testDVRCommittedBatchReplyLost(t, true) })
}

func testDVRCommittedBatchReplyLost(t *testing.T, takeOver bool) {
	rawURL := os.Getenv(store.TestPostgresEnv)
	if rawURL == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	var drop atomic.Bool
	wire, proxy := newDVRDatabaseWire(t, rawURL, dvrReplyFault{armed: &drop})
	db, err := store.OpenTestPostgres(ctx, proxy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	peerDB := dvrOutagePeerPool(t, db, rawURL)
	peer := dvr.NewStore(peerDB, time.Now)
	dir := t.TempDir()
	opts := Options{DB: db, Clustered: func() bool { return true },
		DVR: func() DVRSettings { return DVRSettings{Dir: dir, MaxBytes: 119} }}
	s := testService(t, opts)
	older := dvr.Recording{ID: "older", JobID: "older", Path: filepath.Join(dir, "older.ts"), UserID: 1, Status: dvr.JobCompleted, SizeBytes: 100}
	if err := os.WriteFile(older.Path, make([]byte, older.SizeBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.recorder.store.SaveRecording(ctx, &older); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	job := dvr.Job{ID: "commit-answer-lost", UserID: 1, Programme: dvr.Programme{
		ID: "fixture", ChannelID: "fixture", Title: "Programme", Start: now, End: now.Add(time.Minute),
	}}
	if err := s.recorder.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: s.recorder, job: job}
	defer claimDVRFixture(t, r)()
	defer wire.switchTo("")
	rec, file, err := r.open(ctx)
	if err != nil || file == nil {
		t.Fatalf("open recording: %v", err)
	}
	defer file.Close()
	first := dvrProgress{bytes: 6, duration: 2 * time.Second, capture: dvr.CaptureProgress{End: now.Add(2 * time.Second)}}
	if _, err := r.writeProgress(ctx, file, &rec, first, 0, []byte("first|")); err != nil {
		t.Fatal(err)
	}
	if space, err := s.recorder.cleanStorage(ctx, 0); err != nil || space.Used != 106 {
		t.Fatalf("initial usage: %d bytes, %v", space.Used, err)
	}
	r.beginOutage()
	next := first
	next.bytes += int64(len("second|third|"))
	next.duration += 4 * time.Second
	next.capture.End = next.capture.End.Add(4 * time.Second)
	if err := r.bufferPieces(first, nil, []byte("second|")); err != nil {
		t.Fatal(err)
	}
	if err := r.bufferPieces(first, nil, []byte("third|")); err != nil {
		t.Fatal(err)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	drop.Store(true)
	if err := r.saveOfflineProgress(ctx, owner, file, &rec, next); !dvrDatabaseError(err) || drop.Load() || r.buffer.bytes != 0 {
		t.Fatalf("lost reply did not preserve one append: %v, reply still armed %v, buffered %d", err, drop.Load(), r.buffer.bytes)
	}
	saved, err := peer.RecordingForJob(ctx, job.ID)
	if err != nil || saved.SizeBytes != next.bytes || saved.Capture == nil || !saved.Capture.End.Equal(next.capture.End) {
		t.Fatalf("a separate connection did not see the committed checkpoint: %+v, %v", saved, err)
	}
	if takeOver {
		opts.DB = peerDB
		successor := testService(t, opts)
		if _, err := peerDB.ExecContext(ctx, "UPDATE livetv_dvr_leases SET until_ms=1 WHERE job_id=?", job.ID); err != nil {
			t.Fatal(err)
		}
		attempt := &dvrRecorder{d: successor.recorder, job: job}
		defer claimDVRFixture(t, attempt)()
		rec, reopened, err := attempt.open(ctx)
		if err != nil || reopened == nil || rec.SizeBytes != next.bytes {
			t.Fatalf("peer could not reopen the committed batch: %+v, %v", rec, err)
		}
		reopened.Close()
	}
	if space, err := s.recorder.cleanStorage(ctx, 0); err != nil || space.Used != 119 {
		t.Errorf("recount after lost reply: %d bytes, %v", space.Used, err)
	}
	if _, err := peer.Recording(ctx, older.ID); err != nil {
		t.Errorf("the recount deleted another recording: %v", err)
	}
	if _, err := os.Stat(older.Path); err != nil {
		t.Errorf("the older recording file was removed: %v", err)
	}
	if !takeOver {
		if err := r.saveOfflineProgress(ctx, owner, file, &rec, next); err != nil || r.retryRelease || r.databaseAway() {
			t.Fatalf("recovery did not reconcile the checkpoint: %v, retry release %v", err, r.retryRelease)
		}
	}
	got, err := os.ReadFile(rec.Path + dvrPartialSuffix)
	saved, readErr := peer.RecordingForJob(ctx, job.ID)
	if err != nil || readErr != nil || string(got) != "first|second|third|" || saved.SizeBytes != next.bytes {
		t.Fatalf("recovered file: %q, checkpoint %d, %v and %v", got, saved.SizeBytes, err, readErr)
	}
}

func TestDVRPermissionDenialPublishesOnlyCompletePieces(t *testing.T) {
	ctx := t.Context()
	dir, now := t.TempDir(), time.Now()
	s := testService(t, Options{Clustered: func() bool { return true },
		DVR: func() DVRSettings { return DVRSettings{Dir: dir} }})
	job := dvr.Job{ID: "deny-after-partial-batch", UserID: 1, Programme: dvr.Programme{
		ID: "fixture", ChannelID: "fixture", Title: "Programme", Start: now, End: now.Add(time.Minute),
	}}
	if err := s.recorder.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: s.recorder, job: job}
	defer claimDVRFixture(t, r)()
	rec, f, err := r.open(ctx)
	if err != nil || f == nil {
		t.Fatalf("opening recording: %v", err)
	}
	defer f.Close()
	first := dvrProgress{bytes: 6, duration: 2 * time.Second,
		capture: dvr.CaptureProgress{End: now.Add(2 * time.Second)}}
	if _, err := r.writeProgress(ctx, f, &rec, first, 0, []byte("first|")); err != nil {
		t.Fatal(err)
	}
	// A buffered write reached disk before the connection dropped.
	// Permission is withdrawn before the next checkpoint.
	if _, err := f.WriteString("abandoned|"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	first.permissionWithdrawn()
	r.finish(ctx, rec, first, nil)
	data, readErr := os.ReadFile(rec.Path)
	saved, dbErr := s.recorder.store.RecordingForJob(ctx, job.ID)
	if readErr != nil || dbErr != nil || string(data) != "first|" || saved.SizeBytes != first.bytes || saved.Status != dvr.JobPartial {
		t.Fatalf("published %q with checkpoint %d and status %s, errors %v and %v",
			data, saved.SizeBytes, saved.Status, readErr, dbErr)
	}
}

func TestDVRManualStopDuringAccountLookupCancelsPendingJob(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var s *Service
	job := dvr.Job{ID: "stop-during-account", UserID: 1, Programme: dvr.Programme{
		ID: "fixture", ChannelID: "fixture", Title: "Programme", Start: time.Now(), End: time.Now().Add(time.Minute),
	}}
	s = testService(t, Options{DVR: func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(ctx context.Context) (*core.User, error) {
			if !s.recorder.stop(job.ID) {
				t.Error("the stop did not find the pending recorder")
			}
			return nil, ctx.Err()
		}})
	if err := s.recorder.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: s.recorder, job: job}
	s.recorder.mu.Lock()
	s.recorder.active[job.ID] = r
	s.recorder.mu.Unlock()
	defer claimDVRFixture(t, r)()
	r.run(ctx)
	saved, err := s.recorder.store.Job(ctx, job.ID)
	if err != nil || saved.Status != dvr.JobCancelled {
		t.Fatalf("manual stop left job %s: %v", saved.Status, err)
	}
}

func TestDVRManualStopDuringAccountLeaseRenewalCancelsPendingJob(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	db.SetMaxOpenConns(1)
	dir, now := t.TempDir(), time.Now()
	s := testService(t, Options{DB: db, DVR: func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(context.Context) (*core.User, error) {
			return nil, errors.New("temporary account lookup failure")
		}})
	job := dvr.Job{ID: "stop-during-renewal", UserID: 1, Programme: dvr.Programme{
		ID: "fixture", ChannelID: "fixture", Title: "Programme", Start: now, End: now.Add(time.Minute),
	}}
	if err := s.recorder.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: s.recorder, job: job}
	defer claimDVRFixture(t, r)()
	s.recorder.mu.Lock()
	s.recorder.active[job.ID] = r
	s.recorder.mu.Unlock()
	held, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	before := db.Stats().WaitCount
	done := make(chan struct{})
	go func() { defer close(done); r.run(ctx) }()
	deadline := time.Now().Add(time.Second)
	for db.Stats().WaitCount <= before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	waiting := db.Stats().WaitCount > before
	stopped := s.recorder.stop(job.ID)
	held.Close()
	<-done
	if !waiting || !stopped {
		t.Fatalf("did not stop the waiting recorder: waiting %v, stopped %v", waiting, stopped)
	}
	saved, err := s.recorder.store.Job(ctx, job.ID)
	if err != nil || saved.Status != dvr.JobCancelled {
		t.Fatalf("manual stop left job %s: %v", saved.Status, err)
	}
}

func TestDVRShutdownDuringAccountLookupDoesNotRenew(t *testing.T) {
	rawURL := os.Getenv(store.TestPostgresEnv)
	if rawURL == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	wire, proxy := newDVRDatabaseWire(t, rawURL)
	db, err := store.OpenTestPostgres(ctx, proxy)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	dir, now := t.TempDir(), time.Now()
	s := testService(t, Options{DB: db, DVR: func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(ctx context.Context) (*core.User, error) {
			wire.switchTo("silent")
			cancel()
			return nil, ctx.Err()
		}})
	job := dvr.Job{ID: "shutdown-during-account", UserID: 1, Programme: dvr.Programme{
		ID: "fixture", ChannelID: "fixture", Title: "Programme", Start: now, End: now.Add(time.Minute),
	}}
	if err := s.recorder.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: s.recorder, job: job}
	defer claimDVRFixture(t, r)()
	defer wire.switchTo("")
	db.SetMaxIdleConns(0)
	done := make(chan struct{})
	go func() { defer close(done); r.run(run) }()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		wire.switchTo("")
		<-done
		t.Fatal("shutdown renewed the lease against a silent database after cancelling the account lookup")
	}
	wire.switchTo("")
	saved, err := s.recorder.store.Job(ctx, job.ID)
	if err != nil || !saved.Status.Pending() {
		t.Fatalf("shutdown changed the scheduled recording: %s, %v", saved.Status, err)
	}
}
