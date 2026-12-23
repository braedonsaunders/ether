package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// listedFile is a file of a listed item, not selected when the item was made
// without it. Size 0 is not said.
type listedFile struct {
	Path     string
	Size     int64
	Selected bool
}

// factsOf answers for bound as the read of an item with files does (nil: not
// read). debrid's own table has the odd lists.
func factsOf(files []listedFile, bound []BoundFile) []CopyFact {
	if files == nil {
		return nil
	}
	out := make([]CopyFact, len(bound))
	for i, b := range bound {
		out[i] = CopyLacks
		n := 0
		for _, f := range files {
			if f.Path != b.Path {
				continue
			}
			switch n++; {
			case b.Size == 0:
			case n > 1 || f.Size == 0:
				out[i] = CopyUnknown
			case f.Selected && f.Size == b.Size:
				out[i] = CopyHas
			}
		}
	}
	return out
}

// readCopy is one reading of account a on provider p that lists items (id
// to torrent number) and answers each unrecorded item's files.
func (w *readyWorld) readCopy(items map[string]int, files map[string][]listedFile) (asked []string) {
	w.t.Helper()
	ctx := w.t.Context()
	w.clock.db = w.clock.db.Add(accountInterval)
	l := observed(nil)
	l.Items["other"] = ListedCopy{Hash: hashB, Status: RoutePresent} // an empty account loses nothing
	for id, n := range items {
		l.Items[id] = ListedCopy{Hash: hashOf(n), Status: RoutePresent}
	}
	l.CopyFacts = func(id, hash string, bound []BoundFile) []CopyFact {
		if hash != l.Items[id].Hash {
			w.t.Errorf("item %s read for hash %s", id, hash)
		}
		asked = append(asked, id)
		return factsOf(files[id], bound)
	}
	check(w.t, w.s.CompleteRead(ctx, must(w.s.StartRead(ctx, "p", "a")), l))
	if w.s.changes.accounts != nil {
		w.exact("after a reading") // no worker ran: the reading wrote the rows
	}
	return asked
}

func episodeFile(e int) listedFile {
	return listedFile{Path: fmt.Sprintf("S01E%02d.mkv", e), Size: int64(1000 + e), Selected: true}
}

// TestNewCopyOfPack: one torrent holds three kept episodes. A new item of
// it is recorded once with what it has; each episode is Ready exactly when
// the new copy has its exact file, and the page and the mirror agree.
func TestNewCopyOfPack(t *testing.T) {
	short, unselected := episodeFile(2), episodeFile(2)
	short.Size--
	unselected.Selected = false
	for _, tc := range []struct {
		name  string
		files []listedFile
		tied  bool
		ready [3]bool
		first bool // the lost item still waits for its second miss
	}{
		{"all three", []listedFile{episodeFile(1), episodeFile(2), episodeFile(3)}, true, [3]bool{true, true, true}, false},
		{"one missing", []listedFile{episodeFile(1), episodeFile(3)}, true, [3]bool{true, false, true}, false},
		{"one of another size", []listedFile{episodeFile(1), short, episodeFile(3)}, true, [3]bool{true, false, true}, false},
		{"only one, of another size", []listedFile{short}, false, [3]bool{}, false},
		{"one not selected", []listedFile{episodeFile(1), unselected, episodeFile(3)}, true, [3]bool{true, false, true}, false},
		{"none of them", []listedFile{episodeFile(4)}, false, [3]bool{}, false},
		{"a path twice", []listedFile{episodeFile(1), episodeFile(1)}, false, [3]bool{true, true, true}, true},
		{"not read", nil, false, [3]bool{true, true, true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			w, _ := newListWorld(t)
			w.account("p", "cred", "a")
			w.descriptor(1, 101)
			h := must(w.s.PutHold(ctx, Hold{ReleaseID: "pack", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), VaultKey: "bt:" + hashOf(1)}))
			check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "old", Origin: OriginAdded, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
			var keeps []Keep
			for e := 1; e <= 3; e++ {
				key := core.EpisodeKey(9, 1, e)
				k := must(w.s.Add(ctx, Keep{TitleKey: key, Profile: "4K"}, owner))
				f := episodeFile(e)
				b := must(w.s.Bindings(ctx, k.ID))[0]
				check(t, w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: key, Revision: b.Revision, HoldID: h.ID, ReleaseID: "pack",
					FilePath: f.Path, FileSize: f.Size, BoundBy: BoundByMatch, proof: &torrentProof{h.VaultKey, f.Path, f.Size, 101}}))
				keeps = append(keeps, k)
			}
			m := w.mirror()
			t.Cleanup(m.Attach(w.s, nil, nil))
			reloadOnce(t, m, w.s)
			files := map[string][]listedFile{"new": tc.files}
			w.readCopy(map[string]int{}, nil)
			w.readCopy(map[string]int{"new": 1}, files)
			for e, k := range keeps {
				want := "needs-you/gone-from-account"
				if tc.ready[e] {
					want = "ready"
				}
				if got := w.state(k); got != want {
					t.Errorf("episode %d is %s, want %s", e+1, got, want)
				}
			}
			routes := must(w.s.AllRoutes(ctx, h.ID))
			i := slices.IndexFunc(routes, func(r Route) bool { return r.ItemID == "new" })
			if (i >= 0) != tc.tied || len(routes) > 2 {
				t.Fatalf("routes %+v", routes)
			}
			old := routes[slices.IndexFunc(routes, func(r Route) bool { return r.ItemID == "old" })]
			if (old.Status == RoutePresent) != tc.first || tc.first && old.Misses != 1 {
				t.Errorf("the lost item is %s with %d misses", old.Status, old.Misses)
			}
			settle(t, m, w.s)
			w.agrees("after the reading", m)
		})
	}
}

