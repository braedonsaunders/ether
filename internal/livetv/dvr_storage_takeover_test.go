package livetv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDVRCappedSchedulerPreservesOrReclaimsSpace(t *testing.T) {
	mockDVRFreeSpace(t)
	const mib = 1 << 20
	for _, row := range []struct {
		name       string
		checkpoint int
		older      int
		piece      int
		outage     bool
		protected  bool
	}{
		{name: "takeover with no older file", checkpoint: 6 * mib, piece: mib},
		{name: "takeover preserves the older file", checkpoint: 4 * mib, older: 2 * mib, piece: mib},
		{name: "healthy preflight makes room", older: 8 * mib, piece: mib},
		{name: "healthy preflight refuses protected recordings", older: 8 * mib, piece: mib, protected: true},
		{name: "healthy high bitrate reaches the next cleanup", older: 4 * mib, piece: 2 * mib},
		{name: "buffered high bitrate reaches the next cleanup", older: 4 * mib, piece: 2 * mib, outage: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			now, advance := dvrTestClock()
			owner := &core.User{ID: 1, IsOwner: true}
			o := Options{Now: now, Clustered: func() bool { return true }, WorkAllowed: func() bool { return false },
				DVR:       func() DVRSettings { return DVRSettings{Dir: dir, MaxBytes: 10 * mib, Placed: true} },
				InputUser: func(context.Context) (*core.User, error) { return owner, nil }}
			var wire *dvrDatabaseWire
			if row.outage {
				raw := os.Getenv(store.TestPostgresEnv)
				if raw == "" {
					t.Skip("requires PostgreSQL")
				}
				var address string
				wire, address = newDVRDatabaseWire(t, raw)
				db, err := store.OpenTestPostgres(ctx, address)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
				defer wire.switchTo("")
				o.DB = db
				o.Database = store.NewAvailability(now)
			}
			peer := testService(t, o)
			o.DB = peer.o.DB
			first := testService(t, o)
			channel, err := peer.SaveChannel(ctx, Channel{ID: "cap-scheduler", Name: "Programme", Number: "1",
				Enabled: true, Kind: "iptv", StreamURL: "http://example.invalid/fixture"})
			if err != nil {
				t.Fatal(err)
			}
			start := now()
			job := dvr.Job{ID: "cap-scheduler", UserID: owner.ID, Programme: dvr.Programme{
				ID: "cap-scheduler", ChannelID: channel.ID, Title: "Programme", Start: start, End: start.Add(4 * time.Second),
			}}
			if row.checkpoint != 0 {
				job.Programme.Start = start.Add(-2 * time.Second)
			}
			if err := first.recorder.store.InsertJob(ctx, &job); err != nil {
				t.Fatal(err)
			}
			olderPath := filepath.Join(dir, "older.ts")
			if row.older != 0 {
				if err := os.WriteFile(olderPath, make([]byte, row.older), 0o600); err != nil {
					t.Fatal(err)
				}
				older := dvr.Recording{ID: "older", Path: olderPath, UserID: owner.ID, JobID: "older",
					Status: dvr.JobCompleted, SizeBytes: int64(row.older), Protect: row.protected, Created: start.Add(-time.Hour)}
				if err := first.recorder.store.SaveRecording(ctx, &older); err != nil {
					t.Fatal(err)
				}
			}
			want := bytes.Repeat([]byte("p"), row.checkpoint)
			if row.checkpoint != 0 {
				r := &dvrRecorder{d: first.recorder, job: job}
				release := claimDVRFixture(t, r)
				rec, file, err := r.open(ctx)
				if err != nil || file == nil {
					t.Fatalf("open initial recording: %v", err)
				}
				progress := dvrProgress{bytes: int64(len(want)), duration: 2 * time.Second,
					capture: dvr.CaptureProgress{End: start, Coverage: 2 * time.Second, Target: time.Second}}
				if _, err := r.writeProgress(ctx, file, &rec, progress, 0, want); err != nil {
					t.Fatal(err)
				}
				if _, err := file.Write(bytes.Repeat([]byte("!"), mib)); err != nil {
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
				release()
			}
			tl := newOwnedTimeline("capped recording", peer.logger(), now, 0, nil)
			tl.target, tl.lastPDT = time.Second, start
			publish := func(i int, data []byte) {
				tl.mu.Lock()
				tl.publishLocked(&ownedSegment{data: data, dur: time.Second, ext: "ts"}, start.Add(time.Duration(i+1)*time.Second))
				tl.mu.Unlock()
			}
			var finalPiece []byte
			for i := range 4 {
				data := bytes.Repeat([]byte{byte('a' + i)}, row.piece)
				if row.outage && i == 3 {
					finalPiece = data
				} else {
					publish(i, data)
				}
				want = append(want, data...)
			}
			var buffered atomic.Bool
			peer.recorder.tune = func(ctx context.Context, _ *core.User, _ string, caps core.ClientCaps, _ string) (SessionInfo, error) {
				peer.recorder.mu.Lock()
				r := peer.recorder.active[job.ID]
				r.waitFor = advance
				if row.outage {
					cut := false
					r.waitFor = func(ctx context.Context, delay time.Duration) {
						if !cut {
							rec, err := peer.recorder.store.RecordingForJob(ctx, job.ID)
							if err != nil || rec.SizeBytes != int64(3*row.piece) {
								t.Errorf("checkpoint before SQL cut: %d, %v", rec.SizeBytes, err)
							}
							wire.switchTo("refused")
							o.Database.Fail(errors.New("fixture connection refused"))
							publish(3, finalPiece)
							cut = true
						} else if r.buffer.bytes != 0 && !buffered.Swap(true) {
							wire.switchTo("")
							o.Database.OK()
						}
						advance(ctx, delay)
					}
				}
				peer.recorder.mu.Unlock()
				ss := &session{info: SessionInfo{ID: job.ID, Channel: channel, UserID: owner.ID, StartedAt: now()},
					ctx: ctx, user: *owner, caps: caps, ready: true, last: now(), owned: &ownedLease{tl: tl, release: func() {}}}
				peer.mu.Lock()
				peer.sessions[job.ID] = ss
				peer.mu.Unlock()
				return ss.info, nil
			}
			peer.recorder.startJob(ctx, job.ID)
			for deadline := time.Now().Add(8 * time.Second); ; {
				peer.recorder.mu.Lock()
				active := peer.recorder.active[job.ID] != nil
				peer.recorder.mu.Unlock()
				if !active {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the scheduled attempt did not finish")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if row.outage && !buffered.Load() {
				t.Error("the last piece was never buffered while SQL was disconnected")
			}
			got, jobErr := peer.recorder.store.Job(ctx, job.ID)
			if row.protected {
				if jobErr != nil || got.Status != dvr.JobFailed || got.Reason != "the recordings folder is full" {
					t.Fatalf("healthy preflight: %s, %s, %v", got.Status, got.Reason, jobErr)
				}
				if _, err := os.Stat(olderPath); err != nil {
					t.Fatalf("protected recording was removed: %v", err)
				}
				return
			}
			rec, recErr := peer.recorder.store.RecordingForJob(ctx, job.ID)
			data, fileErr := os.ReadFile(rec.Path)
			if jobErr != nil || recErr != nil || fileErr != nil || got.Status != dvr.JobCompleted ||
				!bytes.Equal(data, want) || rec.SizeBytes != int64(len(want)) {
				t.Errorf("scheduled recording %s (%s), file %d, checkpoint %d, expected %d, errors %v, %v, %v",
					got.Status, got.Reason, len(data), rec.SizeBytes, len(want), jobErr, recErr, fileErr)
			}
			if row.older != 0 {
				_, err := os.Stat(olderPath)
				if row.checkpoint != 0 || row.piece == 2*mib {
					if err != nil {
						t.Errorf("recording removed a film before cleanup: %v", err)
					}
				} else if !os.IsNotExist(err) {
					t.Errorf("healthy preflight did not reclaim space: %v", err)
				}
				if row.piece == 2*mib {
					if err := peer.recorder.sweepStorage(ctx); err != nil {
						t.Fatal(err)
					}
					if _, err := os.Stat(olderPath); !os.IsNotExist(err) {
						t.Errorf("ordinary cleanup did not remove the old film: %v", err)
					}
					if usage, err := peer.recorder.store.RecordingFolderBytes(ctx); err != nil || usage != int64(len(want)) {
						t.Errorf("folder after cleanup: %d, %v", usage, err)
					}
				}
			}
		})
	}
}

func TestDVROrphanDoesNotPublishHLSInitWithoutMedia(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now, _ := dvrTestClock()
	s := testService(t, Options{Now: now, Clustered: func() bool { return true },
		DVR: func() DVRSettings { return DVRSettings{Dir: dir, MaxBytes: 30 << 20, Placed: true} }})
	job := dvr.Job{ID: "orphan-init", UserID: 1, Programme: dvr.Programme{
		ID: "orphan-init", ChannelID: "fixture", Title: "Programme", Start: now().Add(-10 * time.Second), End: now().Add(-time.Second),
	}}
	if err := s.recorder.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: s.recorder, job: job}
	release := claimDVRFixture(t, r)
	rec, file, err := r.open(ctx)
	if err != nil || file == nil {
		t.Fatalf("open orphaned recording: %v", err)
	}
	init := []byte("\x00\x00\x00\x10ftypiso5\x00\x00\x00\x00")
	sum := sha256.Sum256(init)
	rec.MediaPrefix = &dvr.MediaPrefix{Size: len(init), Hash: hex.EncodeToString(sum[:])}
	if err := r.d.store.WithLease(ctx, r.lease, 0, func(tx dvr.LeaseTx) error {
		return tx.SaveRecording(&rec)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(init); err != nil {
		t.Fatal(err)
	}
	file.Close()
	release()
	s.recorder.startJob(ctx, job.ID)
	saved, err := s.recorder.store.Job(ctx, job.ID)
	if err != nil || saved.Status != dvr.JobFailed {
		t.Errorf("init-only job: %s, %v", saved.Status, err)
	}
	if _, err := s.recorder.store.RecordingForJob(ctx, job.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("init-only recording still exists: %v", err)
	}
	for _, path := range []string{rec.Path, rec.Path + dvrPartialSuffix} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("init-only file still exists: %v", err)
		}
	}
}

