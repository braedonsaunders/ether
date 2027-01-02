package livetv

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

type dvrDatabaseWire struct {
	listener  net.Listener
	host      string
	mu        sync.Mutex
	mode      string
	active    map[net.Conn]bool
	changed   chan struct{}
	workers   sync.WaitGroup
	dropReply *dvrReplyFault
}

type dvrReplyFault struct {
	armed  *atomic.Bool
	notice string
}

func newDVRDatabaseWire(t *testing.T, rawURL string, faults ...dvrReplyFault) (*dvrDatabaseWire, string) {
	t.Helper()
	address, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wire := &dvrDatabaseWire{listener: ln, host: address.Host, active: map[net.Conn]bool{}, changed: make(chan struct{})}
	if len(faults) != 0 {
		wire.dropReply = &faults[0]
		query := address.Query()
		query.Set("sslmode", "disable")
		address.RawQuery = query.Encode()
	}
	wire.workers.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wire.workers.Go(func() { wire.serve(conn) })
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		wire.switchTo("refused")
		wire.workers.Wait()
	})
	address.Host = ln.Addr().String()
	return wire, address.String()
}

func (w *dvrDatabaseWire) switchTo(mode string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mode == mode {
		return
	}
	w.mode = mode
	close(w.changed)
	w.changed = make(chan struct{})
	for conn := range w.active {
		_ = conn.Close()
	}
}

func (w *dvrDatabaseWire) serve(conn net.Conn) {
	w.mu.Lock()
	w.active[conn] = true
	mode, changed := w.mode, w.changed
	w.mu.Unlock()
	defer func() {
		_ = conn.Close()
		w.mu.Lock()
		delete(w.active, conn)
		w.mu.Unlock()
	}()
	switch mode {
	case "refused":
		return
	case "silent":
		<-changed
		return
	}
	upstream, err := net.DialTimeout("tcp", w.host, time.Second)
	if err != nil {
		return
	}
	defer upstream.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(upstream, conn)
		_ = upstream.Close()
	}()
	w.copyReplies(conn, upstream)
	_ = conn.Close()
	<-done
}

func (w *dvrDatabaseWire) copyReplies(client, server net.Conn) {
	if w.dropReply == nil {
		_, _ = io.Copy(client, server)
		return
	}
	// The backend sends CommandComplete only after processing COMMIT.
	// Drop that reply without resending the client's command.
	var header [5]byte
	var suppress bool
	for {
		if _, err := io.ReadFull(server, header[:]); err != nil {
			return
		}
		size := int(binary.BigEndian.Uint32(header[1:])) - 4
		if suppress {
			if _, err := io.CopyN(io.Discard, server, int64(size)); err != nil || header[0] == 'Z' {
				return
			}
			continue
		}
		if header[0] == 'N' && w.dropReply.notice != "" {
			body := make([]byte, size)
			if _, err := io.ReadFull(server, body); err != nil {
				return
			}
			if strings.Contains(string(body), w.dropReply.notice) && w.dropReply.armed.Swap(false) {
				// Hide this statement's result but consume it through
				// ReadyForQuery so its implicit transaction commits.
				suppress = true
				continue
			}
			if _, err := client.Write(append(header[:], body...)); err != nil {
				return
			}
			continue
		}
		if header[0] == 'C' && size == len("COMMIT\x00") && w.dropReply.notice == "" {
			var body [len("COMMIT\x00")]byte
			if _, err := io.ReadFull(server, body[:]); err != nil {
				return
			}
			if string(body[:]) == "COMMIT\x00" && w.dropReply.armed.Swap(false) {
				return
			}
			if _, err := client.Write(append(header[:], body[:]...)); err != nil {
				return
			}
			continue
		}
		if _, err := client.Write(header[:]); err != nil {
			return
		}
		if _, err := io.CopyN(client, server, int64(size)); err != nil {
			return
		}
	}
}