// pack keeps the episodes files names (zero: a binding without a recorded
// file) on one torrent, whose recorded item "old" holds everything.
func (w *readyWorld) pack(files ...listedFile) (Hold, []Keep) {
	w.t.Helper()
	ctx := w.t.Context()
	w.account("p", "cred", "a")
	w.descriptor(1, 101)
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: "pack", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), VaultKey: "bt:" + hashOf(1)}))
	check(w.t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "old", Origin: OriginAdded, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	var keeps []Keep
	for i, f := range files {
		k := must(w.s.Add(ctx, Keep{TitleKey: core.EpisodeKey(9, 1, i+1), Profile: "4K"}, owner))
		b := must(w.s.Bindings(ctx, k.ID))[0]
		b = Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: b.Revision, HoldID: h.ID, ReleaseID: "pack", FilePath: f.Path, FileSize: f.Size, BoundBy: BoundByMatch}
		if f.Path != "" && f.Size > 0 { // as VerifyTorrent asks
			b.proof = &torrentProof{h.VaultKey, f.Path, f.Size, 101}
		}
		check(w.t, w.s.Bind(ctx, b))
		keeps = append(keeps, k)
	}
	return h, keeps
}

// state is what the page says of k's only title.
func (w *readyWorld) state(k Keep) string {
	w.t.Helper()
	return must(w.s.Page(w.t.Context(), k.ID-1, 1, Evidence{Configured: w.configured()})).Keeps[0].Rows[0].State.String()
}

// states is each route of h as "item:status/misses", by item.
func (w *readyWorld) states(h Hold) string {
	w.t.Helper()
	var out []string
	for _, r := range must(w.s.AllRoutes(w.t.Context(), h.ID)) {
		out = append(out, fmt.Sprintf("%s:%s/%d", r.ItemID, r.Status, r.Misses))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// TestNewCopiesTogether: a pack's titles are judged over all its copies. A
// title is lost only when no copy has its file, and the torrent counts as
// missing on the account only while a title of it is.
func TestNewCopiesTogether(t *testing.T) {
	e1, e2, e3 := episodeFile(1), episodeFile(2), episodeFile(3)
	for _, tc := range []struct {
		name    string
		copies  map[string][]listedFile
		ready   [3]bool
		missing bool // the torrent weighs in the account's losses
	}{
		{"two copies have all of them", map[string][]listedFile{"n1": {e1, e2}, "n2": {e3}}, [3]bool{true, true, true}, false},
		{"two copies leave one out", map[string][]listedFile{"n1": {e1}, "n2": {e3}}, [3]bool{true, false, true}, true},
		{"one copy has them, one has none", map[string][]listedFile{"n1": {episodeFile(8)}, "n2": {e1, e2, e3}}, [3]bool{true, true, true}, false},
	} {
		for _, crowd := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/crowd=%t", tc.name, crowd), func(t *testing.T) {
				ctx := t.Context()
				w, _ := newListWorld(t)
				h, keeps := w.pack(e1, e2, e3)
				items := map[string]int{}
				if crowd {
					// Of three more torrents two are gone: with the pack
					// three of four are missing, an outage, and no loss
					// counts. Without it there is none.
					for n := 2; n <= 4; n++ {
						_, _ = trackedCopy(t, w.s, n, "p", "a", fmt.Sprint(n))
					}
					items["2"] = 2
				}
				for id := range tc.copies {
					items[id] = 1
				}
				for reading := 1; reading <= 3; reading++ {
					w.readCopy(items, tc.copies)
					got := w.pageReady()
					for i, k := range keeps {
						// Until the second miss the old copy still counts.
						if _, ok := got[k.TitleKey]; ok != (tc.ready[i] || reading == 1 || crowd && tc.missing) {
							t.Errorf("reading %d, episode %d: ready=%v (%s)", reading, i+1, ok, w.states(h))
						}
					}
				}
				var frozen bool
				check(t, w.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp='a')").Scan(&frozen))
				if frozen != (crowd && tc.missing) {
					t.Errorf("frozen=%v: %s", frozen, w.states(h))
				}
			})
		}
	}
}

