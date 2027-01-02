package livetv

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/store"
)

// recordingServer is one server of a cluster that records into a shared folder by the
// short lease.
func recordingServer(t *testing.T, db *sql.DB, node, dir string, o Options) *Service {
	return laterRecordingServer(t, db, node, dir, o, 0)
}

// laterRecordingServer has its streams stamped later by that much, earlier if negative: a
// test lets a lease run out at once, and the pictures of the server before and after it are
// as far apart as the wait would have put them.
func laterRecordingServer(t *testing.T, db *sql.DB, node, dir string, o Options, later time.Duration) *Service {
	t.Helper()
	owner := &core.User{ID: 1, IsOwner: true}
	o.DB, o.Node = db, node
	o.Clustered = func() bool { return true }
	o.Alone = func() bool { return false }
	o.Transferable = func() bool { return true }
	if o.ShortRecordings == nil {
		o.ShortRecordings = func() bool { return true }
	}
	o.WorkAllowed = func() bool { return false } // the test runs the scheduler itself
	o.DVR = func() DVRSettings { return DVRSettings{Dir: dir, Placed: true, PeerFiles: true} }
	o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
	s := testService(t, o)
	s.recorder.tune = func(ctx context.Context, _ *core.User, channel string, _ core.ClientCaps, _ string) (SessionInfo, error) {
		id := node + "-recording"
		ss := &session{info: SessionInfo{ID: id, UserID: owner.ID, Channel: Channel{ID: channel}}, user: *owner, ready: true}
		ss.ctx, ss.cancel = context.WithCancel(s.serviceContext())
		dec := core.Decision{Container: "mpegts"}
		producer := s.newRelayProducer(ss, core.MediaInfo{}, core.ClientCaps{}, dec, relaySegment)
		producer.tl.now = func() time.Time { return time.Now().Add(later) }
		if err := producer.adopt("relay-fixture", &growingLiveRelay{}, func() {}, core.MediaInfo{}, dec, relaySegment, true); err != nil {
			return SessionInfo{}, err
		}
		ss.owned = s.runRelay(ss, producer)
		t.Cleanup(ss.owned.close)
		if err := s.awaitOwnedStart(ctx, ss); err != nil {
			return SessionInfo{}, err
		}
		s.mu.Lock()
		s.sessions[id] = ss
		s.mu.Unlock()
		return ss.info, nil
	}
	return s
}

func runningJob(t *testing.T, s *Service, c Channel) dvr.Job {
	t.Helper()
	now := time.Now()
	job := dvr.Job{ID: "kept", UserID: 1, Programme: dvr.Programme{ID: "kept", ChannelID: c.ID, Start: now.Add(-time.Minute), End: now.Add(time.Hour), Title: "Evening News"}}
	if err := s.recorder.store.InsertJob(t.Context(), &job); err != nil {
		t.Fatal(err)
	}
	return job
}

func recorded(t *testing.T, s *Service, job string) (dvr.Recording, []byte) {
	t.Helper()
	rec, err := s.recorder.store.RecordingForJob(t.Context(), job)
	if errors.Is(err, core.ErrNotFound) {
		return dvr.Recording{}, nil
	}
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(rec.Path + dvrPartialSuffix)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return rec, data
}

// killRecorder ends a recording as its server's death does: nothing more is read or
// written and nothing is given back.
func killRecorder(t *testing.T, s *Service, job string) {
	t.Helper()
	s.recorder.mu.Lock()
	r := s.recorder.active[job]
	s.recorder.mu.Unlock()
	if r == nil || r.hold == nil {
		t.Fatal("no recording holds its job here")
	}
	s.dropJob(r.hold)
	r.jobLost()
	waitFor(t, "the recorder to be gone", func() bool {
		s.recorder.mu.Lock()
		defer s.recorder.mu.Unlock()
		return s.recorder.active[job] == nil
	})
}

// ago is how long the job's lease has run out, as if that long had passed.
func ago(t *testing.T, db *sql.DB, job string, d time.Duration) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), "UPDATE livetv_dvr_leases SET until_ms="+store.ClockMillisSQL(store.DialectOf(db))+"-? WHERE job_id=?", d.Milliseconds(), job); err != nil {
		t.Fatal(err)
	}
}

