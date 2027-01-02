package favorites

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// An update or an import holds the database's only writer. Somebody's first star is there at
// once all the same, on top of the owner's marks, and both are theirs once it is stored.
func TestTheFirstStarWaitsForNothing(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	waiting := state.New(db, state.Options{PendingSQLite: true})
	defer waiting.Close(context.Background())
	marks := []string{"a", "b"}
	owner := func(context.Context, *core.User) ([]string, error) { return slices.Clone(marks), nil }
	told := 0
	s, err := New(Options{DB: db, Waiting: waiting, Marked: waiting.Playlists().(core.TransactionalMarkedPlaylists), OwnerChannels: owner,
		Active:  func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil },
		Allowed: func(context.Context, *core.User, Subject) bool { return true },
		Changed: func(context.Context, int64, Subject) { told++ }})
	if err != nil {
		t.Fatal(err)
	}
	want := func(when string, viewer int64, list string) {
		t.Helper()
		ids, err := ChannelList(ctx, db, waiting, viewer, func() ([]string, error) { return owner(ctx, nil) })
		slices.Sort(ids)
		if got := strings.Join(ids, " "); err != nil || got != list {
			t.Errorf("%s viewer %d has %q, want %q, %v", when, viewer, got, list, err)
		}
	}
	set := func(viewer int64, id string, on bool) {
		t.Helper()
		if changed, err := s.Set(ctx, &core.User{ID: viewer}, Subject{KindChannel, id}, on); err != nil || !changed {
			t.Fatalf("%s %t: changed %t, %v", id, on, changed, err)
		}
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `CREATE TABLE built(x)`); err != nil {
		t.Fatal(err)
	}
	// Nothing below would come back while the writer is held if it waited for it.
	set(1, "c", true)
	want("while it is held,", 1, "a b c")
	set(1, "d", true)
	set(2, "a", false)
	want("while it is held,", 1, "a b c d")
	want("while it is held,", 2, "b")
	want("while it is held,", 3, "a b")
	marks = []string{"a", "b", "e"} // the owner marks one more meanwhile
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	for viewer := range int64(2) {
		if err := waiting.StoreWaiting(ctx, viewer+1, core.FavoritesList); err != nil {
			t.Fatal(err)
		}
	}
	want("stored,", 1, "a b c d")
	want("stored,", 2, "b")
	want("stored,", 3, "a b e")
	set(2, "b", false)
	want("without the last,", 2, "")
	if told != 4 {
		t.Errorf("other devices were told %d times", told)
	}
}