// TestNewCopyTitleByTitle: one copy that has a title's exact file proves
// that title, whatever the rest of the pack or another copy says. A title
// whose answers leave it open loses nothing, and what a recorded copy did
// not prove at first is asked again, never taken as lacking.
func TestNewCopyTitleByTitle(t *testing.T) {
	const ready, lost = "ready", "needs-you/gone-from-account"
	e1, e2, unsized, short := episodeFile(1), episodeFile(2), episodeFile(2), episodeFile(2)
	unsized.Size, short.Size = 0, short.Size-1
	twin := listedFile{Path: e1.Path}
	type reading struct {
		copies map[string][]listedFile // nil: listed, not read
		want   string                  // the routes, then each title
	}
	for _, tc := range []struct {
		name     string
		bound    []listedFile
		readings []reading
	}{
		{"a size not said, then said", []listedFile{e1, e2}, []reading{
			{map[string][]listedFile{"new": {e1, unsized}}, "new:present/0 old:present/0 ready ready"},
			{map[string][]listedFile{"new": {e1, unsized}}, "new:present/0 old:present/0 ready ready"},
			{map[string][]listedFile{"new": {e1, unsized}}, "new:present/0 old:present/0 ready ready"},
			{map[string][]listedFile{"new": {e1, e2}}, "new:present/0 old:present/1 ready ready"},
			{map[string][]listedFile{"new": {e1, e2}}, "new:present/0 old:gone/2 ready ready"},
		}},
		{"a size not said, then another", []listedFile{e1, e2}, []reading{
			{map[string][]listedFile{"new": {e1, unsized}}, "new:present/0 old:present/0 ready ready"},
			{map[string][]listedFile{"new": {e1, short}}, "new:present/0 old:present/1 ready ready"},
			{map[string][]listedFile{"new": {e1, short}}, "new:present/0 old:gone/2 ready " + lost},
			{map[string][]listedFile{"new": {e1, short}, "n2": {e2}}, "n2:present/0 new:present/0 old:gone/2 ready ready"},
		}},
		{"a size said only after the loss", []listedFile{e1, e2}, []reading{
			{nil, "old:present/1 ready ready"},
			{nil, "old:gone/2 " + lost + " " + lost},
			{map[string][]listedFile{"new": {e1, unsized}}, "new:present/0 old:gone/2 ready " + lost},
			{map[string][]listedFile{"new": nil}, "new:present/0 old:gone/2 ready " + lost},
			{map[string][]listedFile{"new": {e1, e2}}, "new:present/0 old:gone/2 ready ready"},
		}},
		{"replaced within the reading that proves the loss", []listedFile{e1, e2}, []reading{
			{nil, "old:present/1 ready ready"},
			{map[string][]listedFile{"new": {e1, e2}}, "new:present/0 old:gone/2 ready ready"},
			{map[string][]listedFile{"new": {e1, e2}}, "new:present/0 old:gone/2 ready ready"},
		}},
		{"replaced in part", []listedFile{e1, e2}, []reading{
			{nil, "old:present/1 ready ready"},
			{map[string][]listedFile{"new": {e1}}, "new:present/0 old:gone/2 ready " + lost},
			{map[string][]listedFile{"new": {e1}}, "new:present/0 old:gone/2 ready " + lost},
			{map[string][]listedFile{"new": {e1, e2}}, "new:present/0 old:gone/2 ready ready"},
			{map[string][]listedFile{"new": {e1, e2}}, "new:present/0 old:gone/2 ready ready"},
		}},
		{"a pack's second copy is not read", []listedFile{e1, e2}, []reading{
			{map[string][]listedFile{"n1": {e1}, "n2": nil}, "n1:present/0 old:present/0 ready ready"},
			{map[string][]listedFile{"n1": {e1}, "n2": nil}, "n1:present/0 old:present/0 ready ready"},
			{map[string][]listedFile{"n1": {e1}, "n2": {}}, "n1:present/0 old:present/1 ready ready"},
			{map[string][]listedFile{"n1": {e1}, "n2": nil}, "n1:present/0 old:present/1 ready ready"},
			{map[string][]listedFile{"n1": {e1}, "n2": {}}, "n1:present/0 old:gone/2 ready " + lost},
		}},
		{"a film's second copy is not read", []listedFile{e1}, []reading{
			{map[string][]listedFile{"n1": {e1}, "n2": nil}, "n1:present/0 old:present/1 ready"},
			{map[string][]listedFile{"n1": {e1}, "n2": nil}, "n1:present/0 old:gone/2 ready"},
		}},
		{"one path bound twice, once without a size", []listedFile{e1, twin}, []reading{
			{map[string][]listedFile{"new": {e1}}, "new:present/0 old:present/1 ready not-held/looking"},
			{map[string][]listedFile{"new": {e1}}, "new:present/0 old:gone/2 ready not-held/looking"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := newListWorld(t)
			h, keeps := w.pack(tc.bound...)
			// The history follows the page: a title that was Ready and is
			// gone is lost once, one that is Ready again is found once.
			before, told := make([]string, len(keeps)), make([][]string, len(keeps))
			for i := range keeps {
				before[i], told[i] = ready, []string{"kept owner"}
			}
			for i, r := range tc.readings {
				items := map[string]int{}
				for id := range r.copies {
					items[id] = 1
				}
				w.readCopy(items, r.copies)
				got := w.states(h)
				for n, k := range keeps {
					now := w.state(k)
					got += " " + now
					switch {
					case before[n] == ready && now == lost:
						told[n] = append(told[n], "lost")
					case before[n] == lost && now == ready:
						told[n] = append(told[n], "found-again")
					}
					before[n] = now
					wantSaid(t, w.s, k.TitleKey, told[n]...)
				}
				if got != r.want {
					t.Errorf("reading %d: %s, want %s", i+1, got, r.want)
				}
				for _, route := range must(w.s.AllRoutes(t.Context(), h.ID)) {
					if !route.Selection.All && len(route.Selection.Paths) == 0 {
						t.Errorf("reading %d recorded item %s without a file", i+1, route.ItemID)
					}
				}
			}
		})
	}
}

// TestNewCopyOfOwnAdd: Keep adds the torrent again, and a reading lists the
// new item before the add is settled. The reading leaves it to the
// settlement, which records it as added, under its claim.
func TestNewCopyOfOwnAdd(t *testing.T) {
	ctx := t.Context()
	w, _ := newListWorld(t)
	k, h := trackedCopy(t, w.s, 1, "p", "a", "1")
	files := map[string][]listedFile{"9": {{Path: "movie", Size: 1024, Selected: true}}}
	w.readCopy(nil, nil)
	w.readCopy(nil, nil)
	b := must(w.s.Bindings(ctx, k.ID))[0]
	w.clock.db = w.clock.db.Add(accountInterval)
	j := must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobPutBack, Status: JobRunning, OwnerNode: "a", LeaseUntil: w.clock.db.Add(90 * time.Second)}))
	d := dispatchFor(j, "a", h.ContentKey)
	d.ProviderID = "p"
	d = must(w.s.BeginDispatch(ctx, d))
	if asked := w.readCopy(map[string]int{"9": 1}, files); len(asked) != 0 {
		t.Errorf("read %v while the add is open", asked)
	}
	if got := w.states(h); got != "1:gone/2" {
		t.Errorf("while the add is open: %s", got)
	}
	j = renew(t, w.s, w.clock, j)
	pub := pubFor(d, "9")
	pub.Route.Selection, pub.Binding.FilePath, pub.Binding.FileSize = Selection{All: true}, b.FilePath, b.FileSize
	if out := must(w.s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Publication: pub, Claim: strongClaim(d, "9"),
		Receipt: Receipt{Outcome: ReceiptReady, ItemID: "9"}}, park)); !out.Bound || !out.Decision.Created {
		t.Fatalf("settlement: %+v", out)
	}
	r := Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "9"}
	checkRouteClaim(t, w.db, r, d.ClaimID)
	for _, r := range must(w.s.AllRoutes(ctx, h.ID)) {
		if r.ItemID == "9" && r.Origin != OriginAdded {
			t.Errorf("the add's item is recorded as %s", r.Origin)
		}
	}
}

