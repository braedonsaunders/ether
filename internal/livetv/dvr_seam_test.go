package livetv

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"os"
	"testing"
	"time"
)

// The server that records dies after four of eight seconds. The next one
// must add exactly the rest, also from a playlist that reaches further back,
// and a cancellation before it has taken over must stay one.
func TestDVRPartsShareNoMoment(t *testing.T) {
	mockDVRFreeSpace(t)
	for _, mode := range []string{"rewind", "fresh", "cancel-gap", "cancel-claimed", "shared"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			now, advance := dvrTestClock()
			left, right := t.TempDir(), t.TempDir()
			if mode == "shared" {
				right = left
			}
			owner := &core.User{ID: 1, IsOwner: true}
			opt := Options{Node: "first", Now: now, Clustered: func() bool { return true }, WorkAllowed: func() bool { return false }, InputUser: func(context.Context) (*core.User, error) { return owner, nil }, DVR: func() DVRSettings { return DVRSettings{Dir: left, PeerFiles: true} }}
			a := testService(t, opt)
			opt.Node, opt.DB, opt.DVR = "second", a.o.DB, func() DVRSettings { return DVRSettings{Dir: right, PeerFiles: true} }
			b := testService(t, opt)
			ch, err := b.SaveChannel(ctx, Channel{ID: "live", Name: "News", Number: "1", Enabled: true, Kind: "iptv", StreamURL: "http://example.invalid/fixture"})
			if err != nil {
				t.Fatal(err)
			}
			start := now()
			j := dvr.Job{ID: "job", UserID: 1, Programme: dvr.Programme{ID: "news", ChannelID: ch.ID, Title: "News", Start: start, End: start.Add(8 * time.Second)}}
			st := a.recorder.store
			if err := st.InsertJob(ctx, &j); err != nil {
				t.Fatal(err)
			}
			first := &dvrRecorder{d: a.recorder, job: j}
			defer claimDVRFixture(t, first)()
			rec, f, err := first.open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			before := "0|1|2|3|"
			rec.MediaPrefix = &dvr.MediaPrefix{Size: 2, Hash: fmt.Sprintf("%x", sha256.Sum256([]byte("0|")))}
			p := dvrProgress{bytes: int64(len(before)), duration: 4 * time.Second, capture: dvr.CaptureProgress{End: start.Add(4 * time.Second), Coverage: 4 * time.Second, Target: time.Second}}
			if _, err := first.writeProgress(ctx, f, &rec, p, 0, []byte(before)); err != nil {
				t.Fatal(err)
			}
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
			if _, err := a.o.DB.ExecContext(ctx, "UPDATE livetv_dvr_leases SET until_ms=0 WHERE job_id=?", j.ID); err != nil {
				t.Fatal(err)
			}
			advance(ctx, 4*time.Second)
			if mode == "cancel-gap" {
				if _, err := b.DVRCancelJob(ctx, owner, j.ID); err != nil {
					t.Fatal(err)
				}
				b.recorder.startJob(ctx, j.ID)
				got, err := st.Job(ctx, j.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got.Status != dvr.JobPartial || b.recorder.active[j.ID] != nil {
					t.Errorf("recorded on after the cancellation: %s, %s", got.Status, got.Reason)
				}
				return
			}
			second := &dvrRecorder{d: b.recorder, job: j, waitFor: advance}
			defer claimDVRFixture(t, second)()
			b.recorder.mu.Lock()
			b.recorder.active[j.ID] = second
			b.recorder.mu.Unlock()
			defer func() { b.recorder.mu.Lock(); delete(b.recorder.active, j.ID); b.recorder.mu.Unlock() }()
			if mode == "cancel-claimed" {
				if _, err := b.DVRCancelJob(ctx, owner, j.ID); err != nil {
					t.Fatal(err)
				}
			}
			from := 0
			if mode == "fresh" {
				from = 4
			}
			tl := newOwnedTimeline("rewind", b.logger(), now, 0, nil)
			tl.target, tl.lastPDT = time.Second, start.Add(time.Duration(from)*time.Second)
			for i := from; i < 8; i++ {
				tl.mu.Lock()
				tl.publishLocked(&ownedSegment{data: []byte(fmt.Sprintf("%d|", i)), dur: time.Second, ext: "ts"}, start.Add(time.Duration(i+1)*time.Second))
				tl.mu.Unlock()
			}
			tunes := 0
			b.recorder.tune = func(ctx context.Context, _ *core.User, _ string, caps core.ClientCaps, client string) (SessionInfo, error) {
				tunes++
				ss := &session{info: SessionInfo{ID: client, Channel: ch, UserID: 1, StartedAt: now()}, ctx: ctx, user: *owner, caps: caps, ready: true, last: now(), owned: &ownedLease{tl: tl, release: func() {}}}
				b.mu.Lock()
				b.sessions[client] = ss
				b.mu.Unlock()
				return ss.info, nil
			}
			second.run(ctx)
			if _, err := first.writeProgress(ctx, f, &rec, p, 8, []byte("stale")); !errors.Is(err, dvr.ErrLeaseLost) {
				t.Errorf("stale write err %v", err)
			}
			f.Close()
			if err := a.recorder.sweepStorage(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := st.Job(ctx, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != dvr.JobPartial && mode != "shared" {
				t.Errorf("job %s: %s", got.Status, got.Reason)
			}
			rows, err := st.Recordings(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			joined := ""
			var after string
			for _, row := range rows {
				want := 0
				if len(rows) == 2 {
					want = 2
					if row.ID == rec.ID {
						want = 1
					}
				}
				if row.Part != want {
					t.Errorf("part %d, want %d", row.Part, want)
				}
				data, e := os.ReadFile(row.Path)
				if e != nil {
					t.Fatal(e)
				}
				if row.ID == rec.ID {
					joined = string(data)
				} else {
					after = string(data)
				}
			}
			joined += after
			if mode == "cancel-claimed" {
				if tunes != 0 || joined != before {
					t.Errorf("recorded on after the cancellation: tunes %d, %q", tunes, joined)
				}
				return
			}
			if joined != "0|1|2|3|4|5|6|7|" {
				t.Errorf("parts hold %q", joined)
			}
		})
	}
}
