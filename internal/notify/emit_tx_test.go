package notify

import (
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// An event emitted in a caller's transaction is queued with it or not at all,
// for the channels that want its kind then.
func TestEmitTx(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := New(db, Options{})
	heard := 0
	emit := func(end error) error {
		queue, sent, err := s.EmitTx(ctx, Event{Kind: "kept.attention", Title: "1 kept title needs you"})
		if err != nil {
			return err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := errors.Join(queue(ctx, tx), end); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		sent()
		return nil
	}
	check := func(what string, wantHeard int, want ...string) {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT channel FROM notify_queue ORDER BY channel`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			got = append(got, id)
		}
		if !slices.Equal(got, want) || heard != wantHeard {
			t.Fatalf("%s: queued for %q, heard %d times", what, got, heard)
		}
	}
	wanted := func(want bool) {
		t.Helper()
		if got, err := s.Wanted(ctx, "kept.attention"); err != nil || got != want {
			t.Fatalf("wanted %v, %v", got, err)
		}
	}
	save := func(id, kind string) {
		t.Helper()
		if err := s.Save(ctx, Channel{ID: id, Kind: "webhook", Enabled: true, Events: []string{kind}, Secrets: map[string]string{"endpoint": "https://fixture.example/hook"}}); err != nil {
			t.Fatal(err)
		}
	}
	save("other", "cache.full")
	<-s.wake
	wanted(false)
	if err := emit(nil); err != nil {
		t.Fatal(err)
	}
	check("no channel wants it", 0)
	save("wants", "kept.attention")
	save("all", "*")
	<-s.wake
	wanted(true)
	check("a channel switched on later", 0)
	defer s.Subscribe(func(Event) { heard++ })()
	if err := emit(errors.New("no")); err == nil {
		t.Fatal("committed")
	}
	check("rolled back", 0)
	if err := emit(nil); err != nil {
		t.Fatal(err)
	}
	check("committed", 1, "all", "wants")
	select {
	case <-s.wake:
	default:
		t.Fatal("delivery was not woken")
	}
	for _, kind := range []string{"kept.nothing", "playback.error"} {
		if _, _, err := s.EmitTx(ctx, Event{Kind: kind}); err == nil {
			t.Errorf("%s was taken", kind)
		}
	}
}