// TestNewCopyBesideUnknownFile: no copy has the file of a binding without
// one. It holds nothing back for the other titles of its pack.
func TestNewCopyBesideUnknownFile(t *testing.T) {
	e1 := episodeFile(1)
	w, _ := newListWorld(t)
	h, keeps := w.pack(e1, listedFile{})
	files := map[string][]listedFile{"new": {e1}}
	for reading, want := range []string{"new:present/0 old:present/1", "new:present/0 old:gone/2", "new:present/0 old:gone/2"} {
		w.readCopy(map[string]int{"new": 1}, files)
		if got := w.states(h); got != want {
			t.Errorf("reading %d: %s, want %s", reading+1, got, want)
		}
	}
	if _, ok := w.pageReady()[keeps[0].TitleKey]; !ok {
		t.Error("the title with a recorded file is not Ready")
	}
	// With no copy listed at all the recorded one is lost as ever.
	w.readCopy(nil, nil)
	w.readCopy(nil, nil)
	if got := w.states(h); got != "new:gone/2 old:gone/2" {
		t.Errorf("no copy listed: %s", got)
	}
}

// TestNewCopyBindingsChanged: the bound torrent is what keeps a removal off
// the new item. When its bindings changed while the files were read, that
// may have lapsed in between: nothing is recorded and the miss waits.
func TestNewCopyBindingsChanged(t *testing.T) {
	ctx := t.Context()
	for _, change := range []string{"none", "unkept", "unkept and kept again", "the same, the clock set back", "another file"} {
		w := newReadyWorld(t)
		k, h := trackedCopy(t, w.s, 1, "p", "a", "1")
		again := func() {
			k = must(w.s.Add(ctx, Keep{TitleKey: k.TitleKey}, owner))
			b := must(w.s.Bindings(ctx, k.ID))[0]
			check(t, w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: b.Revision, HoldID: h.ID, FilePath: "movie", FileSize: 1024, BoundBy: BoundByMatch}))
		}
		w.clock.db = w.clock.db.Add(accountInterval)
		l := observed(nil)
		l.Items["9"] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
		l.CopyFacts = func(_, _ string, bound []BoundFile) []CopyFact {
			switch change {
			case "unkept":
				must(w.s.RemoveReason(ctx, k.ID, owner))
			case "unkept and kept again":
				must(w.s.RemoveReason(ctx, k.ID, owner))
				again()
			case "the same, the clock set back":
				must(w.s.RemoveReason(ctx, k.ID, owner))
				again()
				// The route reads as untouched since the reading began;
				// only the binding is another one.
				must(w.db.ExecContext(ctx, `UPDATE keep_routes SET updated_at=?`, ms(testEpoch)))
			case "another file":
				must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET file_path='other',revision=revision+1`))
			}
			return factsOf([]listedFile{{Path: "movie", Size: 1024, Selected: true}, {Path: "other", Size: 1024, Selected: true}}, bound)
		}
		check(t, w.s.CompleteRead(ctx, must(w.s.StartRead(ctx, "p", "a")), l))
		want := map[string]string{"none": "1:present/1 9:present/0"}[change]
		if want == "" {
			want = "1:present/0"
		}
		if got := w.states(h); got != want {
			t.Errorf("%s: %s, want %s", change, got, want)
		}
	}
}

// TestNewCopyAccountFreeze: a copy under a new id settles its title either
// way, so it does not hold an account freeze open. One that is never read
// whole does: its title may be lost.
func TestNewCopyAccountFreeze(t *testing.T) {
	kept := []listedFile{{Path: "movie", Size: 1024, Selected: true}}
	for _, tc := range []struct {
		name   string
		id     string
		files  []listedFile
		frozen bool
	}{
		{"the recorded id is back", "1", nil, false},
		{"a covering copy", "9", kept, false},
		{"a copy of other files", "9", []listedFile{episodeFile(1)}, false},
		{"a copy that cannot be read", "9", nil, true},
		{"a copy that does not say its size", "9", []listedFile{{Path: "movie", Selected: true}}, false},
		{"no recorded file to look for", "9", []listedFile{}, false},
		{"Keep's own open add", "9", kept, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			w, _ := newListWorld(t)
			items := map[string]int{tc.id: 1}
			for i := 1; i <= 4; i++ {
				_, _ = trackedCopy(t, w.s, i, "p", "a", fmt.Sprint(i))
				if i > 1 {
					items[fmt.Sprint(i)] = i
				}
			}
			switch tc.name {
			case "no recorded file to look for":
				must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET file_path='',file_size=0 WHERE hold_id=(SELECT id FROM keep_holds WHERE content_key=?)`, hashOf(1)))
				check(t, w.s.RefreshList(ctx, []int64{1}))
			case "Keep's own open add":
				must(w.s.BeginDispatch(ctx, dispatchFor(runningJob(t, w.s, w.clock, 99), "a", hashOf(1))))
			}
			must(w.db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
			w.readCopy(items, map[string][]listedFile{"9": tc.files})
			var frozen bool
			check(t, w.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp='a')").Scan(&frozen))
			if frozen != tc.frozen {
				t.Errorf("frozen=%v", frozen)
			}
		})
	}
}

