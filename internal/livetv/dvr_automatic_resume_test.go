package livetv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDVRClusterAutomaticallyContinues(t *testing.T) {
	rawURL := os.Getenv(store.TestPostgresEnv)
	if rawURL == "" || testing.Short() {
		t.Skip("requires PostgreSQL and the real DVR scheduler")
	}
	mockDVRFreeSpace(t)
	for _, row := range []struct {
		name           string
		outage, window time.Duration
		atTune         bool
	}{
		{"before first piece", 3 * time.Second, 14 * time.Second, true},
		{"long outage", time.Minute, 84 * time.Second, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			wire, proxyURL := newDVRDatabaseWire(t, rawURL)
			db, err := store.OpenTestPostgres(ctx, proxyURL)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			defer wire.switchTo("")
			peerDB := dvrOutagePeerPool(t, db, proxyURL)
			available := store.NewAvailability(nil)
			dir := t.TempDir()
			owner := &core.User{ID: 1, IsOwner: true}
			var enabled atomic.Bool
			opts := Options{DB: db, Database: available, Clustered: func() bool { return true }, WorkAllowed: enabled.Load,
				DVR: func() DVRSettings { return DVRSettings{Dir: dir, Placed: true} }, InputUser: func(context.Context) (*core.User, error) { return owner, nil }}
			first := testService(t, opts)
			channel, err := first.SaveChannel(ctx, Channel{ID: "rolling", Name: "Programme", Number: "1", Kind: "iptv",
				Enabled: true, StreamURL: "http://example.invalid/live"})
			if err != nil {
				t.Fatal(err)
			}
			opts.DB = peerDB
			peer := testService(t, opts)
			start := time.Now()
			job := dvr.Job{ID: "automatic", UserID: owner.ID, Programme: dvr.Programme{
				ID: "programme", ChannelID: channel.ID, Title: "Programme", Start: start, End: start.Add(row.window),
			}}
			if err := first.recorder.store.InsertJob(ctx, &job); err != nil {
				t.Fatal(err)
			}
			tl := newOwnedTimeline("rolling DVR provider", first.logger(), time.Now, 0, nil)
			tl.target, tl.lastPDT = 2*time.Second, start
			publish := func(n int) {
				tl.mu.Lock()
				defer tl.mu.Unlock()
				tl.publishLocked(&ownedSegment{data: []byte(fmt.Sprintf("%d|", n)), dur: 2 * time.Second, ext: "ts"}, start.Add(time.Duration(n+1)*2*time.Second))
			}
			publish(0)
			rollingDone := make(chan struct{})
			go func() {
				defer close(rollingDone)
				tick := time.NewTicker(2 * time.Second)
				defer tick.Stop()
				for n := 1; ; n++ {
					select {
					case <-ctx.Done():
						return
					case <-tick.C:
						publish(n)
					}
				}
			}()
			defer func() { cancel(); <-rollingDone }()
			cut, restored := make(chan time.Time, 1), make(chan time.Time, 1)
			drop := func() {
				wire.switchTo("refused")
				available.Fail(errors.New("connection refused"))
				cut <- time.Now()
			}
			tuned := make(chan time.Time, 4)
			var attempts atomic.Int32
			for _, node := range []*Service{first, peer} {
				node.recorder.tune = func(ctx context.Context, _ *core.User, _ string, caps core.ClientCaps, client string) (SessionInfo, error) {
					n := attempts.Add(1)
					tuned <- time.Now()
					ss := &session{info: SessionInfo{ID: client, Channel: channel, UserID: owner.ID, StartedAt: time.Now()}, ctx: ctx,
						user: *owner, caps: caps, ready: true, last: time.Now(), owned: &ownedLease{tl: tl, release: func() {}}}
					node.mu.Lock()
					node.sessions[ss.info.ID] = ss
					node.mu.Unlock()
					if row.atTune && n == 1 {
						drop()
					}
					return ss.info, nil
				}
			}
			enabled.Store(true)
			first.ReconcileEnabled()
			peer.ReconcileEnabled()
			await := func(ch <-chan time.Time) time.Time {
				t.Helper()
				select {
				case at := <-ch:
					return at
				case <-ctx.Done():
					t.Fatal(ctx.Err())
					return time.Time{}
				}
			}
			await(tuned)
			if !row.atTune {
				for {
					rec, err := first.recorder.store.RecordingForJob(ctx, job.ID)
					if err == nil && rec.SizeBytes > 0 {
						break
					}
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case <-time.After(100 * time.Millisecond):
					}
				}
				drop()
			}
			cutAt := await(cut)
			timer := time.AfterFunc(max(0, row.outage-time.Since(cutAt)), func() {
				wire.switchTo("")
				available.OK()
				restored <- time.Now()
			})
			defer timer.Stop()
			back := await(restored)
			again := await(tuned)
			if delay := again.Sub(back); delay < 0 || delay > 2*time.Minute {
				t.Fatalf("second tune %v after the database returned", delay)
			}
			var rec dvr.Recording
			for {
				rec, err = first.recorder.store.RecordingForJob(ctx, job.ID)
				if err == nil && (rec.Status == dvr.JobCompleted || rec.Status == dvr.JobPartial) {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatalf("no final recording: %s, %v", rec.Status, err)
				case <-time.After(250 * time.Millisecond):
				}
			}
			body, err := os.ReadFile(rec.Path)
			if err != nil || attempts.Load() != 2 || rec.SizeBytes != int64(len(body)) {
				t.Fatalf("final media %d bytes, %d attempts, %v", len(body), attempts.Load(), err)
			}
			last := -1
			for _, part := range strings.Split(strings.TrimSuffix(string(body), "|"), "|") {
				n, err := strconv.Atoi(part)
				if err != nil || n <= last || row.atTune && n != last+1 {
					t.Fatalf("non-unique or missing piece after %d: %q, %v", last, part, err)
				}
				last = n
			}
			if last < int(row.window/(2*time.Second))-2 {
				t.Errorf("rolling media stopped before the programme ended, last piece %d", last)
			}
			t.Logf("one automatic continuation %s after reconnect; kept %d ms", again.Sub(back), rec.DurationMS)
		})
	}
}