func leaseLeft(t *testing.T, db *sql.DB, job string) time.Duration {
	t.Helper()
	var ms int64
	if err := db.QueryRowContext(t.Context(), "SELECT until_ms-"+store.ClockMillisSQL(store.DialectOf(db))+" FROM livetv_dvr_leases WHERE job_id=?", job).Scan(&ms); err != nil {
		t.Fatal(err)
	}
	return time.Duration(ms) * time.Millisecond
}

func TestAKilledRecordingIsCarriedOver(t *testing.T) {
	mockDVRFreeSpace(t)
	db, dir := store.OpenTest(t), t.TempDir()
	a := laterRecordingServer(t, db, "a", dir, Options{}, -2*shortPlaceFor)
	c, err := a.SaveChannel(t.Context(), Channel{Name: "News", Number: "1", Kind: "iptv", Enabled: true, StreamURL: "http://example.invalid/live.ts"})
	if err != nil {
		t.Fatal(err)
	}
	b := recordingServer(t, db, "b", dir, Options{}) // it reads the line-up that is there
	job := runningJob(t, a, c)
	a.recorder.startDue(t.Context())
	waitFor(t, "the first pictures", func() bool {
		_, data := recorded(t, a, job.ID)
		return len(data) > 0
	})
	if left := leaseLeft(t, db, job.ID); left > shortPlaceFor {
		t.Fatalf("the job is kept for %v, so long after its server is gone", left)
	}
	killRecorder(t, a, job.ID)
	first, before := recorded(t, a, job.ID)
	before = before[:first.SizeBytes]

	// While the lease lasts nobody claims the job; the scheduler looks every second.
	if next := b.recorder.startDue(t.Context()); next != shortRenewEvery {
		t.Errorf("another server records and its job is looked at again after %v", next)
	}
	if _, running := b.ActiveWork(); running != 0 {
		t.Fatal("claimed a job that is still held")
	}
	ago(t, db, job.ID, time.Millisecond)
	b.recorder.startDue(t.Context())
	waitFor(t, "the other server to record on", func() bool {
		_, data := recorded(t, b, job.ID)
		return len(data) > len(before)
	})
	second, data := recorded(t, b, job.ID)
	if second.ID != first.ID || !bytes.HasPrefix(data, before) {
		t.Fatalf("not the same recording carried on: %s then %s", first.ID, second.ID)
	}
	b.recorder.stop(job.ID)
	waitFor(t, "the recording to be finished", func() bool {
		j, err := b.recorder.store.Job(t.Context(), job.ID)
		return err == nil && j.Status.Final()
	})
}

// A server that stops gives its recording back at once: nobody waits for the lease.
func TestARecordingOfAStoppedServerIsGivenBack(t *testing.T) {
	mockDVRFreeSpace(t)
	db, dir := store.OpenTest(t), t.TempDir()
	a := recordingServer(t, db, "a", dir, Options{})
	c, err := a.SaveChannel(t.Context(), Channel{Name: "News", Number: "1", Kind: "iptv", Enabled: true, StreamURL: "http://example.invalid/live.ts"})
	if err != nil {
		t.Fatal(err)
	}
	job := runningJob(t, a, c)
	a.recorder.startDue(t.Context())
	waitFor(t, "the first pictures", func() bool {
		_, data := recorded(t, a, job.ID)
		return len(data) > 0
	})
	a.Close()
	var leases int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM livetv_dvr_leases WHERE job_id=?", job.ID).Scan(&leases); err != nil || leases != 0 {
		t.Errorf("the job is still held: %d %v", leases, err)
	}
}

// stalledFile is a recording on a disk that does not answer until it is let.
type stalledFile struct {
	dvrAppendFile
	began, let chan struct{}
	written    int
}

func (f *stalledFile) Write(p []byte) (int, error) {
	if f.written == 0 {
		close(f.began)
		<-f.let
	}
	f.written += len(p)
	return len(p), nil
}