// TestNewCopyBudget: a reading asks for at most one budget of copies. The
// rest keep their first miss and are read by the next ones, so a swapped
// account's worth of new ids settles without a loss.
func TestNewCopyBudget(t *testing.T) {
	w, _ := newListWorld(t)
	const n = 2*maxMissingChecks + 3
	items, files := map[string]int{}, map[string][]listedFile{}
	var holds []Hold
	for i := 1; i <= n; i++ {
		_, h := trackedCopy(t, w.s, i, "p", "a", fmt.Sprint(i))
		holds = append(holds, h)
		id := fmt.Sprintf("new%02d", i)
		items[id], files[id] = i, []listedFile{{Path: "movie", Size: 1024, Selected: true}}
	}
	for reading := 1; ; reading++ {
		asked := w.readCopy(items, files)
		if len(asked) > maxMissingChecks || reading > 6 {
			t.Fatalf("reading %d asked for %d copies", reading, len(asked))
		}
		left := 0
		for _, h := range holds {
			routes := must(w.s.AllRoutes(t.Context(), h.ID))
			if len(routes) == 1 {
				left++
			}
			if !slices.ContainsFunc(routes, func(r Route) bool { return r.Status == RoutePresent }) {
				t.Fatalf("reading %d lost hold %d", reading, h.ID)
			}
		}
		if left == 0 {
			break
		}
	}
	if asked := w.readCopy(items, files); len(asked) != 0 {
		t.Errorf("recorded copies read again: %v", asked)
	}
}

// TestNewCopyBudgetByHold: the copies of one torrent are read together or
// not at all, since only together they say that a title is lost, and each
// torrent has its turn. One with more copies than a reading's budget has the
// newest of them read, and is not lost while others are left.
func TestNewCopyBudgetByHold(t *testing.T) {
	w, _ := newListWorld(t)
	const n = 12
	items, files, of := map[string]int{}, map[string][]listedFile{}, map[string]int{}
	var holds []Hold
	for i := 0; i <= n; i++ {
		_, h := trackedCopy(t, w.s, i+1, "p", "a", fmt.Sprint(i))
		holds = append(holds, h)
		copies := 2
		if i == 0 {
			copies = maxMissingChecks + 1
		}
		for c := range copies {
			id := fmt.Sprintf("new-%d-%d", i, c)
			items[id], of[id] = i+1, i
			files[id] = []listedFile{episodeFile(1)} // not the film
		}
	}
	// Enough other torrents that these losses are no outage.
	for i := 100; i < 160; i++ {
		_, _ = trackedCopy(t, w.s, i, "p", "a", fmt.Sprint(i))
		items[fmt.Sprint(i)] = i
	}
	seen := map[int]bool{}
	for reading := 1; reading <= 2*n; reading++ {
		asked, per := w.readCopy(items, files), map[int]int{}
		for _, id := range asked {
			per[of[id]]++
			seen[of[id]] = true
		}
		if len(asked) > maxMissingChecks {
			t.Errorf("reading %d asked for %d copies", reading, len(asked))
		}
		for hold, got := range per {
			if hold == 0 && got != maxMissingChecks || hold != 0 && got != 2 {
				t.Errorf("reading %d asked for %d copies of torrent %d", reading, got, hold)
			}
		}
	}
	if len(seen) != n+1 {
		t.Errorf("%d of %d torrents were read", len(seen), n+1)
	}
	for i, h := range holds {
		want := RouteGone
		if i == 0 {
			want = RoutePresent
		}
		if r := must(w.s.AllRoutes(t.Context(), h.ID)); len(r) != 1 || r[0].Status != want {
			t.Errorf("torrent %d: %+v, want %s", i, r, want)
		}
	}
}

// TestBudgetedStart: each list starts elsewhere from one reading to the next,
// also one within the budget, and all of a long one is reached.
func TestBudgetedStart(t *testing.T) {
	for _, n := range []int{0, 1, 5, 16, 17, 40} {
		ids := make([]string, n)
		for i := range ids {
			ids[i] = fmt.Sprint(i)
		}
		first, all := map[string]bool{}, map[string]bool{}
		for generation := range int64(n) {
			got := budgeted(ids, generation)
			if len(got) != min(n, maxMissingChecks) {
				t.Fatalf("%d of %d", len(got), n)
			}
			first[got[0]] = true
			for _, id := range got {
				all[id] = true
			}
		}
		if len(all) != n || n > 1 && len(first) < 2 || n <= maxMissingChecks && len(first) != n {
			t.Errorf("%d ids: %d reached, %d came first", n, len(all), len(first))
		}
	}
}

// TestNewCopyUnkeptMeanwhile: a copy read for a torrent nothing is bound to
// any more is not recorded.
func TestNewCopyUnkeptMeanwhile(t *testing.T) {
	ctx := t.Context()
	w := newReadyWorld(t)
	keeps, holds := map[string]Keep{}, map[string]Hold{}
	l := observed(nil)
	for i := 1; i <= 2; i++ {
		k, h := trackedCopy(t, w.s, i, "p", "a", fmt.Sprint(i))
		id := fmt.Sprint("new", i)
		keeps[id], holds[id], l.Items[id] = k, h, ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
	}
	first := ""
	l.CopyFacts = func(id, _ string, _ []BoundFile) []CopyFact {
		if first == "" {
			first = id
			for other, k := range keeps {
				if other != id {
					must(w.s.RemoveReason(ctx, k.ID, owner))
				}
			}
		}
		return []CopyFact{CopyHas}
	}
	w.clock.db = w.clock.db.Add(accountInterval)
	check(t, w.s.CompleteRead(ctx, must(w.s.StartRead(ctx, "p", "a")), l))
	for id, h := range holds {
		recorded := slices.ContainsFunc(must(w.s.AllRoutes(ctx, h.ID)), func(r Route) bool { return r.ItemID == id })
		if recorded != (id == first) {
			t.Errorf("%s recorded %v, the first was %s", id, recorded, first)
		}
	}
}

