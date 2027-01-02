package debrid

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

// blockWrite is a block on its way to the disk. Until it is there, or the disk had no
// time for it, readers find it here.
type blockWrite struct {
	data []byte
	done chan struct{}
}

// keepOnlyKey marks a run that is fetched for nothing but to be kept.
type keepOnlyKey struct{}

func withKeepOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, keepOnlyKey{}, true)
}

func isKeepOnly(ctx context.Context) bool {
	v, _ := ctx.Value(keepOnlyKey{}).(bool)
	return v
}

// publish gives a fetched block to its readers and stores it beside the loop that
// reads the server's answer. Nobody waits for the disk here: anybody can have joined
// the run and want one of its later blocks. When the disk is behind, the block isn't
// kept, and it reports that a run which is only fetched to be kept should end: its
// caller waits for room, without a connection, and asks for the rest then (keep).
func (f *remoteFile) publish(ctx context.Context, idx int64, fl *blockFlight, mode fetchMode) (goOn bool) {
	if f.e.passThrough() {
		if core.IsAwaitedTextRun(ctx) {
			f.bmu.Lock()
			if !f.memoryIdle { // or the film was closed meanwhile
				if f.text == nil {
					f.text = lru.New(lru.Options[int64, []byte]{MaxEntries: awaitedTextMemory, Cost: blockMemoryCost})
				}
				f.text.Add(idx, fl.data) // its reader comes for it a little later
			}
			f.bmu.Unlock()
		}
		f.finish(ctx, idx, fl, mode)
		return true
	}
	size, kept := int64(cap(fl.data)), isKeepOnly(ctx)
	w := &blockWrite{data: fl.data, done: make(chan struct{})}
	f.bmu.Lock()
	if f.writing == nil {
		f.writing = map[int64]*blockWrite{}
	}
	f.writing[idx] = w
	f.bmu.Unlock()
	f.finish(ctx, idx, fl, mode)
	var release func()
	if kept {
		release = f.e.diskRoom.TryKept(size)
	} else {
		release = f.e.diskRoom.Try(size)
	}
	if release == nil || !f.e.beginWrite() {
		if release != nil {
			release()
		} else if !kept {
			f.e.diskRoom.Skipped(f.e.playedRate)
			f.bmu.Lock()
			f.memPutLocked(idx, w.data) // a prefetch leaves its blocks to the disk otherwise
			f.bmu.Unlock()
		}
		f.written(idx, w)
		return !kept
	}
	go func() {
		defer f.e.diskWrites.Done()
		defer release()
		defer f.written(idx, w)
		f.store(idx, w.data)
	}()
	return true
}

// endRun retires what a run has not published. Whoever waits for one of its blocks
// asks again at once.
func (f *remoteFile) endRun(first int64, fls []*blockFlight, from int, reserve *reserveRun) {
	f.bmu.Lock()
	defer f.bmu.Unlock()
	if reserve != nil {
		f.endReserveLocked(reserve, first+int64(from), errRunCancelled, true)
		return
	}
	for j := from; j < len(fls); j++ {
		if idx := first + int64(j); f.flights[idx] == fls[j] {
			f.unclaimLocked(idx)
		}
		fls[j].err, fls[j].moved = errRunCancelled, true
		close(fls[j].done)
	}
}

// keep returns once a block that was fetched to be kept is on the disk, or can't be.
func (f *remoteFile) keep(ctx context.Context, idx int64, data []byte) {
	if !isKeepOnly(ctx) || f.e.passThrough() {
		return
	}
	if f.awaitWrite(ctx, idx) == nil && !f.onDisk(idx) {
		f.diskPut(ctx, idx, data)
	}
}

// beginWrite lets Close wait for a write. After Close nothing is written any more.
func (e *Engine) beginWrite() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return false
	}
	e.diskWrites.Add(1)
	return true
}

func (f *remoteFile) written(idx int64, w *blockWrite) {
	f.bmu.Lock()
	if f.writing[idx] == w {
		delete(f.writing, idx)
	}
	f.bmu.Unlock()
	close(w.done)
}

// awaitWrite waits while a block is on its way to the disk. Only what is fetched to be
// kept does.
func (f *remoteFile) awaitWrite(ctx context.Context, idx int64) error {
	f.bmu.Lock()
	w := f.writing[idx]
	f.bmu.Unlock()
	if w == nil {
		return nil
	}
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// diskPut stores a block that is only fetched to be kept.
func (f *remoteFile) diskPut(ctx context.Context, idx int64, data []byte) {
	if f.e.passThrough() {
		return
	}
	release, err := f.e.diskRoom.Wait(ctx, int64(cap(data)))
	if err != nil {
		return
	}
	defer release()
	f.store(idx, data)
}

// playedRate is what the open files need for their players, in bytes a second.
func (e *Engine) playedRate() (sum int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, f := range e.files {
		if f.playback.Load() > 0 {
			_, _, film := f.directCapacity()
			sum += int64(film)
		}
	}
	return sum
}