// A disk that stands still, as a sleeping or a network disk does, costs no recording: the
// job is renewed while the write stands, and no other server gets it meanwhile.
func TestARecordingOnAStalledDiskIsKept(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("requires PostgreSQL: SQLite lets nothing be written beside a transaction")
	}
	for _, at := range []string{"writing a piece", "opening the file"} {
		t.Run(at, func(t *testing.T) {
			db, dir := store.OpenTest(t), t.TempDir()
			a, b := recordingServer(t, db, "a", dir, Options{}), recordingServer(t, db, "b", dir, Options{})
			c, err := a.SaveChannel(t.Context(), Channel{Name: "News", Number: "1", Kind: "iptv", Enabled: true, StreamURL: "http://example.invalid/live.ts"})
			if err != nil {
				t.Fatal(err)
			}
			job := runningJob(t, a, c)
			r := &dvrRecorder{d: a.recorder, job: job}
			claimed := time.Now()
			_, _, _, r.lease, err = a.recorder.leaseJobFor(t.Context(), job.ID, a.jobSpan())
			if err != nil {
				t.Fatal(err)
			}
			a.recorder.holdJob(r, r.lease, c.ID, claimed, a.jobSpan())
			defer a.dropJob(r.hold)
			viewer := &session{info: SessionInfo{ID: "viewer", Channel: Channel{ID: c.ID}}}
			viewer.ctx, viewer.cancel = context.WithCancel(context.Background())
			a.mu.Lock()
			a.sessions[viewer.info.ID] = viewer
			a.mu.Unlock()

			disk := &stalledFile{began: make(chan struct{}), let: make(chan struct{})}
			wrote := make(chan error, 1)
			go func() {
				if at == "opening the file" {
					wrote <- r.leased(t.Context(), a.recorder.store.WithLease, func(dvr.LeaseTx) error {
						_, err := disk.Write(nil)
						return err
					})
					return
				}
				rec := dvr.Recording{ID: "rec", JobID: job.ID, UserID: 1, Path: filepath.Join(dir, "news.ts"), Programme: job.Programme, Status: dvr.JobRecording}
				_, err := r.writeProgress(t.Context(), disk, &rec, dvrProgress{bytes: 10}, 0, []byte("first"), []byte("then!"))
				wrote <- err
			}()
			release := sync.OnceFunc(func() { close(disk.let) })
			defer release() // a failure must not leave the write standing
			<-disk.began

			until := func() (ms int64) {
				if err := db.QueryRowContext(t.Context(), "SELECT until_ms FROM livetv_dvr_leases WHERE job_id=?", job.ID).Scan(&ms); err != nil {
					t.Fatal(err)
				}
				return ms
			}
			before, guard := until(), r.hold.guard.Load().until
			a.renewNow(t.Context())
			if until() <= before || !r.hold.guard.Load().until.After(guard) {
				t.Fatal("the job was not renewed while the disk stood")
			}
			// As if nothing had renewed it either: the claim waits for the write.
			ago(t, db, job.ID, time.Millisecond)
			claim := make(chan error, 1)
			go func() {
				_, err := b.recorder.store.ClaimLease(t.Context(), job.ID, b.recorder.holder, shortPlaceFor)
				claim <- err
			}()
			waitFor(t, "the other server's claim to wait", func() bool {
				select {
				case err := <-claim:
					t.Fatal("claimed during a write:", err)
				default:
				}
				var waiting int
				err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database())").Scan(&waiting)
				return err == nil && waiting > 0
			})
			release()
			if err := <-wrote; err != nil {
				t.Error("the write that stood:", err)
			}
			if err := <-claim; !errors.Is(err, dvr.ErrLeaseLost) {
				t.Error("claimed from a server that had only waited for its disk:", err)
			}
			a.mu.Lock()
			_, watching := a.sessions[viewer.info.ID]
			a.mu.Unlock()
			if r.lost.Load() || !watching || r.checkFileLease() != nil {
				t.Error("the attempt did not live through it", r.lost.Load(), watching)
			}
		})
	}
}

// onWarning tells when a warning with these words is logged.
type onWarning struct {
	slog.Handler
	words string
	seen  *atomic.Bool
}

