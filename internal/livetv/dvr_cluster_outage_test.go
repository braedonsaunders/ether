package livetv

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDVRClusterDatabaseOutage(t *testing.T) {
	rawURL := os.Getenv(store.TestPostgresEnv)
	if rawURL == "" {
		t.Skip("requires PostgreSQL")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	mockDVRFreeSpace(t)
	makePiece := func(name, testSource string) []byte {
		path := filepath.Join(t.TempDir(), name+".ts")
		runDVRClockTool(t, ffmpeg, "-f", "lavfi", "-i", testSource,
			"-t", "2", "-threads", "2", "-c:v", "libx264", "-preset", "ultrafast", "-f", "mpegts", path)
		piece, err := os.ReadFile(path)
		if err != nil || !isTS(piece) {
			t.Fatalf("%s fixture: %d bytes, %v", name, len(piece), err)
		}
		return piece
	}
	hd := makePiece("hd", "testsrc2=size=320x180:rate=12")
	uhd := makePiece("uhd", "testsrc2=size=3840x2160:rate=6")
	var highRate [][]byte
	for _, colour := range []string{"red", "blue", "green"} {
		path := filepath.Join(t.TempDir(), colour+".ts")
		runDVRClockTool(t, ffmpeg, "-f", "lavfi", "-i", "color="+colour+":size=320x180:rate=12",
			"-t", "2", "-threads", "2", "-c:v", "libx264", "-preset", "ultrafast", "-b:v", "1M", "-muxrate", "24M", "-f", "mpegts", path)
		piece, err := os.ReadFile(path)
		if err != nil || !isTS(piece) {
			t.Fatalf("24 Mbit fixture: %d bytes, %v", len(piece), err)
		}
		// FFmpeg need not emit null packets right up to the last frame.
		// Fill that mux padding so each two-second response carries 6 MB.
		for len(piece) < 6_000_000-tsPacket {
			var padding [tsPacket]byte
			copy(padding[:], []byte{0x47, 0x1f, 0xff, 0x10})
			piece = append(piece, padding[:]...)
		}
		highRate = append(highRate, piece)
	}
	wire, proxyURL := newDVRDatabaseWire(t, rawURL)
	ctx := t.Context()
	db, err := store.OpenTestPostgres(ctx, proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i, row := range []struct {
		name     string
		downtime time.Duration
		cutAfter time.Duration
		takeover bool
		silent   bool
		isolated bool
		memory   int64
		pressure bool
	}{
		{name: "5s", downtime: 5 * time.Second},
		{name: "30s", downtime: 30 * time.Second},
		{name: "1m0s", downtime: 60 * time.Second, takeover: true},
		{name: "silent 30s", downtime: 30 * time.Second, silent: true},
		{name: "one server silent for 60s", downtime: time.Minute, silent: true, isolated: true, takeover: true},
		{name: "40s beginning fourteen seconds after renewal", downtime: 40 * time.Second, cutAfter: 14 * time.Second},
		{name: "three 24 Mbit streams, 8 GiB", downtime: 35 * time.Second, memory: 8 << 30},
		{name: "three 24 Mbit streams, 2 GiB", downtime: 35 * time.Second, memory: 2 << 30},
		{name: "three 24 Mbit streams, 2 GiB with existing buffers", downtime: 35 * time.Second, memory: 2 << 30, pressure: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			now, advance := dvrTestClock()
			start := now()
			cut := start.Add(max(4*time.Second, row.cutAfter))
			back := cut.Add(row.downtime)
			end := back.Add(10 * time.Second)
			dir := t.TempDir()
			owner := &core.User{ID: 1, IsOwner: true}
			available := store.NewAvailability(now)
			peerAvailable := available
			peerDB := db
			if row.isolated {
				peerAvailable = store.NewAvailability(now)
				peerDB = dvrOutagePeerPool(t, db, rawURL)
			}
			type request struct {
				delay time.Duration
				next  chan struct{}
			}
			channels := 2
			if row.memory != 0 {
				channels = len(highRate)
			}
			waiting := make(chan request, channels)
			finished := make(chan struct{}, channels)
			defer func() { wire.switchTo(""); available.OK() }()
			type running struct {
				r       *dvrRecorder
				ss      *Service
				tl      *ownedTimeline
				pieces  [][]byte
				added   int
				rec     dvr.Recording
				queued  int64
				ch      Channel
				stopped time.Time
			}
			runs := make([]running, channels)
			byChannel := make(map[string]*running, channels)
			for n := range runs {
				x := &runs[n]
				if row.memory != 0 && n > 0 {
					x.ss = runs[0].ss
				} else {
					conn, health := db, available
					if n == 1 && row.isolated {
						conn, health = peerDB, peerAvailable
					}
					x.ss = testService(t, Options{
						DB: conn, Now: now, Database: health, Clustered: func() bool { return true },
						WorkAllowed: func() bool { return false }, DVR: func() DVRSettings { return DVRSettings{Dir: dir, Placed: true} },
						InputUser: func(context.Context) (*core.User, error) { return owner, nil },
					})
					if row.memory != 0 {
						x.ss.recorder.bufferLimit = min(row.memory/4, dvrBufferMax)
						if row.pressure {
							x.ss.recorder.bufferedBytes.Store(x.ss.recorder.bufferLimit - 48_000_000)
						}
					}
				}
				id := fmt.Sprintf("two-nodes-%d-%d", i, n)
				channel, err := x.ss.SaveChannel(ctx, Channel{ID: id, Name: id, Number: fmt.Sprint(2*i + n + 1), Kind: "iptv", Enabled: true,
					StreamURL: fmt.Sprintf("http://example.invalid/%d", n)})
				if err != nil {
					t.Fatal(err)
				}
				x.ch = channel
				byChannel[channel.ID] = x
				job := dvr.Job{ID: id, UserID: owner.ID, Programme: dvr.Programme{
					ID: id, ChannelID: channel.ID, Title: id, Start: start, End: end,
				}}
				if err := x.ss.recorder.store.InsertJob(ctx, &job); err != nil {
					t.Fatal(err)
				}
				x.r = &dvrRecorder{d: x.ss.recorder, job: job, userID: owner.ID, waitFor: func(ctx context.Context, delay time.Duration) {
					turn := request{delay: delay, next: make(chan struct{})}
					select {
					case waiting <- turn:
					case <-ctx.Done():
						return
					}
					select {
					case <-turn.next:
					case <-ctx.Done():
					}
				}}
				lease, err := x.ss.recorder.store.ClaimLease(ctx, id, x.ss.recorder.holder, dvrLeaseFor)
				if err != nil {
					t.Fatal(err)
				}
				x.r.lease, x.r.end = lease, end
				x.ss.recorder.active[id] = x.r
				x.tl = newOwnedTimeline("cluster DVR outage fixture", x.ss.logger(), now, 0, nil)
				x.tl.target, x.tl.lastPDT = 2*time.Second, start
				for p := range int(end.Sub(start) / (2 * time.Second)) {
					part := hd
					if row.memory != 0 {
						part = highRate[n]
					} else if n == 1 {
						part = uhd
					}
					// Mark each piece in a null packet so replays are visible
					// without changing the two seconds of picture data.
					piece := make([]byte, len(part)+tsPacket)
					copy(piece, part)
					copy(piece[len(part):], []byte{0x47, 0x1f, 0xff, 0x10})
					binary.BigEndian.PutUint64(piece[len(piece)-8:], uint64(p))
					x.pieces = append(x.pieces, piece)
				}
				x.ss.recorder.tune = func(ctx context.Context, _ *core.User, id string, caps core.ClientCaps, _ string) (SessionInfo, error) {
					x := byChannel[id]
					s := x.ss
					ss := &session{info: SessionInfo{ID: id, Channel: x.ch, UserID: owner.ID, StartedAt: now()}, ctx: ctx,
						user: *owner, caps: caps, ready: true, last: now(), owned: &ownedLease{tl: x.tl, release: func() {}}}
					s.mu.Lock()
					s.sessions[id] = ss
					s.mu.Unlock()
					return ss.info, nil
				}
			}
			publish := func() {
				for n := range runs {
					x := &runs[n]
					x.tl.mu.Lock()
					for x.added < len(x.pieces) && !now().Before(start.Add(time.Duration(x.added)*2*time.Second)) {
						at := start.Add(time.Duration(x.added+1) * 2 * time.Second)
						x.tl.publishLocked(&ownedSegment{data: x.pieces[x.added], ext: "ts", dur: 2 * time.Second}, at)
						x.added++
					}
					x.tl.mu.Unlock()
				}
			}
			publish()
			runCtx, cancel := context.WithCancel(ctx)
			var workers sync.WaitGroup
			defer func() {
				cancel()
				workers.Wait()
			}()
			for n := range runs {
				workers.Go(func() {
					runs[n].r.run(runCtx)
					runs[n].stopped = now()
					finished <- struct{}{}
				})
			}
			var safetyReturn *time.Timer
			defer func() {
				if safetyReturn != nil {
					safetyReturn.Stop()
				}
			}()
			lost, recovered := false, false
			active, pending := channels, []request(nil)
			for active != 0 {
				for len(pending) < active {
					select {
					case turn := <-waiting:
						pending = append(pending, turn)
					case <-finished:
						active--
					case <-ctx.Done():
						return
					}
				}
				if active == 0 {
					break
				}
				delay := time.Second
				for _, turn := range pending {
					delay = min(delay, turn.delay)
				}
				advance(ctx, delay)
				if !lost && !now().Before(cut) {
					for n := range runs {
						x := &runs[n]
						x.rec, err = x.ss.recorder.store.RecordingForJob(ctx, x.r.job.ID)
						if err != nil {
							t.Fatal(err)
						}
					}
					if row.silent {
						wire.switchTo("silent")
						// If a regression blocks capture, reconnect the wire
						// even though the fixture's programme clock stopped.
						safetyReturn = time.AfterFunc(row.downtime+10*time.Second, func() { wire.switchTo("") })
					} else {
						wire.switchTo("refused")
						available.Fail(&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")})
					}
					lost = true
				}
				if lost && !recovered {
					for n, x := range runs {
						if row.isolated && n > 0 {
							continue
						}
						stat, err := os.Stat(x.rec.Path + dvrPartialSuffix)
						if err != nil || stat.Size() != x.rec.SizeBytes {
							t.Errorf("shared file changed during outage: %v, want %d bytes (%v)", stat, x.rec.SizeBytes, err)
						}
					}
					if !now().Before(back) {
						for n := range runs {
							runs[n].queued = runs[n].r.buffer.bytes
						}
						wire.switchTo("")
						available.OK()
						recovered = true
					}
				}
				publish()
				for _, turn := range pending {
					close(turn.next)
				}
				pending = pending[:0]
			}
			wire.switchTo("")
			available.OK()
			if row.takeover {
				if delay := runs[0].stopped.Sub(cut); !lost || delay < 40*time.Second || delay > 46*time.Second {
					t.Errorf("cluster left its queue at %v, want just after 45 seconds", delay)
				}
				for n := range runs {
					x := &runs[n]
					rec, err := x.ss.recorder.store.RecordingForJob(ctx, x.r.job.ID)
					if row.isolated && n > 0 {
						got, readErr := os.ReadFile(rec.Path)
						if err != nil || readErr != nil || rec.Status != dvr.JobCompleted || !bytes.Equal(got, bytes.Join(x.pieces, nil)) {
							t.Fatalf("the healthy peer did not keep its own recording whole: %s, %v, %v", rec.Status, err, readErr)
						}
						continue
					}
					if err != nil || rec.Status != dvr.JobRecording || rec.SizeBytes != x.rec.SizeBytes {
						t.Fatalf("taken-over checkpoint was finalized or changed: %+v, %v", rec, err)
					}
					// The other node takes over after the old database lease
					// expires. Reopen the very same partial and append once.
					if _, err := db.ExecContext(ctx, "UPDATE livetv_dvr_leases SET until_ms=1 WHERE job_id=?", x.r.job.ID); err != nil {
						t.Fatal(err)
					}
					peer := runs[1-n].ss.recorder
					job, _, end, lease, err := peer.leaseJob(ctx, x.r.job.ID)
					if err != nil {
						t.Fatal(err)
					}
					successor := &dvrRecorder{d: peer, job: job, end: end, lease: lease}
					reopened, file, err := successor.open(ctx)
					if err != nil || file == nil || reopened.Path != rec.Path || reopened.SizeBytes != rec.SizeBytes {
						t.Fatalf("takeover did not reopen the checkpoint: %+v, %v", reopened, err)
					}
					defer file.Close()
					after := x.pieces[len(x.pieces)-1]
					prev := dvrProgress{bytes: rec.SizeBytes, capture: *rec.Capture}
					next := prev
					next.bytes += int64(len(after))
					if err := successor.appendWithLease(ctx, file, &reopened, prev, next, nil, after); err != nil {
						t.Fatal(err)
					}
					// A writer that still believes it has time must check the
					// actual generation before touching the new owner's file.
					x.r.buffer.until = now().Add(time.Second)
					if _, err := x.r.writeProgress(ctx, file, &rec, next, prev.bytes, after); !errors.Is(err, dvr.ErrLeaseLost) {
						t.Errorf("old generation could still write: %v", err)
					}
					saved, err := os.ReadFile(reopened.Path + dvrPartialSuffix)
					want := bytes.Join(append(append([][]byte(nil), x.pieces[:2]...), after), nil)
					if err != nil || !bytes.Equal(saved, want) || reopened.SizeBytes != int64(len(want)) {
						t.Errorf("takeover wrote %d, want %d bytes once (%v)", len(saved), len(want), err)
					}
				}
				return
			}
			for _, x := range runs {
				rec, err := x.ss.recorder.store.RecordingForJob(ctx, x.r.job.ID)
				if err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(rec.Path)
				if row.pressure {
					if err != nil || rec.Gaps == 0 || x.queued == 0 {
						t.Errorf("expected a tail gap after retaining %d bytes: %s, gaps %d, err %v", x.queued, rec.Status, rec.Gaps, err)
					}
					oldest := x.rec.SizeBytes + x.queued
					size := int64(len(x.pieces[0]))
					if int64(len(got)) < oldest || !bytes.Equal(got[:oldest], bytes.Join(x.pieces[:oldest/size], nil)) {
						t.Errorf("did not retain the oldest %d bytes under pressure (file %d bytes)", oldest, len(got))
					}
					continue
				}
				want := bytes.Join(x.pieces, nil)
				if err != nil || rec.Status != dvr.JobCompleted || !bytes.Equal(got, want) {
					t.Errorf("%s: %s and %d bytes, want completed and %d source bytes once (%v)",
						strings.TrimPrefix(x.r.job.ID, "two-nodes-"), rec.Status, len(got), len(want), err)
				}
			}
		})
	}
}

func TestDVRClusterBufferLimits(t *testing.T) {
	if got := dvrClusterBufferLimit(0); got != dvrBufferPerRecording {
		t.Fatalf("unknown server memory allowed %d bytes, want %d", got, dvrBufferPerRecording)
	}
	now, advance := dvrTestClock()
	s := testService(t, Options{Now: now, Clustered: func() bool { return true }, DVR: func() DVRSettings { return DVRSettings{Dir: t.TempDir()} }})
	r := &dvrRecorder{d: s.recorder, leaseSent: now().Add(-90 * time.Second)}
	r.beginOutage()
	if got := r.buffer.until.Sub(now()); got != 15*time.Second {
		t.Fatalf("buffer can outlast the lease margin by %s", got-15*time.Second)
	}
	s.recorder.bufferLimit = 250_000_000
	s.recorder.bufferedBytes.Store(s.recorder.bufferLimit - 1_000_000)
	piece := make([]byte, 2<<20)
	if err := r.bufferPieces(dvrProgress{}, nil, piece); !errors.Is(err, errDVRBufferFull) || s.recorder.bufferedBytes.Load() != s.recorder.bufferLimit-1_000_000 {
		t.Fatalf("shared limit: bytes %d, err %v", s.recorder.bufferedBytes.Load(), err)
	}
	s.recorder.bufferedBytes.Store(0)
	r.buffer.bytes = dvrBufferPerRecording - 1_000_000
	if err := r.bufferPieces(dvrProgress{}, nil, piece); !errors.Is(err, errDVRBufferFull) || len(r.buffer.parts) != 0 {
		t.Fatalf("individual limit: bytes %d, err %v", r.buffer.bytes, err)
	}
	r.buffer.bytes = 0
	if err := r.bufferPieces(dvrProgress{}, nil, piece); err != nil || s.recorder.bufferedBytes.Load() != 2<<20 {
		t.Fatalf("kept bytes %d, err %v", s.recorder.bufferedBytes.Load(), err)
	}
	r.releaseBufferedPieces()
	advance(t.Context(), 15*time.Second)
	if err := r.bufferPieces(dvrProgress{}, nil, piece); !errors.Is(err, errDVRWriteInterrupted) || s.recorder.bufferedBytes.Load() != 0 {
		t.Fatalf("lease margin: kept bytes %d, err %v", s.recorder.bufferedBytes.Load(), err)
	}
}
