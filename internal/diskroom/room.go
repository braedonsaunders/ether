// Package diskroom bounds what waits in memory for the cache disk. Usenet and debrid
// share one room, so a slow disk costs a server its size once.
package diskroom

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/hoststat"
)

// ErrBehind says that a piece is not stored because the cache disk had no time for it,
// and that nobody waits to store it later.
var ErrBehind = errors.New("the cache disk is behind")

const (
	maxBytes = 128 << 20
	// maxPieces at most wait, however small they are.
	maxPieces = 256
	logEvery  = time.Minute
)

// Room is what may wait for the cache disk.
type Room struct {
	log *slog.Logger

	mu      sync.Mutex
	bytes   int64
	pieces  int
	changed chan struct{} // closed when a piece is written
	since   time.Time     // since when something waits without a break
	written int64         // since then
	skipped int           // since the last log line
	logged  time.Time
}

func New(log *slog.Logger) *Room {
	if log == nil {
		log = slog.Default()
	}
	return &Room{log: log, changed: make(chan struct{})}
}

// Waiting returns the bytes that wait for the disk or are being written.
func (r *Room) Waiting() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bytes
}

// Try takes room for a piece until release is called. It returns nil when the disk is
// behind: a player gets its piece all the same, and it is not kept.
func (r *Room) Try(size int64) (release func()) {
	release, _ = r.try(size, false)
	return release
}

// TryKept is Try for what is fetched only to be kept: it leaves half of the room to what
// is played.
func (r *Room) TryKept(size int64) (release func()) {
	release, _ = r.try(size, true)
	return release
}

// Wait is TryKept that waits for room.
func (r *Room) Wait(ctx context.Context, size int64) (release func(), err error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, changed := r.try(size, true)
		if release != nil {
			return release, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (r *Room) try(size int64, half bool) (release func(), changed <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	budget, most := min(maxBytes, hoststat.OptionalMemoryLimit()/32), maxPieces
	if half {
		budget, most = budget/2, most/2
	}
	// An unusually large piece can still be written on its own.
	if r.bytes != 0 && (size > budget-r.bytes || r.pieces >= most) {
		return nil, r.changed
	}
	if r.bytes == 0 {
		r.since, r.written = time.Now(), 0
	}
	r.bytes += size
	r.pieces++
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.bytes -= size
		r.pieces--
		r.written += size
		close(r.changed)
		r.changed = make(chan struct{})
	}, nil
}

// Skipped counts a piece that was not kept, and says so in the log once a minute with
// what the disk writes and what is played, in bytes a second.
func (r *Room) Skipped(played func() int64) {
	now := time.Now()
	r.mu.Lock()
	r.skipped++
	if now.Sub(r.logged) < logEvery {
		r.mu.Unlock()
		return
	}
	skipped := r.skipped
	r.skipped, r.logged = 0, now
	var writes float64
	if d := now.Sub(r.since).Seconds(); d > 0 {
		writes = float64(r.written) / d
	}
	r.mu.Unlock()
	r.log.Warn("the cache disk is slower than what is played: playback goes on without keeping these pieces",
		"pieces", skipped, "diskMBps", mbps(writes), "playbackMBps", mbps(float64(played())))
}

func mbps(bytesPerSecond float64) float64 { return float64(int64(bytesPerSecond/1e5)) / 10 }
