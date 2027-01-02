package livetv

import (
	"bytes"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDVRStandaloneAppendsShareDiskReserve(t *testing.T) {
	dir := t.TempDir()
	previous := dvrDiskUsage
	free := dvrDiskFloor + 10
	dvrDiskUsage = func(string) (int64, int64, error) { return dvrDiskFloor * 2, free, nil }
	defer func() { dvrDiskUsage = previous }()
	s := testService(t, Options{DVR: func() DVRSettings { return DVRSettings{Dir: dir} }})
	finish, err := s.recorder.reserveDVRDisk("first.ts", 6, false)
	if err != nil {
		t.Fatal(err)
	}
	if release, err := s.recorder.reserveDVRDisk("second.ts", 5, true); !errors.Is(err, syscall.ENOSPC) {
		if release != nil {
			release()
		}
		t.Fatalf("another append spent the same space: %v", err)
	}
	free -= 4
	finish()
	release, err := s.recorder.reserveDVRDisk("second.ts", 6, true)
	if err != nil {
		t.Fatalf("the next append could not use the remaining space: %v", err)
	}
	release()
}

type dvrBudgetFixtureFile struct {
	*os.File
	before func()
	after  func()
	free   *atomic.Int64
}

func (f *dvrBudgetFixtureFile) Write(p []byte) (int, error) {
	if f.before != nil {
		f.before()
	}
	n, err := f.File.Write(p)
	f.free.Add(-int64(n))
	if f.after != nil {
		f.after()
	}
	return n, err
}

func (f *dvrBudgetFixtureFile) Truncate(size int64) error {
	info, err := f.File.Stat()
	if err != nil {
		return err
	}
	if err := truncateDVRFile(f.File, size, func(work func() error) error { return work() }); err != nil {
		return err
	}
	f.free.Add(info.Size() - size)
	return nil
}

func TestDVRTwoNodesUseOneVolumeReserveWhenFlushing(t *testing.T) {
	for _, row := range []struct {
		name                 string
		cutSession, shutdown bool
	}{
		{name: "volume reserve"},
		{name: "session cut between pieces", cutSession: true},
		{name: "session cut before shutdown flush", cutSession: true, shutdown: true},
	} {
		t.Run(row.name, func(t *testing.T) { testTwoDVRFlushes(t, row.cutSession, row.shutdown) })
	}
}

func testTwoDVRFlushes(t *testing.T, cutSession, shutdown bool) {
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
	t.Cleanup(func() { db.Close() })
	peerDB := dvrOutagePeerPool(t, db, rawURL)
	previous := dvrDiskUsage
	var free atomic.Int64
	free.Store(dvrDiskFloor + 10<<20)
	dvrDiskUsage = func(string) (int64, int64, error) { return dvrDiskFloor * 2, free.Load(), nil }
	defer func() { dvrDiskUsage = previous }()
	dir, now := t.TempDir(), time.Now()
	type writer struct {
		*dvrRecorder
		file         *os.File
		rec          dvr.Recording
		prog         dvrProgress
		releaseClaim func()
	}
	opts := Options{DB: db, Clustered: func() bool { return true },
		DVR: func() DVRSettings { return DVRSettings{Dir: dir, Placed: true} }}
	a := testService(t, opts)
	opts.DB = peerDB
	b := testService(t, opts)
	makeWriter := func(node *Service, id string, parts ...int) writer {
		t.Helper()
		job := dvr.Job{ID: id, UserID: 1, Programme: dvr.Programme{
			ID: id, ChannelID: "fixture", Title: "Programme", Start: now, End: now.Add(time.Minute),
		}}
		if err := node.recorder.store.InsertJob(ctx, &job); err != nil {
			t.Fatal(err)
		}
		r := &dvrRecorder{d: node.recorder, job: job}
		releaseClaim := claimDVRFixture(t, r)
		rec, file, err := r.open(ctx)
		if err != nil || file == nil {
			t.Fatalf("open recording: %v", err)
		}
		t.Cleanup(func() { file.Close() })
		first := dvrProgress{bytes: 6, duration: 2 * time.Second,
			capture: dvr.CaptureProgress{End: now.Add(2 * time.Second)}}
		if _, err := r.writeProgress(ctx, file, &rec, first, 0, []byte("first|")); err != nil {
			t.Fatal(err)
		}
		r.beginOutage()
		next := first
		for i, size := range parts {
			next.bytes += int64(size)
			if err := r.bufferPieces(first, nil, bytes.Repeat([]byte{byte('A' + i)}, size)); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(r.releaseBufferedPieces)
		return writer{dvrRecorder: r, file: file, rec: rec, prog: next, releaseClaim: releaseClaim}
	}
	firstParts := []int{6 << 20}
	if cutSession {
		firstParts = []int{1 << 20, 5 << 20}
	}
	first := makeWriter(a, "first-node", firstParts...)
	defer first.releaseClaim()
	defer wire.switchTo("")
	second := makeWriter(b, "second-node", 6<<20)
	defer second.releaseClaim()
	var normal writer
	if !cutSession {
		normal = makeWriter(b, "normal-node")
		defer normal.releaseClaim()
		normal.buffer.until = time.Time{}
	}
	owner := &core.User{ID: 1, IsOwner: true}
	started, proceed := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(proceed) })
	defer unblock()
	pause := sync.OnceFunc(func() {
		close(started)
		<-proceed
	})
	current := &dvrBudgetFixtureFile{File: first.file, free: &free, before: pause}
	if cutSession {
		current.before, current.after = nil, pause
	}
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() { firstDone <- first.saveOfflineProgress(ctx, owner, current, &first.rec, first.prog) }()
	select {
	case <-started:
	case err := <-firstDone:
		t.Fatalf("first node could not reserve the volume: %v", err)
	case <-time.After(5 * time.Second):
		unblock()
		<-firstDone
		t.Fatal("first node did not reach its file write")
	}
	if cutSession {
		wire.switchTo("refused")
	} else {
		unlock, held, err := store.TrySessionLock(ctx, b.o.DB, dvr.StorageCleanupLock)
		if unlock != nil {
			unlock()
		}
		if err != nil || held {
			t.Errorf("cleanup acquired the volume during a shared flush: held %v, %v", held, err)
		}
		next := normal.prog
		next.bytes++
		if err := normal.appendWithLease(ctx, normal.file, &normal.rec, normal.prog, next, nil, []byte("n")); err != nil {
			t.Errorf("ordinary append waited for an unrelated buffered write: %v", err)
		}
	}
	other := &dvrBudgetFixtureFile{File: second.file, free: &free}
	go func() { secondDone <- second.saveOfflineProgress(ctx, owner, other, &second.rec, second.prog) }()
	var errSecond error
	if cutSession {
		select {
		case errSecond = <-secondDone:
		case <-time.After(4 * time.Second):
			unblock()
			<-firstDone
			<-secondDone
			t.Fatal("the peer could not obtain the volume lock after the wire cut")
		}
		unblock()
		errFirst := <-firstDone
		if errFirst == nil || errSecond != nil || free.Load() != dvrDiskFloor+3<<20 {
			t.Fatalf("a writer continued after losing its volume lock: first %v, second %v, remaining %d",
				errFirst, errSecond, free.Load()-dvrDiskFloor)
		}
		wire.switchTo("")
		// Allow this writer to complete the buffered batch. Its first
		// piece remains on disk from the failed transaction.
		// Other activity frees enough disk for it to finish the batch.
		free.Add(2 << 20)
		if shutdown {
			errFirst = first.saveOfflineProgressUntil(ctx, owner, current, &first.rec, first.prog, time.Now().Add(dvrDatabaseWait))
		} else {
			errFirst = first.saveOfflineProgress(ctx, owner, current, &first.rec, first.prog)
		}
		want := append(append([]byte("first|"), bytes.Repeat([]byte("A"), firstParts[0])...), bytes.Repeat([]byte("B"), firstParts[1])...)
		got, readErr := os.ReadFile(first.rec.Path + dvrPartialSuffix)
		saved, sqlErr := b.recorder.store.RecordingForJob(ctx, first.job.ID)
		if errFirst != nil || readErr != nil || sqlErr != nil || !bytes.Equal(got, want) || saved.SizeBytes != int64(len(want)) {
			t.Fatalf("recovered partial: file %d, want %d, checkpoint %d, errors %v, %v, %v",
				len(got), len(want), saved.SizeBytes, errFirst, readErr, sqlErr)
		}
		return
	}
	select {
	case errSecond = <-secondDone:
		unblock()
	case <-time.After(250 * time.Millisecond):
		unblock()
		errSecond = <-secondDone
	}
	if err := <-firstDone; err != nil {
		t.Errorf("first node could not flush its reserved bytes: %v", err)
	}
	if !errors.Is(errSecond, syscall.ENOSPC) || free.Load() < dvrDiskFloor {
		t.Fatalf("two nodes spent one volume reserve: second error %v, remaining above floor %d", errSecond, free.Load()-dvrDiskFloor)
	}
}
