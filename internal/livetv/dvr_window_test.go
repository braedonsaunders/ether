package livetv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func TestDVRRecorderTakesLastPieceAfterWindow(t *testing.T) {
	mockDVRFreeSpace(t)
	for i := range 10 {
		t.Run(fmt.Sprintf("late-%d", i), func(t *testing.T) {
			delay := time.Duration(200+i*180) * time.Millisecond
			rec, data, _ := recordDVRWindow(t, 2*time.Second, delay, "")
			if rec.Status != dvr.JobCompleted || rec.DurationMS != 6000 || data != "piece-0|piece-1|piece-2|" {
				t.Fatalf("recording closed before its last piece: %s, %d ms, %q", rec.Status, rec.DurationMS, data)
			}
		})
	}
	t.Run("rounding", func(t *testing.T) {
		rec, data, ended := recordDVRWindow(t, 2*time.Second-time.Millisecond, 8*time.Second, "")
		if rec.Status != dvr.JobCompleted || data != "piece-0|piece-1|" || ended > 4*time.Second {
			t.Fatalf("one piece and rounding: %s, %q, waited %s past the window", rec.Status, data, ended)
		}
	})
}

func TestDVRRecorderYieldsLastPieceWait(t *testing.T) {
	mockDVRFreeSpace(t)
	for _, contender := range []string{"recording", "viewer", "stop"} {
		t.Run(contender, func(t *testing.T) {
			rec, data, started := recordDVRWindow(t, 2*time.Second, 2*time.Second, contender)
			if rec.Status != dvr.JobCompleted || data != "piece-0|piece-1|" || started != 0 {
				t.Fatalf("end-of-window %s: %s, %q, delayed %s", contender, rec.Status, data, started)
			}
		})
	}
}

// The time asked for after a programme is part of its recording. A channel that
// drops there and does not come back leaves a recording with a hole.
func TestARecordingThatLosesItsTailSaysSo(t *testing.T) {
	mockDVRFreeSpace(t)
	dir := t.TempDir()
	now, advance := dvrTestClock()
	start := now()
	owner := &core.User{ID: 1, IsOwner: true}
	s := testService(t, Options{Now: now, WorkAllowed: func() bool { return false }, DVR: func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(context.Context) (*core.User, error) { return owner, nil }})
	channel, err := s.SaveChannel(t.Context(), Channel{ID: "first", Name: "First", Number: "1", Enabled: true, Kind: "iptv", StreamURL: "http://example.invalid/first"})
	if err != nil {
		t.Fatal(err)
	}
	job := dvr.Job{ID: "lost-tail", UserID: owner.ID, PostPad: 10 * time.Minute, Programme: dvr.Programme{
		ID: "programme", ChannelID: channel.ID, Title: "Programme", Start: start, End: start.Add(4 * time.Second),
	}}
	if err := s.recorder.store.InsertJob(t.Context(), &job); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: s.recorder, job: job, userID: owner.ID, waitFor: advance}
	s.recorder.mu.Lock()
	s.recorder.active[job.ID] = r
	s.recorder.mu.Unlock()
	defer claimDVRFixture(t, r)()
	tl := newOwnedTimeline("dvr lost tail fixture", s.logger(), now, 0, nil)
	tl.target, tl.lastPDT = 2*time.Second, start
	tl.mu.Lock()
	for i := range 3 { // the whole programme and a little more
		tl.publishLocked(&ownedSegment{data: fmt.Appendf(nil, "piece-%d|", i), dur: 2 * time.Second, ext: "ts"}, start.Add(time.Duration(i+1)*2*time.Second))
	}
	tl.mu.Unlock()
	tuned := false
	s.recorder.tune = func(ctx context.Context, _ *core.User, _ string, caps core.ClientCaps, _ string) (SessionInfo, error) {
		if tuned {
			return SessionInfo{}, errors.New("the provider is gone")
		}
		tuned = true
		ss := &session{info: SessionInfo{ID: "recording", UserID: owner.ID, Channel: channel, StartedAt: now()},
			user: *owner, caps: caps, ready: true, ctx: ctx, last: now(), owned: &ownedLease{tl: tl, release: func() {}}}
		s.mu.Lock()
		s.sessions[ss.info.ID] = ss
		s.mu.Unlock()
		return ss.info, nil
	}
	r.run(t.Context())
	rec, err := s.recorder.store.RecordingForJob(t.Context(), job.ID)
	if err != nil {
		t.Fatalf("%v: %+v", err, r.job)
	}
	if rec.Status != dvr.JobPartial || rec.Gaps != 1 || rec.DurationMS != 6000 {
		t.Fatalf("%s, %d gaps, %d ms", rec.Status, rec.Gaps, rec.DurationMS)
	}
}

