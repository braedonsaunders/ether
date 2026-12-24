package keep

import (
	"errors"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A copy goes by the name its title chose it by, whatever others call the same
// content since. Only a choice writes it.
func TestBoundCopyKeepsItsName(t *testing.T) {
	w := newCopyWorld(t)
	ctx := t.Context()
	film, other := core.MovieKey(1), core.MovieKey(2)
	k, second := must(w.s.Add(ctx, Keep{TitleKey: film}, owner)), must(w.s.Add(ctx, Keep{TitleKey: other}, owner))
	put := func(k Keep, n int, name string) {
		t.Helper()
		b, h := must(w.s.Bindings(ctx, k.ID))[0], must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hash(n), Name: name, Size: 9}))
		check(t, w.s.Bind(ctx, Binding{KeepID: k.ID, TitleKey: k.TitleKey, KeepRevision: k.Revision, Revision: b.Revision, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f.mkv", FileSize: 7}))
	}
	want := func(step string, k Keep, name string) {
		t.Helper()
		got, err := w.s.BoundCopy(ctx, k.ID, k.TitleKey)
		if name == "" {
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("%s: %+v %v", step, got, err)
			}
			return
		}
		if check(t, err); got.Copy() != (core.KeepCopy{Name: name, File: "f.mkv", Size: 7}) || got.BoundBy != BoundByMatch || got.Revision != must(w.s.Bindings(ctx, k.ID))[0].Revision {
			t.Errorf("%s: %+v, want %s", step, got, name)
		}
	}
	want("nothing yet", k, "")
	put(k, 1, "Film.1080p-ONE")
	want("chosen", k, "Film.1080p-ONE")
	put(second, 1, "Film.2160p-TWO")
	want("another title calls it so", k, "Film.1080p-ONE")
	want("that one", second, "Film.2160p-TWO")
	put(k, 1, "Film.1080p-THREE")
	want("chosen again", k, "Film.1080p-THREE")
	// A server that does not know the column changes the choice and leaves it.
	h := must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hash(3), Name: "Film.720p-OLD", Size: 9}))
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET hold_id=?,revision=revision+1 WHERE keep_id=?`, h.ID, k.ID))
	want("an older server's choice", k, "Film.720p-OLD")
	// One from before the column goes by its hold too.
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET release_name='',named_hold=0 WHERE keep_id=?`, second.ID))
	want("from before", second, "Film.1080p-THREE")
	b := must(w.s.Bindings(ctx, k.ID))[0]
	check(t, w.s.Unbind(ctx, b))
	want("let go", k, "")
	var left string
	check(t, w.db.QueryRowContext(ctx, `SELECT release_name FROM keep_bindings WHERE keep_id=?`, k.ID).Scan(&left))
	if left != "" {
		t.Error(fmt.Sprint("still called ", left))
	}
}