func (h onWarning) Enabled(context.Context, slog.Level) bool { return true }
func (h onWarning) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h onWarning) WithGroup(string) slog.Handler            { return h }
func (h onWarning) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, h.words) {
		h.seen.Store(true)
	}
	return nil
}

// What a recording can't hold while the database is away it says, and is not complete.
func TestARecordingSaysWhatItCouldNotHold(t *testing.T) {
	mockDVRFreeSpace(t)
	db, dir := store.OpenTest(t), t.TempDir()
	away := store.NewAvailability(nil)
	var full atomic.Bool
	a := recordingServer(t, db, "a", dir, Options{Database: away, Logger: slog.New(onWarning{Handler: slog.DiscardHandler, words: "cannot hold more", seen: &full})})
	a.recorder.bufferLimit = 1
	c, err := a.SaveChannel(t.Context(), Channel{Name: "News", Number: "1", Kind: "iptv", Enabled: true, StreamURL: "http://example.invalid/live.ts"})
	if err != nil {
		t.Fatal(err)
	}
	job := runningJob(t, a, c)
	a.recorder.startDue(t.Context())
	waitFor(t, "the first pictures", func() bool {
		_, data := recorded(t, a, job.ID)
		return len(data) > 0
	})
	away.Fail(errors.New("gone"))
	waitFor(t, "more than can be held", full.Load)
	away.OK()
	a.recorder.stop(job.ID)
	waitFor(t, "the recording to be finished", func() bool {
		j, err := a.recorder.store.Job(t.Context(), job.ID)
		return err == nil && j.Status.Final()
	})
	if j, err := a.recorder.store.Job(t.Context(), job.ID); err != nil || j.Status != dvr.JobPartial || j.Reason != dvrAwayTooLong {
		t.Errorf("finished as %s %q, %v", j.Status, j.Reason, err)
	}
}