// TestNewCopyUnknownFile: a binding without an exact file is lost with its
// item, and no copy is read for it.
func TestNewCopyUnknownFile(t *testing.T) {
	w, _ := newListWorld(t)
	w.account("p", "cred", "a")
	k, h := trackedCopy(t, w.s, 1, "p", "a", "1")
	must(w.db.ExecContext(t.Context(), `UPDATE keep_bindings SET file_path='',file_size=0`))
	check(t, w.s.RefreshList(t.Context(), []int64{k.ID}))
	for range 2 {
		if asked := w.readCopy(map[string]int{"9": 1}, map[string][]listedFile{"9": {episodeFile(1)}}); len(asked) != 0 {
			t.Errorf("read %v", asked)
		}
	}
	if got := w.states(h); got != "1:gone/2" {
		t.Error(got)
	}
	if got := w.state(k); got != "needs-you/gone-from-account" {
		t.Error(got)
	}
}

// TestNewCopyKeepsOrigin: an item Keep added and recorded, not tracked yet,
// is refreshed under its own origin.
func TestNewCopyKeepsOrigin(t *testing.T) {
	ctx := t.Context()
	w, _ := newListWorld(t)
	_, h := trackedCopy(t, w.s, 1, "p", "a", "1")
	check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "9", Origin: OriginAdded, Status: RoutePending}))
	w.readCopy(map[string]int{"9": 1}, map[string][]listedFile{"9": {{Path: "movie", Size: 1024, Selected: true}}})
	rs := must(w.s.AllRoutes(ctx, h.ID))
	i := slices.IndexFunc(rs, func(r Route) bool { return r.ItemID == "9" })
	if len(rs) != 2 || rs[i].Origin != OriginAdded || rs[i].Status != RoutePresent {
		t.Fatal(rs)
	}
}

// TestNewCopyProtectedBeforeItIsRead: the reader asks for a removal of the
// new item after the reference that protects it is committed. That
// reference is the bound hold with its recorded route, present or gone: it
// protects every item of the hash, the new id included, on that account.
func TestNewCopyProtectedBeforeItIsRead(t *testing.T) {
	for _, status := range []RouteStatus{RoutePresent, RouteGone} {
		w := newReadyWorld(t)
		w.account("p", "cred", "a")
		_, h := trackedCopy(t, w.s, 1, "p", "a", "1")
		must(w.db.ExecContext(t.Context(), `UPDATE keep_routes SET status=?`, status))
		ref := ItemRef{ClaimID: "c", ProviderID: "p", CredentialFP: "cred", ItemID: "9", InfoHash: strings.ToUpper(h.ContentKey), OnAccount: []string{"p"}, Configured: []string{"p"}}
		if held, err := w.s.ItemProtected(t.Context(), ref); err != nil || !held {
			t.Errorf("%s: protected=%v %v", status, held, err)
		}
	}
}

// TestNewCopyStaleReading: an account replaced while the files were read
// records nothing.
func TestNewCopyStaleReading(t *testing.T) {
	ctx := t.Context()
	w := newReadyWorld(t)
	_, h := trackedCopy(t, w.s, 1, "p", "a", "1")
	w.clock.db = w.clock.db.Add(accountInterval)
	l, current := observed(nil), true
	l.Items["9"] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
	l.Current = func() bool { return current }
	l.CopyFacts = func(_, _ string, bound []BoundFile) []CopyFact {
		current = false
		return factsOf([]listedFile{{Path: "movie", Size: 1024, Selected: true}}, bound)
	}
	if err := w.s.CompleteRead(ctx, must(w.s.StartRead(ctx, "p", "a")), l); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if rs := must(w.s.AllRoutes(ctx, h.ID)); len(rs) != 1 || rs[0].Misses != 0 {
		t.Fatal(rs)
	}
}

// newLockWorld is a readyWorld whose writes keep the list and the history,
// with the locks of both.
func newLockWorld(t *testing.T) *readyWorld {
	t.Helper()
	w := newReadyWorld(t)
	nameTables(t, w.db)
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.configured()} })
	return w
}

// behind runs write on the store, in a transaction of its own, while block
// holds a row of id, and returns once it waits for that. PostgreSQL only.
func (w *readyWorld) behind(block string, id int64, write func(context.Context, *Store) error) (*sql.Tx, <-chan error) {
	w.t.Helper()
	blocker := must(w.db.BeginTx(w.t.Context(), nil))
	w.t.Cleanup(func() { blocker.Rollback() })
	must(blocker.ExecContext(w.t.Context(), block, id))
	return blocker, w.waits(1, write)
}

