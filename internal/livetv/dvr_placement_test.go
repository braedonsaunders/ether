package livetv

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func TestDVRFollowsOneLineViewer(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	p := newStrictProvider(t, stream, 1, http.StatusForbidden, 0)
	dir := t.TempDir()
	owner := &core.User{ID: 1, IsOwner: true, StreamLimit: 1}
	media.HTTPClient = p.Client()
	media.Clustered = func() bool { return true }
	media.Node = "gpu"
	media.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
	media.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
	worker := testService(t, media)
	if _, err := worker.ImportSource(t.Context(), Source{ID: "p", Name: "P", LoginPool: true, MaxConnections: 1, Playlist: p.list(), TuneGapSeconds: -1}); err != nil {
		t.Fatal(err)
	}
	media.DB = worker.o.DB
	media.Node = "public"
	var preferred string
	media.RecordingTarget = func(_ context.Context, channel string, _ RecorderPreference) string {
		if preferred == channel {
			return "gpu"
		}
		return ""
	}
	media.WakeRecording = func(context.Context, string, *sql.Tx) error { return nil }
	public := testService(t, media)
	ch := strictChannel(t, worker, "C1")
	info, err := worker.Tune(WithViewerRoute(t.Context(), ViewerRoute("gpu", "boot"), true, nil), owner, ch, strictCaps)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Stop(t.Context(), info.ID, owner)
	preferred = ch
	now := worker.o.Now()
	job := dvr.Job{ID: "job", UserID: owner.ID, Programme: dvr.Programme{ChannelID: ch, Start: now.Add(20 * time.Second), End: now.Add(time.Hour)}}
	if err := public.recorder.store.InsertJob(t.Context(), &job); err != nil {
		t.Fatal(err)
	}
	if wait := public.recorder.startDue(t.Context()); wait != 2*time.Second {
		t.Fatalf("wrong preference wait %v", wait)
	}
	if tag, _ := public.RecordingRoute(t.Context(), ch); tag != "" {
		t.Fatal("non-preferred worker claimed the job")
	}
	j, _, _, lease, err := worker.recorder.leaseJob(t.Context(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.recorder.store.ReleaseClaim(t.Context(), lease)
	if tag, _ := public.RecordingRoute(t.Context(), ch); tag != worker.RecorderTag() {
		t.Fatalf("worker not advertised after claim: %s", tag)
	}
	rec := &dvrRecorder{d: worker.recorder, job: j, userID: owner.ID, lease: lease}
	caps := dvrCaps
	caps.ClientID = "ether-dvr-job"
	here, err := worker.recorder.tune(context.WithValue(t.Context(), dvrTuneKey{}, rec), owner, ch, caps, caps.ClientID)
	if err != nil {
		t.Fatalf("recording could not join viewer: %v", err)
	}
	defer worker.Stop(t.Context(), here.ID, owner)
	rec.publishSession(here.ID)
	if !worker.RecordingReady(ch) || !worker.Running(info.ID) {
		t.Error("recording and viewer do not share the input")
	}
}

func TestDVRPreferenceExpires(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d := &dvrRuntime{s: &Service{o: Options{RecordingTarget: func(_ context.Context, _ string, preference RecorderPreference) string {
		if preference != PreferRecorderCard {
			return ""
		}
		return "gpu"
	}, WakeRecording: func(context.Context, string, *sql.Tx) error { return nil }}}}
	job := dvr.Job{ID: "job", Status: dvr.JobScheduled, Programme: dvr.Programme{Start: now.Add(time.Second), End: now.Add(time.Hour)}}
	if wait := d.giveRecorderTime(t.Context(), job, now); wait != time.Second {
		t.Errorf("last second: %v", wait)
	}
	if wait := d.giveRecorderTime(t.Context(), job, now.Add(time.Second)); wait > 0 {
		t.Error("waiting past start")
	}
	job.ID = "immediate"
	for second, want := range []time.Duration{2 * time.Second, time.Second, 0} {
		if wait := d.giveRecorderTime(t.Context(), job, job.Programme.Start.Add(time.Duration(second)*time.Second)); wait != want {
			t.Errorf("Record Now at +%ds: got %v, want %v", second, wait, want)
		}
	}
	job.ID = "late"
	if wait := d.giveRecorderTime(t.Context(), job, now.Add(time.Minute)); wait != 2*time.Second {
		t.Errorf("late scheduler missed the idle card: %v", wait)
	}
	job.ID = "another"
	job.Programme.Start = now.Add(25 * time.Second)
	if wait := d.giveRecorderTime(t.Context(), job, now); wait != 2*time.Second {
		t.Errorf("before start: %v", wait)
	}
	if wait := d.giveRecorderTime(t.Context(), job, now.Add(2*time.Second)); wait > 0 {
		t.Error("waiting again for a dead worker")
	}
	job.Status = dvr.JobRecording
	if wait := d.giveRecorderTime(t.Context(), job, now); wait > 0 {
		t.Error("resumed job held back")
	}
}

// A lone server can share the recording's input even in the gap between
// a successful tune and the recorder publishing its session ID.
func TestDVRViewerDuringStartup(t *testing.T) {
	media, stream := strictMedia(t)
	p := newStrictProvider(t, stream, 1, http.StatusForbidden, 0)
	dir := t.TempDir()
	owner := &core.User{ID: 1, IsOwner: true}
	media.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
	media.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
	s := strictService(t, media, p, 1, false)
	ch := strictChannel(t, s, "C1")
	rec := &dvrRecorder{d: s.recorder, job: dvr.Job{ID: "job", Programme: dvr.Programme{ChannelID: ch}}, userID: owner.ID}
	caps := dvrCaps
	caps.ClientID = "ether-dvr-job"
	here, err := s.recorder.tune(context.WithValue(t.Context(), dvrTuneKey{}, rec), owner, ch, caps, caps.ClientID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop(t.Context(), here.ID, owner)
	if s.RecordingReady(ch) {
		t.Fatal("recording already published")
	}
	info, err := s.Tune(t.Context(), owner, ch, strictCaps)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(t.Context(), info.ID, owner); err != nil {
		t.Fatal(err)
	}
	// A routed viewer arrives in that same gap. Publication, even
	// after the private admission budget, wakes it on the first press.
	synctest.Test(t, func(t *testing.T) {
		waited := make(chan error, 1)
		go func() { waited <- s.WaitForRecording(t.Context(), ch) }()
		synctest.Wait()
		select {
		case err := <-waited:
			t.Fatalf("answered before the recording started: %v", err)
		default:
		}
		time.Sleep(3 * time.Second)
		rec.publishSession(here.ID)
		if err := <-waited; err != nil {
			t.Fatal(err)
		}
	})
	routed, err := s.Tune(WithViewerRoute(t.Context(), ViewerRoute("gpu", "boot"), true, nil), owner, ch, strictCaps)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop(t.Context(), routed.ID, owner)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !s.Running(here.ID) || p.asked["/1.ts"] != 1 {
		t.Errorf("lost recording or opened a second input: %v", p.asked)
	}
}

func TestDVRWhereViewerWasSent(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	for _, name := range []string{"record now with idle card", "record now while watching", "slow preferred holds only line", "owner scheduler stays busy"} {
		t.Run(name, func(t *testing.T) {
			idle := name == "record now with idle card"
			immediate := idle || name == "record now while watching"
			busy := name == "owner scheduler stays busy"
			ctx := t.Context()
			p := newStrictProvider(t, stream, 1, http.StatusForbidden, 0)
			dir := t.TempDir()
			owner := &core.User{ID: 1, IsOwner: true, StreamLimit: 1}
			o := media
			o.HTTPClient = p.Client()
			o.Clustered = func() bool { return true }
			o.Node = "gpu"
			o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
			o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
			worker := testService(t, o)
			o.DB = worker.o.DB
			o.Node = "public"
			if idle {
				localDir := t.TempDir()
				o.DVR = func() DVRSettings { return DVRSettings{Dir: localDir} }
			}
			o.RecordingTarget = func(_ context.Context, _ string, preference RecorderPreference) string {
				if idle && preference != PreferRecorderCard {
					return ""
				}
				return "gpu"
			}
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			var wakes atomic.Int32
			o.WakeRecording = func(ctx context.Context, node string, tx *sql.Tx) error {
				wakes.Add(1)
				if tx == nil {
					if idle {
						release()
					}
					worker.WakeRecorder()
					return nil
				}
				var leases int
				if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM livetv_dvr_leases WHERE job_id='job'").Scan(&leases); err != nil || leases != 0 {
					t.Errorf("handoff before release: %d %v", leases, err)
				}
				return nil
			}
			public := testService(t, o)
			// Gate only the GPU recorder's first storage pass, outside DB work.
			// Its viewer, provider and service stay up throughout.
			ready, ready2 := make(chan struct{}), make(chan struct{})
			worker.SetDVRRecordingsChanged(sync.OnceFunc(func() { close(ready); <-gate }))
			public.SetDVRRecordingsChanged(sync.OnceFunc(func() { close(ready2) }))
			if _, err := worker.ImportSource(ctx, Source{ID: "p", Name: "P", LoginPool: true, MaxConnections: 1, Playlist: p.list(), TuneGapSeconds: -1}); err != nil {
				t.Fatal(err)
			}
			public.LineupWritten(ctx)
			for _, c := range []chan struct{}{ready, ready2} {
				select {
				case <-c:
				case <-time.After(8 * time.Second):
					t.Fatal("DVR loop not running")
				}
			}
			ch := strictChannel(t, worker, "C1")
			var viewerID string
			if !idle {
				info, err := worker.Tune(WithViewerRoute(ctx, ViewerRoute("gpu", "boot"), true, nil), owner, ch, strictCaps)
				if err != nil {
					t.Fatal(err)
				}
				viewerID = info.ID
				defer worker.Stop(ctx, info.ID, owner)
				if immediate {
					release()
				}
			}
			start := time.Now().Add(5 * time.Second)
			if immediate {
				start = time.Now().Add(-time.Second)
			}
			job := dvr.Job{ID: "job", UserID: owner.ID, Programme: dvr.Programme{ID: "fixture", Title: "Programme", ChannelID: ch, Start: start, End: start.Add(10 * time.Second)}}
			store := public.recorder.store
			if err := store.InsertJob(ctx, &job); err != nil {
				t.Fatal(err)
			}
			public.WakeRecorder()
			if !immediate && !busy {
				// Model PostgreSQL delivering the queued wake after commit.
				waitFor(t, "committed handoff", func() bool {
					if wakes.Load() < 2 {
						return false
					}
					jobs, err := store.DueJobs(ctx, time.Now().Add(dvrStartEarly), 1)
					return err == nil && len(jobs) == 1 && jobs[0].Reason == "no tuner became available"
				})
				release()
				worker.WakeRecorder()
			}
			waitFor(t, "recording finalized", func() bool {
				j, err := store.Job(ctx, job.ID)
				if err != nil {
					t.Fatal(err)
				}
				return j.Status.Final()
			})
			if !immediate && wakes.Load() < 2 {
				t.Fatal("no wake after releasing the lease")
			}
			if idle && wakes.Load() != 1 {
				t.Fatalf("Record Now sent %d wakes to the idle card", wakes.Load())
			}
			if !idle && !worker.Running(viewerID) {
				t.Fatal("running viewer lost")
			}
			if busy {
				j, err := store.Job(ctx, job.ID)
				if err != nil || j.Status != dvr.JobFailed || j.Reason != "no tuner became available" {
					t.Fatalf("busy scheduler: %s %q %v", j.Status, j.Reason, err)
				}
				return
			}
			recs, err := store.Recordings(ctx, owner.ID)
			if err != nil || len(recs) != 1 || recs[0].SizeBytes <= 0 {
				t.Fatalf("want one saved recording, got %v %v", recs, err)
			}
			if idle && !strings.HasPrefix(recs[0].Path, dir+string(os.PathSeparator)) {
				t.Fatalf("Record Now missed the idle card: %s", recs[0].Path)
			}
			st, err := os.Stat(recs[0].Path)
			if err != nil || st.Size() != recs[0].SizeBytes {
				t.Fatalf("file mismatch %v %v", st, err)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.total != 1 || p.no != 0 {
				t.Errorf("opens=%d refused=%d", p.total, p.no)
			}
		})
	}
}

func TestDVRHandoffRetries(t *testing.T) {
	mockDVRFreeSpace(t)
	for _, sent := range []bool{true, false} {
		name := "busy scheduler"
		if !sent {
			name = "failed wake"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			now, advance := dvrTestClock()
			dir := t.TempDir()
			s := testService(t, Options{Now: now, Clustered: func() bool { return true }, WorkAllowed: func() bool { return false },
				DVR:             func() DVRSettings { return DVRSettings{Dir: dir} },
				InputUser:       func(context.Context) (*core.User, error) { return &core.User{ID: 1, IsOwner: true}, nil },
				RecordingTarget: func(context.Context, string, RecorderPreference) string { return "peer" },
				WakeRecording: func(context.Context, string, *sql.Tx) error {
					if !sent {
						return errors.New("wake refused")
					}
					return nil
				},
			})
			d := s.recorder
			job := dvr.Job{ID: "retry", UserID: 1, Programme: dvr.Programme{ChannelID: "c", Start: now(), End: now().Add(90 * time.Second)}}
			if err := d.store.InsertJob(ctx, &job); err != nil {
				t.Fatal(err)
			}
			tunes := 0
			var first dvr.Lease
			d.tune = func(ctx context.Context, _ *core.User, _ string, _ core.ClientCaps, _ string) (SessionInfo, error) {
				r := recorderOf(ctx)
				r.waitFor = advance
				tunes++
				if tunes == 1 {
					first = r.lease
				}
				if !sent && (r.lease != first || d.store.WithLease(ctx, first, 0, nil) != nil) {
					t.Error("failed notification lost the original lease")
				}
				return SessionInfo{}, ErrProviderBusy
			}
			for _, seconds := range []int{2, 4, 8, 16, 30, 30} {
				d.startJob(ctx, job.ID)
				s.wg.Wait()
				if !sent {
					if tunes < 2 {
						t.Error("failed notification did not retry locally")
					}
					break
				}
				j, err := d.store.Job(ctx, job.ID)
				if err != nil || j.Reason != "no tuner became available" {
					t.Errorf("reason lost at release: %q %v", j.Reason, err)
				}
				want := time.Duration(seconds) * time.Second
				if got := d.giveRecorderTime(ctx, j, now()); got != want {
					t.Fatalf("delay after attempt %d: got %v want %v", tunes, got, want)
				}
				advance(ctx, want)
			}
			if sent {
				d.startJob(ctx, job.ID)
				s.wg.Wait()
			}
			got, err := d.store.Job(ctx, job.ID)
			if err != nil || got.Status != dvr.JobFailed || got.Reason != "no tuner became available" {
				t.Errorf("final job: %s %q %v", got.Status, got.Reason, err)
			}
		})
	}
}

// The second line has a viewer on a peer. One refused retune should
// still recover on the recorder's original lease.
func TestDVRRunningRecovery(t *testing.T) {
	o, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	ctx := t.Context()
	dir := t.TempDir()
	p := newStrictProvider(t, stream, 2, http.StatusForbidden, 0)
	o.HTTPClient = p.Client()
	o.Clustered = func() bool { return true }
	o.Node = "public"
	owner := &core.User{ID: 1, IsOwner: true}
	o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
	o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
	var peer *Service
	var interrupted atomic.Bool
	var wakes, retunes atomic.Int32
	o.RecordingTarget = func(ctx context.Context, ch string, preference RecorderPreference) string {
		if interrupted.Load() && preference != PreferRecorderCard && peer.KeepsLiveInput(ctx, ch) {
			return "gpu"
		}
		return ""
	}
	o.WakeRecording = func(context.Context, string, *sql.Tx) error { wakes.Add(1); return nil }
	s := testService(t, o)
	old := s.recorder.tune
	s.recorder.tune = func(ctx context.Context, u *core.User, id string, c core.ClientCaps, client string) (SessionInfo, error) {
		if interrupted.Load() && retunes.Add(1) == 1 {
			return SessionInfo{}, core.ErrStreamLimit
		}
		return old(ctx, u, id, c, client)
	}
	if _, err := s.ImportSource(ctx, Source{ID: "p", Name: "P", MaxConnections: 2, Playlist: p.list(), TuneGapSeconds: -1}); err != nil {
		t.Fatal(err)
	}
	ch := strictChannel(t, s, "C1")
	var job string
	written, session := recordsNow(t, s, "C1", func(id string) { job = id })
	o.Node = "gpu"
	o.DB = s.o.DB
	o.RecordingTarget = nil
	o.WakeRecording = nil
	peer = testService(t, o)
	info, err := peer.Tune(WithViewerRoute(ctx, ViewerRoute("gpu", "boot"), true, nil), owner, ch, strictCaps)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Stop(ctx, info.ID, owner)
	generation := func() string {
		var id string
		if err := o.DB.QueryRowContext(ctx, "SELECT generation FROM livetv_dvr_leases WHERE job_id=?", job).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first, before := generation(), written()
	interrupted.Store(true)
	if err := s.Stop(ctx, session(), owner); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "recording recovery", func() bool {
		return wakes.Load() != 0 || retunes.Load() > 1 && written() > before && s.RecordingReady(ch)
	})
	if wakes.Load() != 0 || generation() != first {
		t.Fatal("running job handed off after one failed retune")
	}
}

func TestDVRPersistentRetuneFailure(t *testing.T) {
	mockDVRFreeSpace(t)
	ctx := t.Context()
	now, advance := dvrTestClock()
	dir := t.TempDir()
	s := testService(t, Options{Now: now, Clustered: func() bool { return true }, WorkAllowed: func() bool { return false },
		DVR:       func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(context.Context) (*core.User, error) { return &core.User{ID: 1, IsOwner: true}, nil },
		RecordingTarget: func(_ context.Context, _ string, preference RecorderPreference) string {
			if preference != RequireRecorderChannel {
				t.Error("partial would go to a peer without the channel")
			}
			return "peer"
		},
		WakeRecording: func(context.Context, string, *sql.Tx) error { return nil },
	})
	d := s.recorder
	job := dvr.Job{ID: "resume", UserID: 1, Programme: dvr.Programme{ChannelID: "c", Start: now(), End: now().Add(time.Minute)}}
	if err := d.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: d, job: job}
	release := claimDVRFixture(t, r)
	partial, f, err := r.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const media = "previously recorded"
	if _, err := f.WriteString(media); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// A failed flush cannot publish a checkpoint or release ownership.
	if err := r.tryHandoff(ctx, f, partial, dvrProgress{bytes: int64(len(media))}, now().Add(-time.Minute)); err != nil || r.handedOff || d.store.WithLease(ctx, r.lease, 0, nil) != nil {
		t.Fatalf("handoff after failed sync: %v", err)
	}
	release()
	attempts := 0
	d.tune = func(ctx context.Context, _ *core.User, _ string, _ core.ClientCaps, _ string) (SessionInfo, error) {
		recorderOf(ctx).waitFor = advance
		attempts++
		return SessionInfo{}, core.ErrStreamLimit
	}
	d.startJob(ctx, job.ID)
	s.wg.Wait()
	// A stream-limit retry advances the fixture clock one second.
	if attempts != 11 {
		t.Errorf("retune attempts: %d", attempts)
	}
	got, err := d.store.RecordingForJob(ctx, job.ID)
	if err != nil || got.SizeBytes != int64(len(media)) || got.Capture == nil {
		t.Fatalf("handoff lost checkpoint: %v %v", got, err)
	}
	if _, err := d.store.ClaimLease(ctx, job.ID, "peer", time.Minute); err != nil {
		t.Fatal(err)
	}
}