// Without the database nobody can say again that its owner may record. For as long as the
// job is held that ends nothing; without the job the last yes counts for a while only.
func TestARecordingReadsOnWhileItsJobIsHeld(t *testing.T) {
	now, advance := dvrTestClock()
	away := store.NewAvailability(now)
	s := recordingServer(t, store.OpenTest(t), "a", t.TempDir(), Options{Now: now, Database: away})
	reads := func(r *dvrRecorder) error {
		_, err := r.call(t.Context(), "recording", "/piece", func(w http.ResponseWriter, q *http.Request) {
			if err := mediacheck.Check(q.Context(), "may record", func(context.Context) error {
				if away.Down() {
					return sql.ErrConnDone
				}
				return nil
			}); err != nil {
				http.Error(w, "refused", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte("piece"))
		})
		return err
	}
	job := &loginLease{}
	job.guard.Store(&lineGuard{time.Now().Add(time.Hour)})
	held, other := &dvrRecorder{d: s.recorder, hold: job}, &dvrRecorder{d: s.recorder}
	for _, r := range []*dvrRecorder{held, other} {
		if err := reads(r); err != nil {
			t.Fatal(err)
		}
	}
	away.Fail(sql.ErrConnDone)
	advance(t.Context(), LoginPlaceFor+time.Second)
	if err := reads(held); err != nil {
		t.Errorf("the job is held, and its recording was refused: %v", err)
	}
	if reads(other) == nil {
		t.Error("nothing says any more that this recording is its own")
	}
}

// The lease of a job is 6 s and its guard 4: a server that can't tell whether the job is
// still its own has stopped writing, and reading, before anybody can claim it.
func TestARecordingStopsBeforeItsJobCanBeClaimed(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("virtual clock uses the in-memory database")
	}
	for _, promised := range []bool{false, true} {
		t.Run(map[bool]string{false: "cut off", true: "promised by the others"}[promised], func(t *testing.T) {
			db := store.OpenTest(t)
			synctest.Test(t, func(t *testing.T) {
				var o Options
				if promised {
					o.AskRenewal = func(_ context.Context, holders []string, _ time.Duration) ([]string, time.Duration) {
						return holders, 0
					}
				}
				s := recordingServer(t, db, "a", t.TempDir(), o)
				defer s.Close()
				c, err := s.SaveChannel(t.Context(), Channel{Name: "News", Number: "1", Kind: "iptv", Enabled: true, StreamURL: "http://example.invalid/live.ts"})
				if err != nil {
					t.Fatal(err)
				}
				job := runningJob(t, s, c)
				r := &dvrRecorder{d: s.recorder, job: job}
				claimed := time.Now()
				_, _, _, r.lease, err = s.recorder.leaseJobFor(t.Context(), job.ID, s.jobSpan())
				if err != nil {
					t.Fatal(err)
				}
				recording, cancel := context.WithCancel(t.Context())
				defer cancel()
				r.cancel = cancel
				s.recorder.holdJob(r, r.lease, c.ID, claimed, s.jobSpan())
				viewer := &session{info: SessionInfo{ID: "viewer", Channel: Channel{ID: c.ID}}}
				viewer.ctx, viewer.cancel = context.WithCancel(context.Background())
				s.mu.Lock()
				s.sessions[viewer.info.ID] = viewer
				s.mu.Unlock()
				defer s.dropJob(r.hold)

				slow := sql.OpenDB(slowDB{db, time.Hour})
				defer slow.Close()
				s.loginPool.mu.Lock()
				whole := s.o.DB
				s.o.DB = slow
				s.loginPool.mu.Unlock()
				defer func() {
					s.loginPool.mu.Lock()
					s.o.DB = whole
					s.loginPool.mu.Unlock()
				}()

				time.Sleep(shortPlaceFor - placeGuardMargin - 100*time.Millisecond)
				synctest.Wait()
				if err := r.checkFileLease(); err != nil || recording.Err() != nil {
					t.Fatal("stopped before the guard", err)
				}
				time.Sleep(200 * time.Millisecond)
				synctest.Wait()
				if promised {
					time.Sleep(time.Minute)
					synctest.Wait()
					if err := r.checkFileLease(); err != nil || recording.Err() != nil {
						t.Fatal("stopped a recording that the others promise", err)
					}
					// The database is back, and the lease ran out in it meanwhile.
					ago(t, db, job.ID, time.Minute)
					if err := r.leased(t.Context(), s.recorder.store.WithLease, nil); err != nil {
						t.Error("what was held is refused:", err)
					}
					return
				}
				if err := r.checkFileLease(); !errors.Is(err, dvr.ErrLeaseLost) || recording.Err() == nil {
					t.Error("still recording past the guard", err)
				}
				s.mu.Lock()
				_, watching := s.sessions[viewer.info.ID]
				s.mu.Unlock()
				if watching {
					t.Error("a viewer still reads the recording's input past the guard")
				}
			})
		})
	}
}

func TestARecordingIsShortOnlyWhereEveryServerCanKeepIt(t *testing.T) {
	var able atomic.Bool
	s := recordingServer(t, store.OpenTest(t), "a", t.TempDir(), Options{ShortRecordings: able.Load})
	recording := context.WithValue(t.Context(), dvrTuneKey{}, &dvrRecorder{d: s.recorder})
	if job, line := s.jobSpan(), s.placeSpan(recording); job != dvrLeaseFor || line != LoginPlaceFor {
		t.Errorf("with a server that can't: job %v, its line %v", job, line)
	}
	able.Store(true)
	if job, line := s.jobSpan(), s.placeSpan(recording); job != shortPlaceFor || line != shortPlaceFor {
		t.Errorf("where all can: job %v, its line %v", job, line)
	}

	// The place a recording takes on a source's only sign-in is kept no longer, and
	// a renewal writes it no longer either.
	only := authEntry{exists: true, limit: 2}
	for name, short := range map[string]bool{"with a server that can't": false, "where all can": true} {
		able.Store(short)
		l, err := s.leaseLoginFor(recording, only, "one", "http://example.invalid/live.ts", nil, name)
		if err != nil || l == nil {
			t.Fatalf("%s: no place: %v", name, err)
		}
		kept := func(when string) {
			t.Helper()
			left, err := s.PlaceLeft(t.Context(), l.holder)
			if err != nil || left <= 0 || (left <= shortPlaceFor) != short {
				t.Errorf("%s, %s: kept for %v, %v", name, when, left, err)
			}
		}
		kept("claimed")
		s.renewNow(t.Context())
		kept("renewed")
		s.releaseLogin(l)
	}
}