func TestDVRReclaimStopsAfterCancellation(t *testing.T) {
	mockDVRFreeSpace(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	s := testService(t, Options{DVR: func() DVRSettings { return DVRSettings{Dir: dir, MaxBytes: 10} }})
	for _, id := range []string{"first", "second"} {
		path := filepath.Join(dir, id+".ts")
		if err := os.WriteFile(path, make([]byte, 4), 0o600); err != nil {
			t.Fatal(err)
		}
		rec := dvr.Recording{ID: id, Path: path, JobID: id, UserID: 1, Status: dvr.JobCompleted, SizeBytes: 4}
		if err := s.recorder.store.SaveRecording(ctx, &rec); err != nil {
			t.Fatal(err)
		}
	}
	watchChecks := 0
	s.SetDVRWatched(func(dvr.Recording) (bool, time.Time) {
		watchChecks++
		cancel()
		return true, time.Time{}
	})
	if err := func() error { _, err := s.recorder.cleanStorage(ctx, 6); return err }(); !errors.Is(err, context.Canceled) || watchChecks != 1 {
		t.Fatalf("cleanup after cancellation: %v, checked %d recordings", err, watchChecks)
	}
}

func TestDVRConcurrentReclaimKeepsSecondOldRecording(t *testing.T) {
	t.Run("lease stays held", func(t *testing.T) { testDVRConcurrentCleanup(t, false, false, true) })
	t.Run("cleanup session drops", func(t *testing.T) { testDVRConcurrentCleanup(t, true, false, true) })
	t.Run("cleanup session drops while acknowledgement is pending", func(t *testing.T) {
		testDVRConcurrentCleanup(t, true, true, true)
	})
	t.Run("cleanup session drops before the unwatched pass", func(t *testing.T) {
		testDVRConcurrentCleanup(t, true, false, false)
	})
}

func testDVRConcurrentCleanup(t *testing.T, dropLease, pendingAck, watched bool) {
	raw := os.Getenv(store.TestPostgresEnv)
	if raw == "" {
		t.Skip("requires PostgreSQL")
	}
	mockDVRFreeSpace(t)
	ctx := t.Context()
	dir, now := t.TempDir(), time.Now()
	db := store.OpenTest(t)
	peerDB := dvrOutagePeerPool(t, db, raw)
	o := Options{DB: db, Clustered: func() bool { return true },
		DVR: func() DVRSettings { return DVRSettings{Dir: dir, MaxBytes: 100, Placed: true} }}
	a := testService(t, o)
	o.DB = peerDB
	b := testService(t, o)
	for i, id := range []string{"older-x", "older-y"} {
		path := filepath.Join(dir, id+".ts")
		if err := os.WriteFile(path, make([]byte, 10), 0o600); err != nil {
			t.Fatal(err)
		}
		rec := dvr.Recording{ID: id, Path: path, JobID: id, UserID: 1, Status: dvr.JobCompleted,
			SizeBytes: 10, Created: now.Add(time.Duration(i-2) * time.Hour)}
		if err := a.recorder.store.SaveRecording(ctx, &rec); err != nil {
			t.Fatal(err)
		}
	}
	type writer struct {
		r    *dvrRecorder
		file *os.File
		rec  dvr.Recording
		done func()
	}
	first := dvrProgress{bytes: 40, duration: time.Second,
		capture: dvr.CaptureProgress{End: now.Add(time.Second)}}
	next := first
	next.bytes += 2
	makeWriter := func(s *Service, id string) writer {
		t.Helper()
		job := dvr.Job{ID: id, UserID: 1, Programme: dvr.Programme{
			ID: id, ChannelID: "fixture", Title: "Programme", Start: now, End: now.Add(time.Minute),
		}}
		if err := s.recorder.store.InsertJob(ctx, &job); err != nil {
			t.Fatal(err)
		}
		r := &dvrRecorder{d: s.recorder, job: job}
		release := claimDVRFixture(t, r)
		rec, file, err := r.open(ctx)
		if err != nil || file == nil {
			t.Fatalf("open %s: %v", id, err)
		}
		t.Cleanup(func() { file.Close() })
		if _, err := r.writeProgress(ctx, file, &rec, first, 0, bytes.Repeat([]byte("x"), 40)); err != nil {
			t.Fatal(err)
		}
		return writer{r: r, file: file, rec: rec, done: release}
	}
	one, two := makeWriter(a, "writer-a"), makeWriter(b, "writer-b")
	defer one.done()
	defer two.done()
	if err := one.r.appendWithLease(ctx, one.file, &one.rec, first, next, nil, []byte("A|")); err != nil {
		t.Fatal(err)
	}
	if err := two.r.appendWithLease(ctx, two.file, &two.rec, first, next, nil, []byte("B|")); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"older-x", "older-y"} {
		if _, err := os.Stat(filepath.Join(dir, id+".ts")); err != nil {
			t.Fatalf("an append removed %s before cleanup: %v", id, err)
		}
	}
	watching, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	pause := sync.OnceFunc(func() {
		close(watching)
		<-resume
	})
	b.SetDVRWatched(func(rec dvr.Recording) (bool, time.Time) {
		if rec.ID == "older-x" {
			pause()
		}
		return watched, now
	})
	cleanCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- b.recorder.sweepStorage(cleanCtx) }()
	select {
	case <-watching:
	case err := <-done:
		t.Fatalf("peer never saw the old recordings: %v", err)
	case <-time.After(3 * time.Second):
		release()
		<-done
		t.Fatal("peer never reached the watched check")
	}
	if dropLease {
		var terminated bool
		if err := db.QueryRowContext(ctx, `SELECT pg_terminate_backend(pid)
FROM pg_locks WHERE locktype='advisory' AND granted AND objsubid=1
AND ((CAST(classid AS BIGINT)<<32)|CAST(objid AS BIGINT))=?`, store.LockHash(dvr.StorageCleanupLock)).Scan(&terminated); err != nil || !terminated {
			t.Fatalf("drop the peer cleanup connection: %v, %v", terminated, err)
		}
	}
	var errFirst error
	var ackDone chan error
	var acknowledge func()
	if pendingAck {
		unlock, acquired, err := store.TrySessionLock(cleanCtx, db, dvr.StorageCleanupLock)
		if err != nil || !acquired {
			t.Fatalf("peer cleanup lease: %v, %v", acquired, err)
		}
		defer unlock()
		old, err := a.recorder.store.Recording(cleanCtx, "older-x")
		if err != nil {
			t.Fatal(err)
		}
		unlinked, ack := make(chan struct{}), make(chan struct{})
		acknowledge = sync.OnceFunc(func() { close(ack) })
		defer acknowledge()
		ackDone = make(chan error, 1)
		go func() {
			_, err := a.recorder.store.DeleteRecordingFile(cleanCtx, old, false, nil, func() error {
				if err := os.Remove(old.Path); err != nil {
					return err
				}
				close(unlinked)
				<-ack
				return nil
			})
			ackDone <- err
		}()
		select {
		case <-unlinked:
		case err := <-ackDone:
			t.Fatalf("peer could not unlink the candidate: %v", err)
		case <-cleanCtx.Done():
			t.Fatal("peer did not finish unlinking the candidate")
		}
	} else {
		errFirst = a.recorder.sweepStorage(cleanCtx)
	}
	_, before := os.Stat(filepath.Join(dir, "older-x.ts"))
	release()
	errSecond := <-done
	if ackDone != nil {
		acknowledge()
		errFirst = <-ackDone
	}
	if errFirst != nil || errSecond != nil || (!dropLease && before != nil) || (dropLease && !os.IsNotExist(before)) {
		t.Fatalf("competing cleanup did not handle the lease: %v, %v, old recording %v", errFirst, errSecond, before)
	}
	for i, w := range []writer{one, two} {
		data, fileErr := os.ReadFile(w.rec.Path + dvrPartialSuffix)
		saved, dbErr := a.recorder.store.RecordingForJob(ctx, w.r.job.ID)
		if fileErr != nil || dbErr != nil || len(data) != 42 || data[40] != byte('A'+i) || saved.SizeBytes != 42 {
			t.Fatalf("writer %d: %q, checkpoint %d, errors %v and %v", i, data, saved.SizeBytes, fileErr, dbErr)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "older-x.ts")); !os.IsNotExist(err) {
		t.Errorf("the first old recording should make room for both appends: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "older-y.ts")); err != nil {
		t.Errorf("the other old recording was removed: %v", err)
	}
	if _, err := a.recorder.store.Recording(ctx, "older-y"); err != nil {
		t.Errorf("the other old recording's row was removed: %v", err)
	}
}