// waits starts write and returns once n backends wait for a lock.
func (w *readyWorld) waits(n int, write func(context.Context, *Store) error) <-chan error {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(w.t.Context(), 30*time.Second)
	w.t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- write(ctx, w.s) }()
	for waiting := 0; waiting < n; {
		select {
		case err := <-done:
			w.t.Fatalf("the writer did not wait: %v", err)
		default:
		}
		check(w.t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0`).Scan(&waiting))
	}
	return done
}

// TestNewCopyLockOrder: a reading that records copies of several holds, and
// finds the lost copy of another again, locks all of those holds, ascending,
// before any of their routes (locks.go): stopped at one it has no later hold
// and no route yet, not even one that was recorded before.
func TestNewCopyLockOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		blocked int // the hold it is stopped at
		free    int // the later ones
	}{
		{"at a copy that is back", 0, 2},
		{"at the last new copy", 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLockWorld(t)
			w.account("p", "cred", "a")
			ctx := t.Context()
			l := observed(nil)
			var holds []Hold
			for i := range 3 {
				_, h := trackedCopy(t, w.s, i+1, "p", "a", fmt.Sprint(i))
				holds = append(holds, h)
				if i == 0 {
					must(w.db.ExecContext(ctx, `UPDATE keep_routes SET status='gone',misses=2,gone_at=1`))
					l.Items["0"] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
					continue
				}
				id := fmt.Sprint("new", i)
				check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: id, Origin: OriginAdded, Status: RoutePending}))
				l.Items[id] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
			}
			l.CopyFacts = func(_, _ string, bound []BoundFile) []CopyFact {
				return factsOf([]listedFile{{Path: "movie", Size: 1024, Selected: true}}, bound)
			}
			w.clock.db = w.clock.db.Add(accountInterval)
			a := must(w.s.StartRead(ctx, "p", "a"))
			if store.DialectOf(w.db) != store.Postgres {
				check(t, w.s.CompleteRead(ctx, a, l)) // SQLite serializes writers
			} else {
				blocker, done := w.behind(`SELECT id FROM keep_holds WHERE id=? FOR UPDATE`, holds[tc.blocked].ID, func(ctx context.Context, s *Store) error {
					return s.CompleteRead(ctx, a, l)
				})
				var n int
				check(t, blocker.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT item_id FROM keep_routes FOR UPDATE SKIP LOCKED) r`).Scan(&n))
				if n != 5 {
					t.Errorf("%d of 5 routes are free while the reading waits for a hold", n)
				}
				check(t, blocker.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT id FROM keep_holds WHERE id>? FOR UPDATE SKIP LOCKED) h`, holds[tc.blocked].ID).Scan(&n))
				if n != tc.free {
					t.Errorf("%d of %d later holds are free while the reading waits for one", n, tc.free)
				}
				check(t, blocker.Rollback())
				check(t, <-done)
			}
			for i, h := range holds {
				if rs := must(w.s.AllRoutes(ctx, h.ID)); len(rs) != min(i, 1)+1 || rs[len(rs)-1].Status != RoutePresent {
					t.Errorf("hold %d has %+v", h.ID, rs)
				}
			}
			w.exact("after the reading")
			wantSaid(t, w.s, core.MovieKey(1), "kept owner", "found-again")
			wantSaid(t, w.s, core.MovieKey(2), "kept owner")
			wantSaid(t, w.s, core.MovieKey(3), "kept owner")
		})
	}
}

// TestNewCopyJudgedAgain: the bindings can change until the reading has
// locked the torrent. It then records nothing and is made again.
func TestNewCopyJudgedAgain(t *testing.T) {
	ctx := t.Context()
	w := newLockWorld(t)
	w.account("p", "cred", "a")
	_, h := trackedCopy(t, w.s, 1, "p", "a", "1")
	l := observed(nil)
	l.Items["9"] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
	l.CopyFacts = func(_, _ string, bound []BoundFile) []CopyFact {
		return factsOf([]listedFile{{Path: "movie", Size: 1024, Selected: true}}, bound)
	}
	const change = `UPDATE keep_bindings SET file_path='other',revision=revision+1`
	w.clock.db = w.clock.db.Add(accountInterval)
	if store.DialectOf(w.db) != store.Postgres {
		must(w.db.ExecContext(ctx, change)) // SQLite serializes writers
	} else {
		a := must(w.s.StartRead(ctx, "p", "a"))
		blocker, done := w.behind(`SELECT id FROM keep_holds WHERE id=? FOR UPDATE`, h.ID, func(ctx context.Context, s *Store) error {
			return s.CompleteRead(ctx, a, l)
		})
		must(blocker.ExecContext(ctx, change))
		check(t, blocker.Commit())
		if err := <-done; !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
		if got := w.states(h); got != "1:present/0" {
			t.Fatal(got)
		}
	}
	check(t, w.s.CompleteRead(ctx, must(w.s.StartRead(ctx, "p", "a")), l))
	if got := w.states(h); got != "1:present/1" {
		t.Fatal(got)
	}
}

// TestNewCopyHealthyReading: a reading that finds every recorded copy asks
// nothing for the other listed copies, of the account or of the store. With
// the table of open adds gone, the look at a torrent's copies fails.
func TestNewCopyHealthyReading(t *testing.T) {
	ctx := t.Context()
	w, _ := newListWorld(t)
	w.pack(episodeFile(1), episodeFile(2))
	files := map[string][]listedFile{"new": {episodeFile(1), episodeFile(2)}}
	must(w.db.ExecContext(ctx, `ALTER TABLE keep_dispatches RENAME TO keep_later`))
	read := func(ids ...string) error {
		w.clock.db = w.clock.db.Add(accountInterval)
		l := observed(nil)
		for _, id := range ids {
			l.Items[id] = ListedCopy{Hash: hashOf(1), Status: RoutePresent}
		}
		l.CopyFacts = func(id, _ string, bound []BoundFile) []CopyFact {
			t.Error("asked for", id)
			return factsOf(files[id], bound)
		}
		return w.s.CompleteRead(ctx, must(w.s.StartRead(ctx, "p", "a")), l)
	}
	for range 2 {
		check(t, read("old", "new"))
	}
	// The check itself: without the recorded one the look is made.
	if err := read("new"); err == nil {
		t.Fatal("the copies of a missing item were not looked at")
	}
}

// TestReadRoutesAscend: every writer of several of an account's routes takes
// them in key order (locks.go), here with the account under two provider
// entries, which a reading visits by entry first: stopped at the first
// route, it holds none of the others.
func TestReadRoutesAscend(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(context.Context, *readyWorld, *Store, ReadStart, Listing) error
	}{
		{"a reading with new copies", func(ctx context.Context, _ *readyWorld, s *Store, a ReadStart, l Listing) error {
			return s.CompleteRead(ctx, a, l)
		}},
		{"another user on the entry", func(ctx context.Context, _ *readyWorld, s *Store, _ ReadStart, _ Listing) error {
			return s.RememberAccount(ctx, "p", "cred", "b", func() bool { return true })
		}},
		{"the next deadline", func(ctx context.Context, w *readyWorld, s *Store, a ReadStart, _ Listing) error {
			return s.FinishAccountRead(ctx, a, w.clock.db, false)
		}},
		{"the owner accepts the losses", func(ctx context.Context, w *readyWorld, s *Store, _ ReadStart, _ Listing) error {
			return Service{Store: s}.ConfirmAccountLoss(ctx, Principal{ID: 1, Owner: true}, "a", setOf(t, w.s, "a"))
		}},
		{"the last unkeep", func(ctx context.Context, _ *readyWorld, s *Store, _ ReadStart, _ Listing) error {
			_, err := s.RemoveReason(ctx, must(s.Find(ctx, core.MovieKey(1), ScopeTitle, AutoSlot)).ID, owner)
			return err
		}},
		{"a torrent of an earlier version", func(ctx context.Context, _ *readyWorld, s *Store, _ ReadStart, _ Listing) error {
			k := must(s.Find(ctx, core.MovieKey(1), ScopeTitle, AutoSlot))
			return s.SeedAccountRead(ctx, must(s.Bindings(ctx, k.ID))[0].HoldID)
		}},
		{"replaced accounts again", func(ctx context.Context, _ *readyWorld, s *Store, _ ReadStart, _ Listing) error {
			return s.PrepareAccountReads(ctx, nil)
		}},
		{"replaced accounts again, beside a failed copy off the schedule", func(ctx context.Context, _ *readyWorld, s *Store, _ ReadStart, _ Listing) error {
			return s.PrepareAccountReads(ctx, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			w := newLockWorld(t)
			w.account("p", "cred", "a")
			w.account("q", "cred-q", "a")
			l := observed(nil)
			var first Hold
			for i := 1; i <= 3; i++ {
				_, h := trackedCopy(t, w.s, i, "p", "a", fmt.Sprint(i))
				if i == 1 {
					first = h
					// The entry a reading visits last has the lowest torrent.
					check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "q", AccountFP: "a", ItemID: "1", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}}))
				}
				l.Items[fmt.Sprint("new", i)] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
			}
			// The first one's row is the newest in the table.
			must(w.db.ExecContext(ctx, `UPDATE keep_routes SET misses=1,first_miss_at=1`))
			must(w.db.ExecContext(ctx, `UPDATE keep_routes SET misses=misses WHERE hold_id=? AND provider_id='p'`, first.ID))
			must(w.db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
			l.CopyFacts = func(_, _ string, bound []BoundFile) []CopyFact {
				return factsOf([]listedFile{{Path: "movie", Size: 1024, Selected: true}}, bound)
			}
			w.clock.db = w.clock.db.Add(accountInterval)
			a := must(w.s.StartRead(ctx, "p", "a"))
			if strings.HasPrefix(tc.name, "replaced accounts again") {
				must(w.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=-1`))
			}
			if strings.HasSuffix(tc.name, "off the schedule") {
				must(w.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=NULL,status='failed' WHERE hold_id=?`, first.ID))
			}
			if store.DialectOf(w.db) != store.Postgres {
				check(t, tc.run(ctx, w, w.s, a, l)) // SQLite serializes writers
				return
			}
			blocker, done := w.behind(`SELECT item_id FROM keep_routes WHERE hold_id=? AND provider_id='p' FOR UPDATE`, first.ID, func(ctx context.Context, s *Store) error {
				return tc.run(ctx, w, s, a, l)
			})
			var n int
			check(t, blocker.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT item_id FROM keep_routes FOR UPDATE SKIP LOCKED) r`).Scan(&n))
			if n != 4 {
				t.Errorf("%d of 4 routes are free while the writer waits for the first", n)
			}
			check(t, blocker.Rollback())
			check(t, <-done)
		})
	}
}

