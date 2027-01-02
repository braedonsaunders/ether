package livetv

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDVRDatabaseFailsBeforeFirstPiece(t *testing.T) {
	rawURL := os.Getenv(store.TestPostgresEnv)
	if rawURL == "" {
		t.Skip("requires PostgreSQL")
	}
	mockDVRFreeSpace(t)
	wire, proxyURL := newDVRDatabaseWire(t, rawURL)
	ctx := t.Context()
	db, err := store.OpenTestPostgres(ctx, proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, `
CREATE SEQUENCE dvr_tune_fault;
CREATE FUNCTION dvr_test_tune_failure() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF (SELECT is_called FROM dvr_tune_fault) AND nextval('dvr_tune_fault') = 2 THEN
    PERFORM pg_sleep(3);
    RAISE EXCEPTION USING ERRCODE='57P03', MESSAGE='temporary restart after tune';
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER dvr_test_tune_failure BEFORE UPDATE ON livetv_dvr_jobs
FOR EACH ROW WHEN (NEW.status = 'recording') EXECUTE FUNCTION dvr_test_tune_failure();`)
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range []struct {
		name      string
		clustered bool
		outage    time.Duration
	}{
		{name: "standalone statement refusal"},
		{name: "cluster statement refusal", clustered: true},
		{name: "connection refusal for three seconds", outage: 3 * time.Second},
		{name: "connection refusal for twenty seconds", outage: 20 * time.Second},
	} {
		t.Run(row.name, func(t *testing.T) {
			clustered := row.clustered
			now, advance := dvrTestClock()
			dir := t.TempDir()
			viewer := &core.User{ID: 1, IsOwner: true}
			opts := Options{DB: db, Now: now, WorkAllowed: func() bool { return false }, Clustered: func() bool { return clustered },
				DVR: func() DVRSettings { return DVRSettings{Dir: dir, Placed: clustered} }, InputUser: func(context.Context) (*core.User, error) { return viewer, nil }}
			first := testService(t, opts)
			next := first
			if clustered {
				next = testService(t, opts)
			}
			id := fmt.Sprintf("start-outage-%d", i)
			channel, err := first.SaveChannel(ctx, Channel{ID: id, Name: id, Number: "1", Enabled: true,
				Kind: "iptv", StreamURL: "http://example.invalid/fixture"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "SELECT setval('dvr_tune_fault',1,false)"); err != nil {
				t.Fatal(err)
			}
			start := now()
			job := dvr.Job{ID: id, UserID: viewer.ID, Programme: dvr.Programme{
				ID: id, ChannelID: channel.ID, Title: id, Start: start, End: start.Add(6 * time.Second),
			}}
			if err := first.recorder.store.InsertJob(ctx, &job); err != nil {
				t.Fatal(err)
			}
			var tunes atomic.Int32
			restored, retuned := make(chan time.Time, 1), make(chan time.Time, 1)
			var resume *time.Timer
			defer func() {
				if resume != nil {
					resume.Stop()
				}
				wire.switchTo("")
			}()
			tune := func(s *Service) {
				s.recorder.tune = func(ctx context.Context, _ *core.User, _ string, caps core.ClientCaps, _ string) (SessionInfo, error) {
					s.recorder.mu.Lock()
					s.recorder.active[job.ID].waitFor = advance
					s.recorder.mu.Unlock()
					if tunes.Add(1) == 1 {
						if row.outage != 0 {
							wire.switchTo("refused")
							resume = time.AfterFunc(row.outage, func() {
								wire.switchTo("")
								restored <- time.Now()
							})
						} else if _, err := db.ExecContext(ctx, "SELECT setval('dvr_tune_fault',1,true)"); err != nil {
							return SessionInfo{}, err
						}
					} else {
						retuned <- time.Now()
					}
					tl := newOwnedTimeline("dvr first-piece fixture", s.logger(), now, 0, nil)
					tl.target, tl.lastPDT = 2*time.Second, start
					for n := range 3 {
						tl.publishLocked(&ownedSegment{data: []byte(fmt.Sprintf("piece-%d|", n)), dur: 2 * time.Second, ext: "ts"},
							start.Add(time.Duration(n+1)*2*time.Second))
					}
					ss := &session{info: SessionInfo{ID: id, Channel: channel, UserID: viewer.ID, StartedAt: now()},
						ctx: ctx, user: *viewer, caps: caps, ready: true, last: now(), owned: &ownedLease{tl: tl, release: func() {}}}
					s.mu.Lock()
					s.sessions[id] = ss
					s.mu.Unlock()
					return ss.info, nil
				}
			}
			tune(first)
			if next != first {
				tune(next)
			}
			run := func(s *Service) {
				t.Helper()
				s.recorder.startJob(t.Context(), job.ID)
				for deadline := time.Now().Add(row.outage + 6*time.Second); ; {
					s.recorder.mu.Lock()
					running := s.recorder.active[job.ID] != nil
					s.recorder.mu.Unlock()
					if !running {
						return
					}
					if time.Now().After(deadline) {
						t.Fatal("DVR attempt did not return")
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			run(first)
			if row.outage != 0 {
				select {
				case <-first.recorder.wake:
				default:
					t.Error("releasing the old claim did not wake the recorder")
				}
			}
			run(next)
			if row.outage != 0 {
				select {
				case at := <-retuned:
					delay := at.Sub(<-restored)
					if delay > 5*time.Second {
						t.Errorf("database was back for %s before retune", delay)
					}
					t.Logf("retuned %s after reconnect, all six seconds of source still available", delay)
				default:
					t.Error("old claim blocked the next tune")
				}
			}
			rec, err := first.recorder.store.RecordingForJob(ctx, job.ID)
			if err != nil {
				t.Fatalf("recording never began again after the database returned: %v", err)
			}
			data, err := os.ReadFile(rec.Path)
			if err != nil || rec.Status != dvr.JobCompleted || string(data) != "piece-0|piece-1|piece-2|" || tunes.Load() != 2 {
				t.Fatalf("after the database returned: %s, %q, %d tunes, err %v", rec.Status, data, tunes.Load(), err)
			}
		})
	}
}