func TestDVRRecordNowWhileCleanupLeaseIsHeld(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("requires two PostgreSQL nodes")
	}
	mockDVRFreeSpace(t)
	const mib = 1 << 20
	for _, row := range []struct {
		name      string
		older     bool
		protected bool
	}{
		{name: "room starts at once"},
		{name: "short starts after six seconds", older: true},
		{name: "protected full stays refused", older: true, protected: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			db := store.OpenTest(t)
			peer := dvrOutagePeerPool(t, db, os.Getenv(store.TestPostgresEnv))
			dir := t.TempDir()
			owner := &core.User{ID: 1, IsOwner: true}
			var enabled atomic.Bool
			s := testService(t, Options{DB: db, WorkAllowed: enabled.Load, Clustered: func() bool { return true },
				DVR:       func() DVRSettings { return DVRSettings{Dir: dir, MaxBytes: 64 * mib, Placed: true} },
				InputUser: func(context.Context) (*core.User, error) { return owner, nil }})
			olderPath := filepath.Join(dir, "older.ts")
			if row.older {
				if err := os.WriteFile(olderPath, make([]byte, 24*mib), 0o600); err != nil {
					t.Fatal(err)
				}
				rec := dvr.Recording{ID: "older", JobID: "older", Path: olderPath, UserID: owner.ID,
					Status: dvr.JobCompleted, SizeBytes: 24 * mib, Protect: row.protected}
				if err := s.recorder.store.SaveRecording(ctx, &rec); err != nil {
					t.Fatal(err)
				}
			}
			channel, err := s.SaveChannel(ctx, Channel{ID: "record-now", Name: "Programme", Number: "1", Kind: "iptv",
				Enabled: true, StreamURL: "http://example.invalid/fixture"})
			if err != nil {
				t.Fatal(err)
			}
			unlock, acquired, err := store.TrySessionLock(ctx, peer, dvr.StorageCleanupLock)
			if err != nil || !acquired {
				t.Fatalf("peer cleanup lease: held %v, %v", acquired, err)
			}
			release := sync.OnceFunc(unlock)
			defer release()
			tuned := make(chan struct{}, 1)
			s.recorder.tune = func(ctx context.Context, _ *core.User, _ string, _ core.ClientCaps, _ string) (SessionInfo, error) {
				tuned <- struct{}{}
				<-ctx.Done()
				return SessionInfo{}, ctx.Err()
			}
			job, err := s.dvrScheduleOnce(ctx, owner, dvrJobRequest{ChannelID: channel.ID, Minutes: 1})
			if err != nil {
				t.Fatal(err)
			}
			enabled.Store(true)
			s.ReconcileEnabled()
			s.recorder.Wake()
			defer func() {
				enabled.Store(false)
				s.ReconcileEnabled()
			}()
			if row.older {
				wait := 6 * time.Second
				if row.protected {
					wait = time.Second
				}
				select {
				case <-tuned:
					t.Fatal("started before making room")
				case <-time.After(wait):
				}
				saved, err := s.recorder.store.Job(ctx, job.ID)
				if err != nil || !saved.Status.Pending() {
					t.Fatalf("job did not remain pending with the lease held: %s, %v", saved.Status, err)
				}
				release()
			}
			if row.protected {
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					saved, err := s.recorder.store.Job(ctx, job.ID)
					if err == nil && saved.Status == dvr.JobFailed && saved.Reason == "the recordings folder is full" {
						if _, err := os.Stat(olderPath); err != nil {
							t.Fatalf("protected film was removed: %v", err)
						}
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
				t.Fatal("the protected, full folder did not refuse Record Now after cleanup")
			}
			select {
			case <-tuned:
			case <-time.After(2 * time.Second):
				t.Fatal("Record Now waited for the scheduler tick")
			}
			if row.older {
				if _, err := os.Stat(olderPath); !os.IsNotExist(err) {
					t.Fatalf("Record Now did not reclaim before tuning: %v", err)
				}
			}
			if _, err := s.DVRCancelJob(ctx, owner, job.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDVRLostRemovalAcknowledgementKeepsSecondOldRecording(t *testing.T) {
	rawURL := os.Getenv(store.TestPostgresEnv)
	if rawURL == "" {
		t.Skip("requires PostgreSQL")
	}
	mockDVRFreeSpace(t)
	ctx := t.Context()
	var armed atomic.Bool
	_, proxy := newDVRDatabaseWire(t, rawURL, dvrReplyFault{armed: &armed, notice: "fixture removal acknowledgement"})
	db, err := store.OpenTestPostgres(ctx, proxy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	peer := dvrOutagePeerPool(t, db, rawURL)
	dir, now := t.TempDir(), time.Now()
	s := testService(t, Options{DB: db, Clustered: func() bool { return true },
		DVR: func() DVRSettings { return DVRSettings{Dir: dir, MaxBytes: 100, Placed: true} }})
	for i, id := range []string{"older-x", "older-y", "protected"} {
		rec := dvr.Recording{ID: id, Path: filepath.Join(dir, id+".ts"), JobID: id, UserID: 1,
			Status: dvr.JobCompleted, SizeBytes: 10, Created: now.Add(time.Duration(i-3) * time.Hour)}
		if id == "protected" {
			rec.Protect = true
			rec.SizeBytes = 84
		}
		if err := os.WriteFile(rec.Path, make([]byte, rec.SizeBytes), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := s.recorder.store.SaveRecording(ctx, &rec); err != nil {
			t.Fatal(err)
		}
	}
	_, err = peer.ExecContext(ctx, `
CREATE FUNCTION dvr_test_acknowledges_x() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE NOTICE 'fixture removal acknowledgement';
  RETURN OLD;
END; $$;
CREATE TRIGGER dvr_test_acknowledges_x AFTER DELETE ON livetv_dvr_removals
FOR EACH ROW WHEN (OLD.id = 'older-x') EXECUTE FUNCTION dvr_test_acknowledges_x();`)
	if err != nil {
		t.Fatal(err)
	}
	unlock, check, err := s.recorder.tryStorageCleanup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(unlock)
	defer release()
	armed.Store(true)
	_, err = s.recorder.cleanStorageHeld(ctx, 0, check)
	if !errors.Is(err, errDVRStorageBusy) || armed.Load() {
		t.Errorf("cleanup did not yield after the lost acknowledgement: %v, fault still armed %v", err, armed.Load())
	}
	if err := check.beforeDelete(ctx); err != nil {
		t.Errorf("the separate cleanup lease was lost too: %v", err)
	}
	var pending int
	if err := peer.QueryRowContext(ctx, "SELECT count(*) FROM livetv_dvr_removals WHERE id='older-x'").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("the acknowledgement did not commit: %d pending, %v", pending, err)
	}
	release()
	if err := s.recorder.sweepStorage(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "older-x.ts")); !os.IsNotExist(err) {
		t.Errorf("the first film was not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "older-y.ts")); err != nil {
		t.Errorf("the second film was removed: %v", err)
	}
	if _, err := s.recorder.store.Recording(ctx, "older-y"); err != nil {
		t.Errorf("the second film's row was removed: %v", err)
	}
	if count, err := s.recorder.store.RecordingFolderBytes(ctx); err != nil || count != 94 {
		t.Errorf("folder after the next pass: %d, %v", count, err)
	}
}