func TestARunningRecordingKeepsItsLineWhileItIsCarriedOver(t *testing.T) {
	mockDVRFreeSpace(t)
	db, dir := store.OpenTest(t), t.TempDir()
	a, b := recordingServer(t, db, "a", dir, Options{}), recordingServer(t, db, "b", dir, Options{})
	c, err := a.SaveChannel(t.Context(), Channel{Name: "News", Number: "1", Kind: "iptv", Enabled: true, SourceID: "one", StreamURL: "http://example.invalid/live.ts"})
	if err != nil {
		t.Fatal(err)
	}
	b.setSourceEntry("one", authEntry{limit: 1, at: time.Now()})
	job := runningJob(t, a, c)
	a.recorder.startDue(t.Context())
	waitFor(t, "the first pictures", func() bool {
		_, data := recorded(t, a, job.ID)
		return len(data) > 0
	})
	killRecorder(t, a, job.ID)

	press := func(ctx context.Context) error {
		return b.withProviderCapacity(ctx, c, StreamSource{}, func(context.Context) error { return nil })
	}
	refused := func(when string) {
		t.Helper()
		var holds *core.RecordingHoldsError
		if err := press(t.Context()); !errors.As(err, &holds) || holds.Holds != core.RecordingLine {
			t.Errorf("%s a viewer gets the recording's only line: %v", when, err)
		}
	}
	ago(t, db, job.ID, time.Second)
	refused("after its server is gone")
	if err := press(context.WithValue(t.Context(), dvrTuneKey{}, &dvrRecorder{d: b.recorder})); err != nil {
		t.Error("the recording's own claim is refused:", err)
	}
	ago(t, db, job.ID, unclaimedLapse+time.Second)
	if err := press(t.Context()); err != nil {
		t.Error("the line stays blocked though nobody claims the recording:", err)
	}

	// Claimed, and the provider doesn't give the line yet.
	ago(t, db, job.ID, time.Second)
	b.recorder.tune = func(context.Context, *core.User, string, core.ClientCaps, string) (SessionInfo, error) {
		return SessionInfo{}, ErrProviderBusy
	}
	b.recorder.startDue(t.Context())
	waitFor(t, "the recording to wait for its line", func() bool {
		j, err := b.recorder.store.Job(t.Context(), job.ID)
		return err == nil && j.Status == dvr.JobConflict
	})
	refused("while it waits for the provider")
	b.recorder.stop(job.ID)
}

// A server that is asked and still has the job keeps it, as with a line.
func TestAJobIsNotClaimedFromAServerThatStillHasIt(t *testing.T) {
	db, dir := store.OpenTest(t), t.TempDir()
	a := recordingServer(t, db, "a", dir, Options{})
	b := recordingServer(t, db, "b", dir, Options{AskPlaces: func(_ context.Context, node string, holders []string) []string {
		if node != "a" {
			return nil
		}
		return a.ShownPlaces(holders)
	}})
	c, err := a.SaveChannel(t.Context(), Channel{Name: "News", Number: "1", Kind: "iptv", Enabled: true, StreamURL: "http://example.invalid/live.ts"})
	if err != nil {
		t.Fatal(err)
	}
	job := runningJob(t, a, c)
	r := &dvrRecorder{d: a.recorder, job: job}
	claimed := time.Now()
	_, _, _, r.lease, err = a.recorder.leaseJobFor(t.Context(), job.ID, a.jobSpan())
	if err != nil {
		t.Fatal(err)
	}
	a.recorder.holdJob(r, r.lease, c.ID, claimed, a.jobSpan())
	defer a.dropJob(r.hold)
	ago(t, db, job.ID, time.Millisecond)
	b.recorder.startDue(t.Context())
	if _, running := b.ActiveWork(); running != 0 || leaseLeft(t, db, job.ID) <= 0 {
		t.Error("claimed a job that its server still shows")
	}
}
