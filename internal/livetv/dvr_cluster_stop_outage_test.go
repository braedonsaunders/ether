package livetv

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func dvrOutagePeerPool(t *testing.T, db *sql.DB, address string) *sql.DB {
	t.Helper()
	var schema string
	if err := db.QueryRowContext(t.Context(), "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	endpoint, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	q := endpoint.Query()
	q.Set("search_path", schema)
	endpoint.RawQuery = q.Encode()
	// A recorder needs a query connection while the cleanup lease is held
	// on the separate lock pool.
	peer, _, err := store.OpenWith(t.Context(), store.Options{URL: endpoint.String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })
	return peer
}

func TestDVRClusterShutdownWithBufferedPieces(t *testing.T) {
	rawURL := os.Getenv(store.TestPostgresEnv)
	if rawURL == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	wire, proxy := newDVRDatabaseWire(t, rawURL)
	db, err := store.OpenTestPostgres(ctx, proxy)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxIdleConns(0)
	t.Cleanup(func() { db.Close() })
	peerDB := dvrOutagePeerPool(t, db, rawURL)
	mockDVRFreeSpace(t)
	for _, row := range []struct {
		name                                                                      string
		withdraw, regranted, stopWhileWaiting, dropDuringStop, drains, volumeFree bool
	}{
		{name: "peer continues after shutdown"},
		{name: "permission withdrawn during shutdown", withdraw: true},
		{name: "permission restored during session close", withdraw: true, regranted: true},
		{name: "explicit stop while replay waits", stopWhileWaiting: true},
		{name: "explicit stop waits for SQL to return", stopWhileWaiting: true, dropDuringStop: true},
		{name: "explicit stop drains when the volume is freed", stopWhileWaiting: true, drains: true},
		{name: "explicit stop drains before the next poll", stopWhileWaiting: true, drains: true, volumeFree: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			now, advance := dvrTestClock()
			start, dir := now(), t.TempDir()
			viewer := &core.User{ID: 7}
			node := func(db *sql.DB) *Service {
				return testService(t, Options{DB: db, Now: now, Clustered: func() bool { return true },
					WorkAllowed: func() bool { return false }, Database: store.NewAvailability(now),
					DVR:       func() DVRSettings { return DVRSettings{Dir: dir, Placed: true} },
					InputUser: func(context.Context) (*core.User, error) { return viewer, nil }})
			}
			first, peer := node(db), node(peerDB)
			if err := first.SavePolicy(ctx, Policy{UserID: viewer.ID, Record: true}); err != nil {
				t.Fatal(err)
			}
			id := strings.ReplaceAll(row.name, " ", "-")
			channel, err := first.SaveChannel(ctx, Channel{ID: id, Name: "Programme", Number: "1", Kind: "iptv",
				Enabled: true, StreamURL: "http://example.invalid/live"})
			if err != nil {
				t.Fatal(err)
			}
			// The real cluster bus tells a peer when the lineup changes.
			peer.LineupWritten(ctx)
			if !peer.Enabled() {
				t.Fatal("the peer did not see the shared channel")
			}
			job := dvr.Job{ID: id, UserID: viewer.ID, Programme: dvr.Programme{
				ID: id, ChannelID: channel.ID, Title: "Programme", Start: start, End: start.Add(8 * time.Second),
			}}
			if row.stopWhileWaiting {
				job.Programme.End = start.Add(2 * time.Minute)
			}
			if err := first.recorder.store.InsertJob(ctx, &job); err != nil {
				t.Fatal(err)
			}
			runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			defer wire.switchTo("")
			tl := newOwnedTimeline("DVR shutdown", first.logger(), now, 0, nil)
			tl.lastPDT, tl.target = start, 2*time.Second
			publish := func(piece string, n int) {
				tl.mu.Lock()
				defer tl.mu.Unlock()
				tl.publishLocked(&ownedSegment{data: []byte(piece), dur: 2 * time.Second, ext: "ts"},
					start.Add(time.Duration(n)*2*time.Second))
			}
			publish("first|", 1)
			var completedPhase, tunes int
			var releaseVolume func()
			var droppedDuringStop, restoredDuringStop atomic.Bool
			stopReturned := make(chan struct{})
			tune := func(s *Service) {
				s.recorder.tune = func(ctx context.Context, _ *core.User, _ string, caps core.ClientCaps, client string) (SessionInfo, error) {
					tunes++
					if row.stopWhileWaiting && tunes > 1 {
						cancel()
						return SessionInfo{}, ErrDVRNotAllowed
					}
					if s == first {
						s.recorder.mu.Lock()
						r := s.recorder.active[id]
						s.recorder.mu.Unlock()
						r.waitFor = func(ctx context.Context, wait time.Duration) {
							advance(ctx, wait)
							switch completedPhase {
							case 0:
								wire.switchTo("refused")
								first.o.Database.Fail(errors.New("connection refused"))
								publish("second|", 2)
							case 1:
								if r.buffer.bytes != int64(len("second|")) {
									t.Errorf("expected a buffered piece, got %d bytes", r.buffer.bytes)
								}
								wire.switchTo("")
								first.o.Database.OK()
								if row.withdraw {
									if err := peer.SavePolicy(t.Context(), Policy{UserID: viewer.ID}); err != nil {
										t.Error(err)
									}
								}
								if row.volumeFree {
									if _, err := first.DVRCancelJob(t.Context(), viewer, id); err != nil {
										t.Errorf("Stop failed before the next replay poll: %v", err)
									}
								} else if row.stopWhileWaiting {
									unlock, acquired, err := store.TrySessionLock(t.Context(), peerDB, dvr.StorageCleanupLock)
									if err != nil || !acquired {
										t.Errorf("hold the volume through replay: %v, %v", acquired, err)
										cancel()
									} else {
										releaseVolume = sync.OnceFunc(unlock)
										go func() {
											defer close(stopReturned)
											deadline := time.Now().Add(time.Second)
											for time.Now().Before(deadline) {
												var waiting bool
												err := peerDB.QueryRowContext(t.Context(), `SELECT EXISTS (
SELECT FROM pg_locks WHERE locktype='advisory' AND NOT granted AND objsubid=1
AND ((CAST(classid AS BIGINT)<<32)|CAST(objid AS BIGINT))=?)`, store.LockHash(dvr.StorageCleanupLock)).Scan(&waiting)
												if err == nil && waiting {
													if _, err := first.DVRCancelJob(t.Context(), viewer, id); err != nil {
														t.Errorf("Stop failed during replay: %v", err)
													}
													if row.drains {
														// Let the first SQL attempt time out,
														// leaving the recorder to retry its drain.
														time.Sleep(dvrDatabaseWait + 250*time.Millisecond)
														releaseVolume()
														return
													}
													advance(t.Context(), dvrBufferFor)
													if row.dropDuringStop {
														wire.switchTo("refused")
														droppedDuringStop.Store(true)
													}
													return
												}
												time.Sleep(10 * time.Millisecond)
											}
											t.Error("the recorder did not wait for the volume")
											cancel()
										}()
									}
								} else if !row.regranted {
									cancel()
								}
							default:
								// Capture uses the cancelled recorder context.
								// Finalizing an explicit stop retries on the
								// still-live service context.
								if ctx.Err() == nil && droppedDuringStop.Load() && !restoredDuringStop.Swap(true) {
									// A disconnected SQL session can stay
									// blocked until the peer releases the lock.
									releaseVolume()
									wire.switchTo("")
									first.o.Database.OK()
								}
							}
							completedPhase++
						}
					}
					release := func() {
						if s == first && row.regranted {
							if err := peer.SavePolicy(t.Context(), Policy{UserID: viewer.ID, Record: true}); err != nil {
								t.Error(err)
							}
						}
					}
					ss := &session{info: SessionInfo{ID: client, Channel: channel, UserID: viewer.ID, StartedAt: now()},
						ctx: ctx, user: *viewer, caps: caps, ready: true, last: now(), owned: &ownedLease{tl: tl, release: release}}
					s.mu.Lock()
					s.sessions[ss.info.ID] = ss
					s.mu.Unlock()
					return ss.info, nil
				}
			}
			tune(first)
			tune(peer)
			first.recorder.startJob(runCtx, id)
			first.wg.Wait()
			if row.stopWhileWaiting {
				if releaseVolume != nil {
					<-stopReturned
					releaseVolume()
				}
				if row.dropDuringStop && !restoredDuringStop.Load() {
					wire.switchTo("")
					t.Fatal("the stopped recorder did not retry finalization after losing SQL")
				}
				first.recorder.startDue(runCtx)
				first.wg.Wait()
				j, err := first.recorder.store.Job(ctx, id)
				if err != nil || tunes != 1 || j.Status != dvr.JobPartial {
					t.Fatalf("Stop left job %s after %d tunes: %v", j.Status, tunes, err)
				}
				want := "first|"
				if row.drains {
					want += "second|"
					if j.Reason == "writing the file failed" {
						t.Error("Stop reported a file error after draining")
					}
				}
				rec, err := first.recorder.store.RecordingForJob(ctx, id)
				data, readErr := os.ReadFile(rec.Path)
				if err != nil || readErr != nil || string(data) != want || rec.SizeBytes != int64(len(data)) {
					t.Fatalf("Stop wrote beyond the saved checkpoint: %q, %d, %v and %v", data, rec.SizeBytes, err, readErr)
				}
				return
			}
			if completedPhase < 2 {
				t.Fatal("the first node did not hold a piece through the outage")
			}
			saved, err := peer.recorder.store.RecordingForJob(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if row.withdraw {
				j, err := peer.recorder.store.Job(ctx, id)
				data, readErr := os.ReadFile(saved.Path)
				if err != nil || readErr != nil || j.Status != dvr.JobPartial || j.Reason != "the viewer can no longer record Live TV" ||
					string(data) != "first|" {
					t.Fatalf("permission denial: status %s, reason %q, file %q, errors %v and %v", j.Status, j.Reason, data, err, readErr)
				}
				return
			}
			if saved.Status != dvr.JobRecording || saved.SizeBytes != int64(len("first|second|")) {
				t.Fatalf("shutdown finalized or lost the checkpoint: status %s, %d bytes", saved.Status, saved.SizeBytes)
			}
			publish("third|", 3)
			publish("fourth|", 4)
			r := &dvrRecorder{d: peer.recorder, job: job, userID: viewer.ID, waitFor: advance}
			defer claimDVRFixture(t, r)()
			r.run(ctx)
			saved, err = peer.recorder.store.RecordingForJob(ctx, id)
			data, readErr := os.ReadFile(saved.Path)
			if err != nil || readErr != nil || saved.Status != dvr.JobCompleted || string(data) != "first|second|third|fourth|" {
				j, jobErr := peer.recorder.store.Job(ctx, id)
				t.Fatalf("peer did not continue the same recording: status %s, reason %q, file %q, errors %v, %v and %v",
					saved.Status, j.Reason, data, err, readErr, jobErr)
			}
		})
	}
}
