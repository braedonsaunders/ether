package availability

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// written is what tells a stored row from the one before: on PostgreSQL also a row that
// was only locked, on SQLite how many rows were written at all.
func (x *episodeServer) written() (rows map[string]string, total int64) {
	x.t.Helper()
	ctx, state := x.t.Context(), "''"
	if store.DialectOf(x.svc.db) == store.Postgres {
		state = "ctid::text||' '||xmin::text||' '||xmax::text"
	} else if err := x.svc.db.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&total); err != nil {
		x.t.Fatal(err)
	}
	rows = map[string]string{}
	for _, query := range []string{
		`SELECT 'item '||id,CAST(seen_at AS TEXT)||' '||policy_digest||' '||payload||' '||` + state + ` FROM availability_feed_items`,
		`SELECT 'copy '||id||' '||CAST(rating_key AS TEXT),CAST(last_seen AS TEXT)||' '||CAST(revision AS TEXT)||' '||policy_digest||' '||payload||' '||` + state + ` FROM availability_releases`,
	} {
		found, err := x.svc.db.QueryContext(ctx, query)
		if err != nil {
			x.t.Fatal(err)
		}
		for found.Next() {
			var id, row string
			if err := found.Scan(&id, &row); err != nil {
				x.t.Fatal(err)
			}
			rows[id] = row
		}
		found.Close()
	}
	return rows, total
}

// A feed lists the same copies with every poll. Only what has something new to say is
// written, and the time of the others a few times a day.
func TestAPageThatIsReadAgainWritesNothing(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC))
	x.series(1, "Whole Orchard", "2026-12-16", "2026-12-17", "2026-12-18")
	x.series(2, "Copper Field", "2026-12-18")
	x.post("Whole.Orchard.S02.1080p.NF.WEB-DL.H.264-ORRIN")
	x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY")
	for n := range 20 {
		x.post(fmt.Sprintf("Unheard.Quarry.S01E%02d.1080p.WEB.H264-QUAY", n+1))
	}
	feed := x.FeedSources()[0]
	poll := func() (changed []string, total int64) {
		t.Helper()
		before, from := x.written()
		if err := x.svc.syncFeed(t.Context(), feed, true); err != nil {
			t.Fatal(err)
		}
		after, to := x.written()
		for id, row := range after {
			if before[id] != row {
				changed = append(changed, id)
			}
		}
		if len(before) > len(after) {
			t.Error("rows are gone")
		}
		return changed, to - from
	}
	began := x.now
	if first, _ := poll(); len(first) != 22+4 {
		t.Fatalf("the first time %d rows are written, want 22 items and 4 copies: %v", len(first), first)
	}
	quiet := func(why string) {
		t.Helper()
		// The poll itself is noted: when, and how far.
		if changed, total := poll(); len(changed) != 0 || total > 3 {
			t.Errorf("%s: %d writes, and these rows are new: %v", why, total, changed)
		}
	}
	x.now = x.now.Add(time.Hour)
	quiet("the same page")
	for i := range x.posts {
		x.posts[i].Grabs, x.posts[i].Seeders = 7+i, 3
	}
	x.now = x.now.Add(15 * time.Minute)
	quiet("only fetched more often")
	x.posts[1].Size++
	x.now = x.now.Add(15 * time.Minute)
	if changed, _ := poll(); len(changed) != 2 {
		t.Errorf("one copy is another one now, and these rows are new: %v", changed)
	}
	// A source can say later when a copy was posted.
	x.posts[1].UsenetDate = x.now.Add(-26 * time.Hour)
	x.now = x.now.Add(time.Minute)
	if changed, _ := poll(); len(changed) != 2 {
		t.Errorf("one copy has its posting time now, and these rows are new: %v", changed)
	}
	quiet("the posting time again")
	x.now = x.now.Add(seenAgainRest)
	if changed, _ := poll(); len(changed) != 22+4 {
		t.Errorf("after its rest %d rows get their new time, want all 26", len(changed))
	}
	var oldest, newest int64
	if err := x.svc.db.QueryRowContext(t.Context(), `SELECT MIN(last_seen),MAX(last_seen) FROM availability_releases`).Scan(&oldest, &newest); err != nil || oldest != x.now.Unix() || newest != oldest {
		t.Errorf("last seen %d to %d, want %d: %v", oldest, newest, x.now.Unix(), err)
	}
	var firstSeen int64
	if err := x.svc.db.QueryRowContext(t.Context(), `SELECT MAX(first_seen) FROM availability_releases`).Scan(&firstSeen); err != nil || firstSeen != began.Unix() {
		t.Errorf("first seen %d, want %d: %v", firstSeen, began.Unix(), err)
	}
	// A poll that finds nothing new doesn't give up what is known of a copy.
	x.exec(`UPDATE availability_releases SET state='verified',verified_at=?,first_verified=? WHERE rating_key=?`, x.now.Unix(), x.now.Unix(), int64(core.EpisodeKey(2, 2, 1)))
	x.now = x.now.Add(2 * seenAgainRest)
	poll()
	var state string
	if err := x.svc.db.QueryRowContext(t.Context(), `SELECT state FROM availability_releases WHERE rating_key=?`, int64(core.EpisodeKey(2, 2, 1))).Scan(&state); err != nil || state != "verified" {
		t.Errorf("the proven copy is %q: %v", state, err)
	}
}

// Somebody waits while a search's copies are noted. Those that are stored already are
// read together, however many there are.
func TestASearchReadsItsStoredCopiesTogether(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC))
	x.series(1, "Whole Orchard", "2026-12-20")
	title, err := x.cat.CachedTitle(t.Context(), core.EpisodeKey(1, 2, 1))
	if err != nil {
		t.Fatal(err)
	}
	asked := func(rs []core.Release) int64 {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		if err := x.svc.RecordSearch(ctx, title, rs); err != nil {
			t.Fatal(err)
		}
		return stats.Queries()
	}
	var many []core.Release
	for i := range 150 {
		many = append(many, x.post(fmt.Sprintf("Whole.Orchard.S02E01.1080p.WEB.H264-QUAY%d", i)))
	}
	asked(many)
	var stored int
	if err := x.svc.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM availability_releases`).Scan(&stored); err != nil || stored != len(many) {
		t.Fatalf("%d copies are stored, want %d: %v", stored, len(many), err)
	}
	few, all := asked(many[:10]), asked(many)
	if all > few {
		t.Errorf("10 stored copies take %d statements, 150 take %d", few, all)
	}
}
