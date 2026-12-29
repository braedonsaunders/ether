package stream

import (
	"bytes"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/store"
)

// Run explicitly with a real PostgreSQL database. Durations are observations,
// never pass criteria. Keep both nodes on the same folder and database.
func TestSharedPoolPlaybackOutage(t *testing.T) {
	if os.Getenv("ETHER_TEST_SHARED_OUTAGE") == "" || os.Getenv("ETHER_TEST_POSTGRES") == "" {
		t.Skip("requires the PostgreSQL outage fixture")
	}
	ctx, db, dir := t.Context(), store.OpenTest(t), t.TempDir()
	health := store.NewAvailability(nil)
	open := func(node string) *segcache.Cache {
		c, err := segcache.OpenShared(dir, 1<<20, db, node, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDatabaseAvailability(health)
		return c
	}
	a, b := open("a"), open("b")
	f := newFakeFetcher()
	e := newTestEngine(t, f, b, Options{})
	data := mkvBytes(7, 4096)
	rel, err := e.acquire(post(t, f, 1024, postFile{name: "film.mkv", data: data}))
	if err != nil {
		t.Fatal(err)
	}
	defer e.release(rel)
	pf := rel.files[0]
	for _, i := range []int{0, 2} {
		seg, _, err := e.load(ctx, pf, i, postID("film.mkv", i+1), i, core.PriorityLive, fetchOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Put([]string{"film", "alternate"}[i/2], i, encodeSegment(seg)); err != nil {
			t.Fatal(err)
		}
	}
	f.resetCounts()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.Postgres, tx, "segcache:pool"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "LOCK TABLE segcache_segments IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	timer := time.AfterFunc(time.Minute, func() {
		tx.Rollback()
		close(released)
	})
	defer timer.Stop()
	var group sync.WaitGroup
	group.Go(func() {
		for _, id := range []string{"film", "other"} {
			start := time.Now()
			if err := a.Pin(id, "playback:live"); err != nil {
				t.Errorf("pin %s: %v", id, err)
			}
			t.Logf("start %s %s", id, time.Since(start))
		}
	})
	group.Go(func() {
		start := time.Now()
		b.Peek("film", 0, 4)
		t.Logf("peek %s", time.Since(start))
		start = time.Now()
		b.Has("film", 0)
		t.Logf("has %s", time.Since(start))
	})
	var longest time.Duration
	for i := range 4 {
		id := "film"
		start := time.Now()
		if i == 1 {
			health.Fail(errors.New("monitor offline"))
		}
		if i >= 2 {
			id = "alternate"
		}
		if i == 2 {
			if err := b.Pin(id, "playback:live"); err != nil {
				t.Errorf("switch: %v", err)
			}
		}
		article := postID("film.mkv", i+1)
		seg, hit, err := e.load(ctx, pf, i, article, i, core.PriorityLive, fetchOpts{cacheID: id})
		elapsed := time.Since(start)
		longest = max(longest, elapsed)
		t.Logf("%s piece %d %s provider calls %d", id, i, elapsed, f.calls(article))
		if err != nil || hit || seg == nil || !bytes.Equal(seg.data, data[i*1024:(i+1)*1024]) || f.calls(article) != 1 {
			t.Errorf("piece %d hit=%v err=%v", i, hit, err)
		}
	}
	t.Logf("longest %s, total calls %d", longest, f.totalCalls())
	group.Wait()
	<-released
	health.OK()
	if !b.Has("film", 0) || !a.Has("alternate", 2) {
		t.Fatal("miss persisted after recovery")
	}
	for _, c := range []*segcache.Cache{a, b} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM segcache_pins WHERE reason='playback:live' AND ((owner='a' AND release_id IN ('film','other')) OR (owner='b' AND release_id='alternate'))`).Scan(&count); err != nil || count != 3 {
		t.Fatalf("pins after outage: %d, %v", count, err)
	}
}
