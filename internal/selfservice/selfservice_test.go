package selfservice

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestLockDefaultFollowsOwnerRestrictionUntilStored(t *testing.T) {
	var doc Document
	if doc.Locked(KeyRating, false) {
		t.Fatal("an unrestricted setting starts unlocked")
	}
	if !doc.Locked(KeyRating, true) {
		t.Fatal("a rating limit the owner already set starts locked")
	}
	doc.Materialize(map[string]bool{KeyBedtime: true})
	if len(doc.Locks) != len(Keys) {
		t.Fatalf("locks = %v, want every key", doc.Locks)
	}
	if !doc.Locked(KeyBedtime, false) {
		t.Fatal("a materialized lock keeps the owner's restriction")
	}
	if doc.Locked(KeyRating, true) {
		t.Fatal("a limit the viewer set after the first write must not lock them out")
	}
}

func TestOwnerChangeLocksRestrictedSetting(t *testing.T) {
	doc := Document{Locks: map[string]bool{KeyRating: false, KeyBedtime: false}}
	// The owner set a rating limit after the viewer's first save.
	if !doc.LockRestricted(map[string]bool{KeyRating: true}, KeyRating, KeyBedtime) {
		t.Fatal("a new owner limit must lock the setting")
	}
	if !doc.Locks[KeyRating] || doc.Locks[KeyBedtime] {
		t.Fatalf("locks = %v: only the restricting setting locks", doc.Locks)
	}
	// The owner unlocked it again; clearing the limit does not lock it.
	doc.Locks[KeyRating] = false
	if doc.LockRestricted(map[string]bool{}, KeyRating) || doc.Locks[KeyRating] {
		t.Fatal("removing a limit must not lock the setting")
	}
}

func TestKidKeys(t *testing.T) {
	if got := KeysFor(true); !slices.Equal(got, []string{KeyLibraries, KeyHome, KeyLanguages, KeyQuality, KeyCatalogue}) {
		t.Fatalf("kid keys = %v", got)
	}
	if Allowed(KeyRating, true) || Allowed(KeyLiveTV, true) || Allowed(KeyBlocked, true) || Allowed(KeyBedtime, true) {
		t.Fatal("a Kids account must not change rating, Live TV, blocks or bedtime")
	}
	if !Allowed(KeyRating, false) || Allowed("nope", false) {
		t.Fatal("adult keys")
	}
	if len(KeysFor(false)) != len(Keys) {
		t.Fatal("an adult gets every key")
	}
}

func TestHiddenLibraryKeepsAdultOffUntilOwnerTurnsItOn(t *testing.T) {
	doc := Document{HiddenLibraries: []int64{3}}
	if !doc.HiddenLibrary(7, true) {
		t.Fatal("an adult library is hidden by default")
	}
	if doc.HiddenLibrary(8, false) || !doc.HiddenLibrary(3, false) {
		t.Fatal("ordinary libraries follow the viewer's own list")
	}
	doc.AdultLibraries = []int64{7}
	if doc.HiddenLibrary(7, true) {
		t.Fatal("the owner turned the adult library on")
	}
	doc.HiddenLibraries = append(doc.HiddenLibraries, 7)
	if !doc.HiddenLibrary(7, true) {
		t.Fatal("the viewer can still hide an adult library the owner turned on")
	}
}

func TestArrangeHidesAndOrders(t *testing.T) {
	items := []int64{1, 2, 3, 4, 5}
	id := func(v int64) int64 { return v }
	got := Arrange(items, id, func(v int64) bool { return v == 2 }, []int64{5, 9, 3, 5})
	if want := []int64{5, 3, 1, 4}; !slices.Equal(got, want) {
		t.Fatalf("arranged = %v, want %v", got, want)
	}
	if !slices.Equal(items, []int64{1, 2, 3, 4, 5}) {
		t.Fatal("Arrange changed its input")
	}
	if got := Arrange(items, id, nil, nil); !slices.Equal(got, items) {
		t.Fatalf("no preference = %v", got)
	}
}