// TestUnkeepBesideReading: the last unkeep of a torrent with two routes and
// a reading that counts their misses wait for each other's routes in one
// order, whichever comes first, and both finish.
func TestUnkeepBesideReading(t *testing.T) {
	for _, unkeepFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("unkeep first=%t", unkeepFirst), func(t *testing.T) {
			ctx := t.Context()
			w := newLockWorld(t)
			w.account("p", "cred", "a")
			w.account("q", "cred-q", "a")
			k, h := trackedCopy(t, w.s, 1, "p", "a", "1")
			check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "q", AccountFP: "a", ItemID: "1", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}}))
			// The table has the second route first.
			must(w.db.ExecContext(ctx, `UPDATE keep_routes SET misses=misses WHERE provider_id='p'`))
			w.clock.db = w.clock.db.Add(accountInterval)
			a := must(w.s.StartRead(ctx, "p", "a"))
			writers := []func(context.Context, *Store) error{
				func(ctx context.Context, s *Store) error { return s.CompleteRead(ctx, a, observed(nil)) },
				func(ctx context.Context, s *Store) error {
					_, err := s.RemoveReason(ctx, k.ID, owner)
					return err
				},
			}
			if unkeepFirst {
				slices.Reverse(writers)
			}
			if store.DialectOf(w.db) != store.Postgres {
				for _, write := range writers {
					check(t, write(ctx, w.s))
				}
			} else {
				blocker, first := w.behind(`SELECT item_id FROM keep_routes WHERE hold_id=? AND provider_id='p' FOR UPDATE`, h.ID, func(ctx context.Context, s *Store) error {
					return writers[0](ctx, s)
				})
				second := w.waits(2, writers[1]) // for the blocker or the first writer
				check(t, blocker.Rollback())
				check(t, <-first)
				check(t, <-second)
			}
			for _, r := range must(w.s.AllRoutes(ctx, h.ID)) {
				var due sql.NullInt64
				check(t, w.db.QueryRowContext(ctx, `SELECT next_due FROM keep_routes WHERE provider_id=?`, r.ProviderID).Scan(&due))
				if due.Valid {
					t.Errorf("the route on %s is still on the schedule", r.ProviderID)
				}
			}
		})
	}
}
