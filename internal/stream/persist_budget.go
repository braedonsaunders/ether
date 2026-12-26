package stream

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/hoststat"
)

// errCacheBehind is the putErr of an article a reader got that the cache disk
// had no time for: it is not stored, and nobody waits to store it later.
var errCacheBehind = errors.New("stream: the cache disk is behind")

// cacheBehindLogEvery bounds the log line about a cache disk that is too slow.
const cacheBehindLogEvery = time.Minute

// maxPersisting articles at most wait for the disk, however small they are.
const maxPersisting = 256

// tryReserveSegmentWriteLocked charges a decoded article until the cache disk has taken
// it. Without room, or with half without room in half of the budget, it returns
// no release, and a channel that closes when a write ends.
// e.mu must be held.
func (e *Engine) tryReserveSegmentWriteLocked(size int64, half bool) (release func(), room <-chan struct{}) {
	budget := min(128<<20, hoststat.OptionalMemoryLimit()/32)
	if half {
		budget /= 2
	}
	// An unusually large article can still be written on its own.
	if e.persistBytes != 0 && (size > budget-e.persistBytes || e.persisted >= maxPersisting) {
		return nil, e.persistRoom
	}
	if e.persistBytes == 0 {
		e.persistSince, e.persistDone = time.Now(), 0
	}
	e.persistBytes += size
	e.persisted++
	return func() {
		e.mu.Lock()
		e.persistBytes -= size
		e.persisted--
		e.persistDone += size
		close(e.persistRoom)
		e.persistRoom = make(chan struct{})
		e.mu.Unlock()
	}, nil
}

// waitReserveSegmentWrite waits for room. Only what is fetched just to be kept
// waits for the disk, holding neither a connection nor more than half of the
// budget; a reader never does.
func (e *Engine) waitReserveSegmentWrite(ctx context.Context, size int64) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e.mu.Lock()
		release, room := e.tryReserveSegmentWriteLocked(size, true)
		e.mu.Unlock()
		if release != nil {
			return release, nil
		}
		select {
		case <-room:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// noteCacheBehind counts an article that was not kept, and says so in the log
// with what the disk writes and what is played.
func (e *Engine) noteCacheBehind() {
	now := time.Now()
	e.mu.Lock()
	e.cacheSkipped++
	if now.Sub(e.cacheBehindLogged) < cacheBehindLogEvery {
		e.mu.Unlock()
		return
	}
	skipped := e.cacheSkipped
	e.cacheSkipped, e.cacheBehindLogged = 0, now
	var writes float64
	if d := now.Sub(e.persistSince).Seconds(); d > 0 {
		writes = float64(e.persistDone) / d
	}
	e.mu.Unlock()
	var plays int64
	e.playSources.Range(func(k, _ any) bool {
		plays += k.(*source).playRate.Load()
		return true
	})
	e.log.Warn("the cache disk is slower than what is played: playback goes on without keeping these articles",
		"articles", skipped, "diskMBps", mbps(writes), "playbackMBps", mbps(float64(plays)))
}

func mbps(bytesPerSecond float64) float64 { return float64(int64(bytesPerSecond/1e5)) / 10 }