func TestStoreRoundTripAndRevision(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	s := New(db)
	if _, stored, err := s.Get(ctx, 4); err != nil || stored {
		t.Fatalf("empty get: %v %v", stored, err)
	}
	doc := Document{HiddenLibraries: []int64{2, 2, -1}, HiddenRows: []string{"trending", "bogus", "trending"}, LibraryOrder: []int64{3, 1}}
	doc.Materialize(nil)
	if err := s.Put(ctx, 4, doc); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, 4, doc); err != nil {
		t.Fatal(err)
	}
	got, stored, err := s.Get(ctx, 4)
	if err != nil || !stored {
		t.Fatalf("get: %v %v", stored, err)
	}
	if !slices.Equal(got.HiddenLibraries, []int64{2}) || !slices.Equal(got.HiddenRows, []string{"trending"}) || !slices.Equal(got.LibraryOrder, []int64{3, 1}) {
		t.Fatalf("stored = %+v", got)
	}
	if !s.Cached(ctx, 4).RowHidden("trending") {
		t.Fatal("cached copy")
	}
	var revision int
	if err := db.QueryRowContext(ctx, `SELECT revision FROM selfservice_viewers WHERE viewer_id=4`).Scan(&revision); err != nil || revision != 2 {
		t.Fatalf("revision = %d, %v", revision, err)
	}
}

func TestSeedAdultLibrariesKeepsThemForCurrentWatchersOnce(t *testing.T) {
	ctx := context.Background()
	s := New(store.OpenTest(t))
	calls := 0
	watchers := func(_ context.Context, lib int64) ([]int64, error) {
		calls++
		if lib == 9 {
			return []int64{4, 5}, nil
		}
		return nil, nil
	}
	if err := s.SeedAdultLibraries(ctx, []int64{9, 10}, watchers); err != nil {
		t.Fatal(err)
	}
	for _, viewer := range []int64{4, 5} {
		doc, stored, err := s.Get(ctx, viewer)
		if err != nil || !stored || doc.HiddenLibrary(9, true) || !doc.HiddenLibrary(10, true) {
			t.Fatalf("viewer %d: %+v stored=%v err=%v", viewer, doc, stored, err)
		}
		if doc.Locks != nil {
			t.Fatalf("seeding must keep the upgrade lock default, got %v", doc.Locks)
		}
	}
	if _, stored, _ := s.Get(ctx, 6); stored {
		t.Fatal("a viewer who never watched adult titles got a document")
	}
	if err := s.SeedAdultLibraries(ctx, []int64{9, 10}, watchers); err != nil || calls != 2 {
		t.Fatalf("second run: calls=%d err=%v", calls, err)
	}
}

func TestOfferedRowKindsFollowWhatHomeShowed(t *testing.T) {
	s := New(nil)
	if got := s.OfferedRowKinds(7, nil); !slices.Equal(got, HomeRowKinds) {
		t.Fatalf("before any Home every kind is offered, got %v", got)
	}
	s.NoteHomeRows(7, []string{"trending", "continue-watching", "not-a-kind", ""})
	if got, want := s.OfferedRowKinds(7, nil), []string{"continue-watching", "trending"}; !slices.Equal(got, want) {
		t.Fatalf("offered %v, want %v", got, want)
	}
	// A row the viewer hid never reaches Home again; it stays offered so
	// they can bring it back.
	if got, want := s.OfferedRowKinds(7, []string{"hidden-gems"}), []string{"continue-watching", "trending", "hidden-gems"}; !slices.Equal(got, want) {
		t.Fatalf("offered %v, want %v", got, want)
	}
	if got := s.OfferedRowKinds(8, nil); !slices.Equal(got, HomeRowKinds) {
		t.Fatalf("another viewer is unaffected, got %v", got)
	}
}