// The final piece starts within the scheduled window but is published
// later. A second tune can request the single provider line at the cutoff.
func recordDVRWindow(t *testing.T, secondLength, delay time.Duration, contender string) (dvr.Recording, string, time.Duration) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	now, advance := dvrTestClock()
	start := now()
	end := start.Add(6 * time.Second)
	owner := &core.User{ID: 1, IsOwner: true}
	s := testService(t, Options{Now: now, WorkAllowed: func() bool { return false }, DVR: func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(context.Context) (*core.User, error) { return owner, nil }})
	channel, err := s.SaveChannel(ctx, Channel{ID: "first", Name: "First", Number: "1", Enabled: true,
		Kind: "iptv", SourceID: "one-line", StreamURL: "http://example.invalid/first"})
	if err != nil {
		t.Fatal(err)
	}
	job := dvr.Job{ID: "last-piece", UserID: owner.ID, Programme: dvr.Programme{
		ID: "programme", ChannelID: channel.ID, Title: "Programme", Start: start, End: end,
	}}
	if err := s.recorder.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: s.recorder, job: job, userID: owner.ID}
	s.recorder.mu.Lock()
	s.recorder.active[job.ID] = r
	s.recorder.mu.Unlock()
	defer claimDVRFixture(t, r)()
	tl := newOwnedTimeline("dvr last piece fixture", s.logger(), now, 0, nil)
	tl.target = 2 * time.Second
	tl.lastPDT = start
	publish := func(i int, duration time.Duration, at time.Time) {
		tl.mu.Lock()
		defer tl.mu.Unlock()
		tl.publishLocked(&ownedSegment{data: []byte(fmt.Sprintf("piece-%d|", i)), dur: duration, ext: "ts"}, at)
	}
	publish(0, 2*time.Second, start.Add(2*time.Second))
	publish(1, secondLength, start.Add(2*time.Second+secondLength))
	tunes := 0
	s.recorder.tune = func(ctx context.Context, _ *core.User, _ string, caps core.ClientCaps, _ string) (SessionInfo, error) {
		tunes++
		release, err := s.acquireProviderInput(ctx, channel.SourceID, channel.ID, 1)
		if err != nil {
			return SessionInfo{}, err
		}
		ss := &session{info: SessionInfo{ID: "first-recording", UserID: owner.ID, Channel: channel, StartedAt: now()},
			user: *owner, caps: caps, ready: true, ctx: ctx, last: now(), owned: &ownedLease{tl: tl, release: release}}
		s.mu.Lock()
		s.sessions[ss.info.ID] = ss
		s.mu.Unlock()
		return ss.info, nil
	}
	acted := false
	var started time.Duration
	act := func() {
		acted = true
		started = now().Sub(end)
		if contender == "stop" {
			r.requestStop()
			return
		}
		contenderCtx := context.WithValue(ctx, dvrTuneKey{}, true)
		if contender == "viewer" {
			var sw *deviceSwitch
			contenderCtx, sw = s.beginDeviceSwitch(ctx, owner.ID, core.ClientCaps{ClientID: "viewer"}, "next-tune")
			defer sw.abort()
		}
		next := Channel{ID: "next", SourceID: channel.SourceID}
		err := s.withProviderCapacity(contenderCtx, next, StreamSource{}, func(ctx context.Context) error {
			release, err := s.acquireProviderInput(ctx, next.SourceID, next.ID, 1)
			if err == nil {
				release()
			}
			return err
		})
		if err != nil {
			t.Errorf("new %s denied the one line at the scheduled end: %v", contender, err)
		}
	}
	published := false
	r.waitFor = func(ctx context.Context, wait time.Duration) {
		if contender != "" && !acted && !now().Before(end) {
			act()
			return
		}
		advance(ctx, wait)
		if !published && !now().Before(end.Add(delay)) {
			publish(2, 2*time.Second, start.Add(4*time.Second+secondLength))
			published = true
		}
	}
	r.run(ctx)
	if contender != "" && !acted {
		// Without the grace period the line is released at the cutoff.
		act()
	}
	if tunes != 1 {
		t.Errorf("recorder tuned %d times", tunes)
	}
	rec, err := s.recorder.store.RecordingForJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(rec.Path)
	if err != nil {
		t.Fatal(err)
	}
	if contender != "" {
		return rec, string(data), started
	}
	return rec, string(data), now().Sub(end)
}
