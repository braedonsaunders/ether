package playback

import (
	"context"
	"log/slog"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
)

// deliveryTimes says for one log line a minute what the responses of a film that plays as
// it is waited for: the source, or the player. A report about pauses shows with it on
// which side they began.
type deliveryTimes struct {
	since             time.Time
	bytes             int64
	source, player    time.Duration
	sourceMax, plyMax time.Duration
	limited           int // whole minutes in a row in which nearly all the time went to the source
}

const (
	deliveryTimesEvery = time.Minute
	// Waiting for the source for a sixth of the time is told at the ordinary log level
	// when less than this many times what the film needs was sent.
	slowSourceShare = 6
	slowSourceRate  = 1.2
	// A passage can need far more than the film on average. The second minute in a row
	// that is waited for the source nearly all the time is told, once in a row.
	limitedMinutes = 2
)

// level is the ordinary one when the film got too little because its source was late. A
// player that fills its buffer waits for the source, too, but gets more than it needs.
func (t deliveryTimes) level(over time.Duration, needs float64) slog.Level {
	if t.limited == limitedMinutes || t.source >= over/slowSourceShare && needs > 0 && float64(t.bytes) < needs*slowSourceRate*over.Seconds() {
		return slog.LevelInfo
	}
	return slog.LevelDebug
}

// noteDelivery counts a chunk that was waited for and then written.
func (m *Manager) noteDelivery(g *generation, n int, waited, wrote time.Duration) {
	s, now := g.sess, time.Now()
	s.speedMu.Lock()
	d := &s.deliveryTimes
	if d.since.IsZero() {
		d.since = now.Add(-waited - wrote)
	}
	d.bytes += int64(n)
	d.source += waited
	d.player += wrote
	d.sourceMax, d.plyMax = max(d.sourceMax, waited), max(d.plyMax, wrote)
	if now.Sub(d.since) < deliveryTimesEvery {
		s.speedMu.Unlock()
		return
	}
	over := now.Sub(d.since)
	if d.source < over*5/6 {
		d.limited = 0
	} else {
		d.limited++
	}
	t := *d
	*d = deliveryTimes{limited: t.limited}
	s.speedMu.Unlock()

	needs := mediaBps(g.infoSnapshot(), g.src.Size())
	level := t.level(over, needs)
	if level == slog.LevelDebug && !debuggate.Enabled(context.Background(), m.log) {
		return
	}
	var ready int64
	if src, ok := g.from().(core.BufferedSource); ok {
		ready = src.BufferedAhead()
	}
	asking := 0
	if src, ok := g.from().(core.SourceDeliveryReporter); ok {
		asking = src.SourceDelivery().InFlight
	}
	m.log.Log(context.Background(), level, "direct play delivery times", "session", s.id, "release", g.releaseID(),
		"seconds", int(over.Seconds()), "sentMB", t.bytes/1e6, "mbps", int64(float64(t.bytes)*8/1e6/over.Seconds()), "needsMbps", int64(needs*8/1e6),
		"waitedForSourceMs", t.source.Milliseconds(), "sourceMaxMs", t.sourceMax.Milliseconds(),
		"waitedForPlayerMs", t.player.Milliseconds(), "playerMaxMs", t.plyMax.Milliseconds(), "readyMB", ready/1e6, "asking", asking)
}
