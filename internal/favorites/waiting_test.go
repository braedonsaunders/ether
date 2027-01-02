package favorites

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/notinterested" // a page reads these lists as well
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	_ "github.com/braedonsaunders/ether/internal/watchlist"
)

// While an index that is built holds the database's only writer, a favourite counts from the
// moment it is given: every list shows it, or no longer shows it, as once it is stored.
func TestFavoritesThatWaitAreShown(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir()) // others read beside the writer
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	marks := state.New(db, state.Options{PendingSQLite: true})
	defer marks.Close(context.Background())
	s, err := New(Options{DB: db, Waiting: marks, Marked: marks.Playlists().(core.TransactionalMarkedPlaylists),
		Active:    func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil },
		Allowed:   func(context.Context, *core.User, Subject) bool { return true },
		TitleRole: func(context.Context, core.RatingKey) string { return "movie" },
		Changed:   func(context.Context, int64, Subject) {}})
	if err != nil {
		t.Fatal(err)
	}
	playlists, err := NewPlaylists(marks.Playlists(), s)
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 1}
	set := func(subject Subject, on bool) {
		t.Helper()
		if changed, err := s.Set(ctx, viewer, subject, on); err != nil || !changed {
			t.Fatalf("%v %t: changed %t, %v", subject, on, changed, err)
		}
	}
	film := func(n int64) Subject { return Subject{KindTitle, core.MovieKey(n).String()} }
	var keys []core.RatingKey
	for n := range int64(6) {
		keys = append(keys, core.MovieKey(n+1))
		if n < 4 {
			set(film(n+1), true)
		}
	}
	channels := []Subject{{KindChannel, "a"}, {KindChannel, "b"}, {KindChannel, "c"}}
	set(channels[0], true)
	set(channels[1], true)

	shown := func() string {
		t.Helper()
		var out string
		add := func(what string, got any, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			out += fmt.Sprintf("%s %v\n", what, got)
		}
		for _, key := range keys {
			is, _, err := s.Membership(ctx, viewer, Subject{KindTitle, key.String()})
			has, hasErr := s.Has(ctx, viewer, Subject{KindTitle, key.String()})
			if is != has || hasErr != nil {
				t.Errorf("%d is a favourite %t and %t, %v", key, is, has, hasErr)
			}
			add(key.String(), is, err)
		}
		many, err := s.HasTitles(ctx, viewer, keys)
		add("marks", many, err)
		many, err = s.TitleMembership(ctx, 1, keys)
		add("a page's marks", many, err)
		user, err := marks.PageUserData(ctx, 1, keys)
		for _, key := range keys {
			add("heart", user[key].IsFavorite, err)
		}
		for offset := range 3 {
			page, last, err := s.TitleKeysPage(ctx, viewer, 2*offset, 2)
			add("filter", page, err)
			add("last", last, nil)
		}
		list, err := s.List(ctx, viewer, KindTitle, 0)
		var ids []string
		for _, entry := range list {
			ids = append(ids, entry.Subject.ID)
		}
		add("list", ids, err)
		ids = nil
		for cursor, n := "", 0; n == 0 || cursor != ""; n++ {
			page, err := s.Page(ctx, viewer, PageQuery{Role: "movie", Cursor: cursor, Limit: 2})
			for _, entry := range page.Entries {
				ids = append(ids, entry.Subject.ID)
			}
			add("total", page.Total, err)
			cursor = page.Next
		}
		add("by kind", ids, nil)
		all, err := playlists.List(ctx, 1)
		for _, playlist := range all {
			add(playlist.Title, playlist.Items, err)
		}
		ids, err = ChannelList(ctx, db, marks, 1, func() ([]string, error) { return nil, nil })
		slices.Sort(ids)
		add("channels", ids, err)
		return out
	}

	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `CREATE TABLE built(x)`); err != nil {
		t.Fatal(err)
	}
	before := shown()
	set(film(5), true)
	set(film(2), false)
	set(film(6), true)
	set(film(3), false)
	set(film(3), true) // taken back
	set(channels[2], true)
	set(channels[0], false)
	waiting := shown()
	if waiting == before {
		t.Error("nothing is shown of what waits")
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if idle := marks.WatchWritesIdle(); idle != nil {
		<-idle
	}
	if stored := shown(); stored != waiting {
		t.Errorf("shown while it waits\n%s\nand once it is stored\n%s", waiting, stored)
	}
}
