package livetv

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDVRClusterAccessOutageKeepsFileFenced(t *testing.T) {
	ctx := t.Context()
	rawURL := os.Getenv(store.TestPostgresEnv)
	if rawURL == "" {
		t.Skip("requires PostgreSQL")
	}
	mockDVRFreeSpace(t)
	wire, proxyURL := newDVRDatabaseWire(t, rawURL)
	db, err := store.OpenTestPostgres(ctx, proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defer wire.switchTo("")
	peerDB := dvrOutagePeerPool(t, db, rawURL)

	now, advance := dvrTestClock()
	start := now()
	dir := t.TempDir()
	viewer := &core.User{ID: 7}
	node := func(db *sql.DB) *Service {
		return testService(t, Options{DB: db, Now: now, WorkAllowed: func() bool { return false }, Clustered: func() bool { return true },
			DVR: func() DVRSettings { return DVRSettings{Dir: dir, Placed: true} }, InputUser: func(context.Context) (*core.User, error) { return viewer, nil },
			Database: store.NewAvailability(now)})
	}
	first, peer := node(db), node(peerDB)
	if err := first.SavePolicy(ctx, Policy{UserID: viewer.ID, Record: true}); err != nil {
		t.Fatal(err)
	}
	channel, err := first.SaveChannel(ctx, Channel{ID: "cluster-access", Name: "Channel", Number: "1", Kind: "iptv",
		Enabled: true, StreamURL: "http://example.invalid/live"})
	if err != nil {
		t.Fatal(err)
	}
	job := dvr.Job{ID: "cluster-access", UserID: viewer.ID, Programme: dvr.Programme{
		ID: "cluster-access", ChannelID: channel.ID, Title: "Programme", Start: start, End: start.Add(40 * time.Second),
	}}
	if err := first.recorder.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	r := &dvrRecorder{d: first.recorder, job: job, userID: viewer.ID}
	defer claimDVRFixture(t, r)()
	// Reconnect before cleaning up the old claim in this fixture.
	defer wire.switchTo("")
	tl := newOwnedTimeline("cluster access check fixture", first.logger(), now, 0, nil)
	tl.lastPDT, tl.target = start, 30*time.Second
	tl.publishLocked(&ownedSegment{data: []byte("first|"), dur: 30 * time.Second, ext: "ts"}, start.Add(30*time.Second))
	first.recorder.tune = func(ctx context.Context, _ *core.User, _ string, caps core.ClientCaps, _ string) (SessionInfo, error) {
		ss := &session{info: SessionInfo{ID: job.ID, Channel: channel, UserID: viewer.ID, StartedAt: now()}, ctx: ctx,
			user: *viewer, caps: caps, ready: true, last: now(), owned: &ownedLease{tl: tl, release: func() {}}}
		first.mu.Lock()
		first.sessions[job.ID] = ss
		first.mu.Unlock()
		return ss.info, nil
	}
	var old dvr.Recording
	var successor *dvrRecorder
	r.waitFor = func(ctx context.Context, wait time.Duration) {
		if successor != nil {
			advance(ctx, wait)
			return
		}
		// The next poll checks the viewer's permission before reading another
		// piece. Expire the first lease and let the other node take it now.
		advance(ctx, dvrLeaseFor/4)
		var err error
		old, err = peer.recorder.store.RecordingForJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := peerDB.ExecContext(ctx, "UPDATE livetv_dvr_leases SET until_ms=1 WHERE job_id=?", job.ID); err != nil {
			t.Fatal(err)
		}
		j, _, end, lease, err := peer.recorder.leaseJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		successor = &dvrRecorder{d: peer.recorder, job: j, end: end, lease: lease}
		wire.switchTo("refused")
		first.o.Database.Fail(errors.New("connection refused"))
		tl.publishLocked(&ownedSegment{data: []byte("second|"), dur: 5 * time.Second, ext: "ts"}, start.Add(35*time.Second))
		tl.publishLocked(&ownedSegment{data: []byte("third|"), dur: 5 * time.Second, ext: "ts"}, start.Add(40*time.Second))
	}
	r.run(ctx)
	if successor == nil {
		t.Fatal("the access check never ran")
	}
	got, err := os.ReadFile(old.Path + dvrPartialSuffix)
	if err != nil || string(got) != "first|" {
		t.Errorf("old writer touched the shared file after takeover: %q, %v", got, err)
	}
	rec, f, err := successor.open(ctx)
	if err != nil || f == nil || rec.SizeBytes != 6 || rec.Capture == nil {
		t.Fatalf("second server could not reopen the old checkpoint: %+v, %v", rec, err)
	}
	defer f.Close()
	prev := dvrProgress{bytes: rec.SizeBytes, duration: 30 * time.Second, capture: *rec.Capture}
	next := prev
	next.bytes, next.duration, next.capture.Coverage = 19, 40*time.Second, 40*time.Second
	next.capture.End = start.Add(40 * time.Second)
	if err := successor.appendWithLease(ctx, f, &rec, prev, next, nil, []byte("second|third|")); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	successor.finish(ctx, rec, next, viewer)
	got, err = os.ReadFile(rec.Path)
	if err != nil || string(got) != "first|second|third|" {
		t.Fatalf("second server did not complete one file: %q, %v", got, err)
	}
}
