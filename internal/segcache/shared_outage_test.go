package segcache

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestSharedIndexDownAndBack(t *testing.T) {
	c, err := OpenShared(t.TempDir(), 1024, store.OpenTest(t), "node", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Put("film", 0, []byte("movie")); err != nil {
		t.Fatal(err)
	}
	health := store.NewAvailability(nil)
	c.SetDatabaseAvailability(health)
	for _, down := range []bool{true, false} {
		if down {
			health.Fail(errors.New("offline"))
		} else {
			health.OK()
		}
		_, got := c.Get("film", 0)
		_, _, peek := c.Peek("film", 0, 2)
		has := c.Has("film", 0)
		if got == down || peek == down || has == down {
			t.Fatalf("down=%v get=%v peek=%v has=%v", down, got, peek, has)
		}
	}
}

func TestSharedPinsDuringPoolCleanup(t *testing.T) {
	ctx, db, dir := t.Context(), store.OpenTest(t), t.TempDir()
	if store.DialectOf(db) != store.Postgres {
		t.Skip("requires PostgreSQL advisory locks")
	}
	open := func(node string) *Cache {
		c, err := OpenShared(dir, 1024, db, node, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	a, b := open("a"), open("b")
	for _, id := range []string{"one", "two", "ended"} {
		if err := a.Put(id, 0, []byte(id)); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.Postgres, tx, "segcache:pool"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"one", "two", "ended"} {
		if err := a.Pin(id, livePlaybackPin); err != nil {
			t.Fatal(err)
		}
	}
	for range 10 {
		if err := a.shared.renewPins(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Unpin("ended", livePlaybackPin); err != nil {
		t.Fatal(err)
	}
	if err := b.Pin("two", "playback:inprogress"); err != nil {
		t.Fatal(err)
	}
	if depth := a.shared.pinWrites.Depth(); depth != 3 {
		t.Fatalf("renewals piled up: %d pending", depth)
	}
	if pinned, err := a.releasePinned("one"); !pinned || err != nil {
		t.Fatalf("pending local pin: %v, %v", pinned, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	waitPinWrites(a)
	waitPinWrites(b)
	for _, c := range []*Cache{a, b} {
		pins := c.Pins()
		if len(pins["one"]) != 1 || len(pins["two"]) != 2 || len(pins["ended"]) != 0 {
			t.Fatalf("pins after recovery: %v", pins)
		}
	}
	b.SetBudget(1)
	b.Sweep()
	if !b.Has("one", 0) || !b.Has("two", 0) || b.Has("ended", 0) {
		t.Fatal("sweep did not keep exactly the running films")
	}
	if err := a.Unpin("one", livePlaybackPin); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if len(b.Pins()["one"]) != 0 {
		t.Fatal("close lost an unpin")
	}
}

func waitPinWrites(c *Cache) {
	if q := c.shared.pinWrites; q != nil {
		if idle := q.Idle(); idle != nil {
			<-idle
		}
	}
}

func TestSharedIndexRefusesQueries(t *testing.T) {
	db := store.OpenTest(t)
	c, err := OpenShared(t.TempDir(), 1024, db, "node", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Put("film", 0, []byte("movie")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, got := c.Get("film", 0)
	_, _, peek := c.Peek("film", 0, 2)
	if got || peek || c.Has("film", 0) {
		t.Fatal("unavailable index was treated as a hit")
	}
}