func TestDVRStandaloneDatabaseOutage(t *testing.T) {
	rawURL := os.Getenv(store.TestPostgresEnv)
	if rawURL == "" {
		t.Skip("requires PostgreSQL")
	}
	mockDVRFreeSpace(t)
	wire, proxyURL := newDVRDatabaseWire(t, rawURL)
	db, err := store.OpenTestPostgres(t.Context(), proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i, row := range []struct {
		name                  string
		outage                time.Duration
		ends, reserve, folder bool
		recount               bool
		withdraw              bool
		silent, thenDrop      bool
	}{
		{name: "refused for 20 seconds", outage: 20 * time.Second},
		{name: "refused for one minute", outage: time.Minute},
		{name: "five minutes and planner ticks first", outage: 5 * time.Minute},
		{name: "programme ends before return", outage: 20 * time.Second, ends: true},
		{name: "permission withdrawn after last piece", outage: 20 * time.Second, ends: true, withdraw: true},
		{name: "disk reserve while disconnected", outage: 20 * time.Second, reserve: true},
		{name: "full folder through a five minute outage", outage: 5 * time.Minute, folder: true},
		{name: "folder cleanup waits for offline checkpoint", outage: 20 * time.Second, folder: true, recount: true},
		{name: "silent database", outage: 20 * time.Second, silent: true},
		{name: "hang followed by refusal", outage: 20 * time.Second, silent: true, thenDrop: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			now, advance := dvrTestClock()
			start := now()
			cut := start.Add(4 * time.Second)
			end := cut.Add(row.outage + 8*time.Second)
			if row.ends {
				end = cut.Add(10 * time.Second)
			}
			returnTime := cut.Add(row.outage)
			reserveAt := cut.Add(6 * time.Second)
			owner := &core.User{ID: 1, IsOwner: !row.withdraw}
			availability := store.NewAvailability(now)
			settings := DVRSettings{Dir: dir}
			if row.folder {
				settings.MaxBytes = int64(end.Sub(start)/time.Second)*dvrBytesPerSecond + 8<<20
			}
			s := testService(t, Options{DB: db, Now: now, Database: availability, WorkAllowed: func() bool { return false },
				DVR: func() DVRSettings { return settings }, InputUser: func(context.Context) (*core.User, error) { return owner, nil }})
			if row.withdraw {
				if err := s.SavePolicy(ctx, Policy{UserID: owner.ID, Record: true}); err != nil {
					t.Fatal(err)
				}
			}
			id := fmt.Sprintf("outage-%d", i)
			channel, err := s.SaveChannel(ctx, Channel{ID: id, Name: id, Number: fmt.Sprint(i + 1), Enabled: true,
				Kind: "iptv", StreamURL: "http://example.invalid/record"})
			if err != nil {
				t.Fatal(err)
			}
			job := dvr.Job{ID: id, UserID: owner.ID, Programme: dvr.Programme{
				ID: id, ChannelID: channel.ID, Title: "Outage fixture", Start: start, End: end,
			}}
			if err := s.recorder.store.InsertJob(ctx, &job); err != nil {
				t.Fatal(err)
			}
			r := &dvrRecorder{d: s.recorder, job: job, userID: owner.ID}
			s.recorder.mu.Lock()
			s.recorder.active[job.ID] = r
			s.recorder.mu.Unlock()
			defer claimDVRFixture(t, r)()
			defer func() {
				wire.switchTo("")
				availability.OK()
			}()
			if row.reserve {
				old := dvrDiskUsage
				dvrDiskUsage = func(string) (int64, int64, error) {
					if !now().Before(reserveAt) {
						return 1 << 40, dvrDiskFloor, nil
					}
					return 1 << 40, 1 << 40, nil
				}
				defer func() { dvrDiskUsage = old }()
			}
			tl := newOwnedTimeline("dvr outage fixture", s.logger(), now, 0, nil)
			tl.target, tl.lastPDT = 2*time.Second, start
			piece := func(n int) string {
				label := fmt.Sprintf("piece-%03d|", n)
				if row.folder {
					label += strings.Repeat("x", (256<<10)-len(label))
				}
				return label
			}
			numPieces := int(end.Sub(start) / (2 * time.Second))
			next := 0
			publish := func() {
				tl.mu.Lock()
				defer tl.mu.Unlock()
				tl.publishLocked(&ownedSegment{data: []byte(piece(next)), dur: 2 * time.Second, ext: "ts"}, start.Add(time.Duration(next+1)*2*time.Second))
				next++
			}
			publish()
			tunes := 0
			s.recorder.tune = func(ctx context.Context, _ *core.User, _ string, caps core.ClientCaps, _ string) (SessionInfo, error) {
				tunes++
				ss := &session{info: SessionInfo{ID: id, Channel: channel, UserID: owner.ID, StartedAt: now()}, ctx: ctx,
					user: *owner, caps: caps, ready: true, last: now(), owned: &ownedLease{tl: tl, release: func() {}}}
				s.mu.Lock()
				s.sessions[id] = ss
				s.mu.Unlock()
				return ss.info, nil
			}
			olderPath := filepath.Join(dir, "older.ts")
			lost, recovered, recounted := false, false, false
			var held *time.Timer
			defer func() {
				if held != nil {
					held.Stop()
				}
			}()
			r.waitFor = func(ctx context.Context, wait time.Duration) {
				advance(ctx, wait)
				if !lost && !now().Before(cut) {
					if row.folder {
						saved, err := s.recorder.store.RecordingForJob(ctx, job.ID)
						if err != nil || saved.SizeBytes == 0 {
							t.Fatalf("checkpoint before filling the folder: %d, %v", saved.SizeBytes, err)
						}
						old := dvr.Recording{ID: "older-" + id, JobID: "older-" + id, Path: olderPath, UserID: owner.ID,
							Status: dvr.JobCompleted, SizeBytes: settings.MaxBytes - saved.SizeBytes, Created: start.Add(-time.Hour)}
						if err := os.WriteFile(old.Path, nil, 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.Truncate(old.Path, old.SizeBytes); err != nil {
							t.Fatal(err)
						}
						if err := s.recorder.store.SaveRecording(ctx, &old); err != nil {
							t.Fatal(err)
						}
					}
					if row.outage > dvrLeaseFor {
						if _, err := db.ExecContext(ctx, "UPDATE livetv_dvr_leases SET until_ms=1 WHERE job_id=?", job.ID); err != nil {
							t.Fatal(err)
						}
					}
					if row.silent {
						wire.switchTo("silent")
						if row.thenDrop {
							held = time.AfterFunc(2300*time.Millisecond, func() { wire.switchTo("refused") })
						}
					} else {
						wire.switchTo("refused")
						availability.Fail(errors.New("connection refused"))
					}
					lost = true
				}
				if row.recount && lost && !recounted && !now().Before(start.Add(22*time.Second)) {
					wire.switchTo("")
					availability.OK()
					if err := s.recorder.sweepStorage(ctx); err != nil || !r.offline.Load() {
						t.Errorf("cleanup while the checkpoint was offline: %v", err)
					}
					if _, err := os.Stat(olderPath); err != nil {
						t.Errorf("cleanup deleted the older file before the checkpoint: %v", err)
					}
					wire.switchTo("refused")
					availability.Fail(errors.New("connection refused after recount"))
					recounted = true
				}
				if lost && !recovered && !now().Before(returnTime) {
					wire.switchTo("")
					if row.withdraw {
						if err := s.SavePolicy(ctx, Policy{UserID: owner.ID}); err != nil {
							t.Fatal(err)
						}
					}
					availability.OK()
					recovered = true
					if row.outage > dvrLeaseFor {
						s.recorder.startDue(ctx)
						var generation string
						var until int64
						err := db.QueryRowContext(ctx, "SELECT generation,until_ms FROM livetv_dvr_leases WHERE job_id=?", job.ID).Scan(&generation, &until)
						if err != nil || generation != r.lease.Generation || until <= time.Now().UnixMilli() {
							t.Errorf("planner tick did not preserve the active attempt: generation %q, until %d, err %v", generation, until, err)
						}
					}
				}
				for next < numPieces && !now().Before(start.Add(time.Duration(next)*2*time.Second)) {
					publish()
				}
			}
			r.run(ctx)
			if row.recount && !recounted {
				t.Fatal("storage was never recounted before the next cut")
			}
			wire.switchTo("")
			availability.OK()
			rec, err := s.recorder.store.RecordingForJob(ctx, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := s.recorder.store.DeleteRecording(ctx, rec.ID); err != nil {
					t.Error(err)
				}
			}()
			got, _ := os.ReadFile(rec.Path)
			expected := numPieces
			status := dvr.JobCompleted
			if row.reserve {
				status = dvr.JobPartial
				expected = int(reserveAt.Sub(start) / (2 * time.Second))
			}
			if row.folder {
				if _, err := os.Stat(olderPath); err != nil {
					t.Errorf("the recorder removed the old recording during the outage: %v", err)
				}
				total, err := s.recorder.store.RecordingFolderBytes(ctx)
				if err != nil || total <= settings.MaxBytes {
					t.Errorf("completed recording should have exceeded the cap: %d, %v", total, err)
				}
				if err := s.recorder.sweepStorage(ctx); err != nil {
					t.Fatal(err)
				}
				if total, err = s.recorder.store.RecordingFolderBytes(ctx); err != nil || total != rec.SizeBytes || total > settings.MaxBytes {
					t.Errorf("ordinary cleanup left %d bytes, want %d: %v", total, rec.SizeBytes, err)
				}
			}
			if row.withdraw {
				status = dvr.JobPartial
				job, err := s.recorder.store.Job(ctx, job.ID)
				if err != nil || job.Reason != "the viewer can no longer record Live TV" {
					t.Errorf("withdrawn permission: job reason %q, err %v", job.Reason, err)
				}
			}
			var want strings.Builder
			for n := range expected {
				want.WriteString(piece(n))
			}
			if rec.Status != status || string(got) != want.String() || rec.SizeBytes != int64(want.Len()) || tunes != 1 {
				t.Errorf("status %s, checkpoint %d, %d tunes and %d file bytes, want %s, %d source bytes once in one tune",
					rec.Status, rec.SizeBytes, tunes, len(got), status, want.Len())
			}
		})
	}
}

func TestDVRStandaloneFileError(t *testing.T) {
	mockDVRFreeSpace(t)
	dir := t.TempDir()
	s := testService(t, Options{DVR: func() DVRSettings { return DVRSettings{Dir: dir} }})
	path := dir + "/saved.partial"
	first, next := []byte("first piece|"), []byte("second piece|")
	if err := os.WriteFile(path, first, 0o600); err != nil {
		t.Fatal(err)
	}
	// The existing file is readable but the descriptor refuses a new piece.
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	r := &dvrRecorder{d: s.recorder}
	r.offline.Store(true)
	saved := dvr.Recording{SizeBytes: int64(len(first)), Capture: &dvr.CaptureProgress{}}
	before := dvrProgress{bytes: saved.SizeBytes}
	after := dvrProgress{bytes: before.bytes + int64(len(next))}
	err = r.appendWithLease(t.Context(), file, &saved, before, after, nil, next)
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || dvrDatabaseError(err) {
		t.Fatalf("a file write error was treated as database downtime: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(first) || saved.SizeBytes != before.bytes {
		t.Fatalf("saved prefix %q, checkpoint %d, error %v", got, saved.SizeBytes, err)
	}
}
