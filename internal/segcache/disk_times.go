package segcache

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/debuggate"
)

// diskTimes keeps how long the cache disk takes, for one log line a minute while it is
// used. A report from a server with a slow disk says with it which step is the slow one.
type diskTimes struct {
	mu    sync.Mutex
	since time.Time
	steps [diskSteps]stepTime
}

type stepTime struct {
	n          int64
	total, max time.Duration
}

const (
	diskLook = iota // is a segment there?
	diskCreate
	diskWrite // the bytes and the close
	diskRename
	diskRead
	diskDelete
	diskSteps
)

const (
	diskTimesEvery = time.Minute
	// A disk with such times is told at the ordinary log level.
	slowDiskMean = 50 * time.Millisecond
	slowDiskMax  = 2 * time.Second
)

// noteDisk counts a step that began at began.
func (c *Cache) noteDisk(step int, began time.Time) {
	now := time.Now()
	took, d := now.Sub(began), &c.times
	d.mu.Lock()
	if d.since.IsZero() {
		d.since = began
	}
	s := &d.steps[step]
	s.n++
	s.total += took
	s.max = max(s.max, took)
	if now.Sub(d.since) < diskTimesEvery {
		d.mu.Unlock()
		return
	}
	steps, over := d.steps, now.Sub(d.since)
	d.steps, d.since = [diskSteps]stepTime{}, time.Time{}
	d.mu.Unlock()

	level, slow := slog.LevelDebug, false
	args := []any{"seconds", int(over.Seconds()), "writersNow", len(c.writers)}
	for i, name := range [diskSteps]string{"look", "create", "write", "rename", "read", "delete"} {
		s := steps[i]
		if s.n == 0 {
			continue
		}
		mean := s.total / time.Duration(s.n)
		slow = slow || mean >= slowDiskMean || s.max >= slowDiskMax
		args = append(args, name+"s", s.n, name+"Ms", mean.Milliseconds(), name+"MaxMs", s.max.Milliseconds())
	}
	if slow {
		level = slog.LevelInfo
	} else if !debuggate.Enabled(context.Background(), c.logger) {
		return
	}
	c.logger.Log(context.Background(), level, "cache disk times", args...)
}
