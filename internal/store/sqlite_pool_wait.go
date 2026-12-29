package store

import (
	"cmp"
	"fmt"
	"slices"
	"time"
)

const (
	// poolWaitTold is how long somebody waits for a connection before the log says who has them.
	poolWaitTold = 3 * time.Second
	// poolWaitQuiet is how long it then says nothing more.
	poolWaitQuiet = time.Minute
	poolWaitReads = 5
)

// tellLongWait writes who has the connections once the caller has waited poolWaitTold. The
// wait is over when done is called.
func (p *sqliteConns) tellLongWait(writer, saves bool) (done func()) {
	since := time.Now()
	timer := time.AfterFunc(poolWaitTold, func() {
		now := time.Now()
		if last := p.waitTold.Load(); last != 0 && now.Sub(time.Unix(0, last)) < poolWaitQuiet || !p.waitTold.CompareAndSwap(last, now.UnixNano()) {
			return
		}
		p.mu.Lock()
		line := []any{"waited", now.Sub(since), "writer", writer, "saves", saves, "in_use", p.live - len(p.idle) - p.coming,
			"idle", len(p.idle), "opening", p.coming, "waiting", p.waiting.Len(), "most", p.capacity}
		p.mu.Unlock()
		storeLog().Warn("store: somebody waits long for a connection to the database", append(line, "reads", p.gate.longestReads(now))...)
	})
	return func() { timer.Stop() }
}

// longestReads names the statements that read longest on any connection to the file.
func (g *writeGate) longestReads(now time.Time) (names []string) {
	if g == nil {
		return nil
	}
	var reads []*openRead
	g.conns.Range(func(c, _ any) bool {
		if read := c.(*sqliteConn).reading.Load(); read != nil {
			reads = append(reads, read)
		}
		return true
	})
	slices.SortFunc(reads, func(a, b *openRead) int { return cmp.Compare(a.since.UnixNano(), b.since.UnixNano()) })
	for _, read := range reads[:min(len(reads), poolWaitReads)] {
		names = append(names, fmt.Sprintf("%v %.160s", now.Sub(read.since).Round(time.Millisecond), readName(read.query)))
	}
	return names
}
