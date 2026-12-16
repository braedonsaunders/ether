package store

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/debuggate"
)

const (
	slowQueryWindow  = 10 * time.Minute
	maxSlowShapes    = 256
	maxSlowSummaries = 8
)

type slowShape struct {
	op, verb, hash string
}

type slowTally struct {
	count int64
	peak  time.Duration
}

func (t *slowTally) add(d time.Duration) {
	t.count++
	t.peak = max(t.peak, d)
}

var slowQueries struct {
	sync.Mutex
	shapes map[slowShape]*slowTally
	other  slowTally
}

func logSlowQuery(ctx context.Context, op, query string, d time.Duration) {
	if d < slowQueryThreshold || !slowSignalsEnabled(ctx) {
		return
	}
	log := storeLog()
	verb, hash := sqlFingerprint(query)
	key := slowShape{op, verb, hash}

	slowQueries.Lock()
	first := slowQueries.shapes == nil
	if first {
		slowQueries.shapes = make(map[slowShape]*slowTally)
		time.AfterFunc(slowQueryWindow, flushSlowQueries)
	}
	tally := slowQueries.shapes[key]
	if tally == nil && len(slowQueries.shapes) < maxSlowShapes {
		tally = new(slowTally)
		slowQueries.shapes[key] = tally
	}
	if tally == nil {
		tally = &slowQueries.other
	}
	tally.add(d)
	slowQueries.Unlock()

	// Keep an immediate signal for a single isolated stall.
	if first {
		writeSlowQuery(log, debuggate.Enabled(ctx, log), key, slowTally{1, d}, false)
	}
}

func flushSlowQueries() {
	slowQueries.Lock()
	shapes, other := slowQueries.shapes, slowQueries.other
	slowQueries.shapes, slowQueries.other = nil, slowTally{}
	slowQueries.Unlock()

	if len(shapes) == 1 && other.count == 0 {
		for _, tally := range shapes {
			if tally.count == 1 {
				return
			}
		}
	}
	log := storeLog()
	detailed := debuggate.Enabled(context.Background(), log)
	if !detailed {
		for _, tally := range shapes {
			other.count += tally.count
			other.peak = max(other.peak, tally.peak)
		}
	} else {
		keys := make([]slowShape, 0, len(shapes))
		for key := range shapes {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			left, right := shapes[keys[i]], shapes[keys[j]]
			if left.count != right.count {
				return left.count > right.count
			}
			return left.peak > right.peak
		})
		for i, key := range keys {
			tally := *shapes[key]
			if i < maxSlowSummaries {
				writeSlowQuery(log, true, key, tally, true)
				continue
			}
			other.count += tally.count
			other.peak = max(other.peak, tally.peak)
		}
	}
	if other.count > 0 {
		writeSlowQuery(log, false, slowShape{}, other, true)
	}
}

func writeSlowQuery(log *slog.Logger, detailed bool, key slowShape, tally slowTally, summary bool) {
	attrs := []any{"duration", tally.peak, "count", tally.count}
	if summary {
		attrs = append(attrs, "window", slowQueryWindow)
	}
	if detailed {
		attrs = append(attrs, "op", key.op, "sql_op", key.verb, "sql_hash", key.hash)
	}
	log.Debug("store: slow query", attrs...)
}
