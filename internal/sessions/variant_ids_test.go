package sessions

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVariantRegistryPointLookups(t *testing.T) {
	db := store.OpenTest(t)
	key := core.MovieKey(603)
	first := NewVariantIDs(db, time.Now)
	wanted := first.IDFor(key, "selected")
	for i := int64(1); i <= 8; i++ {
		first.IDFor(core.MovieKey(i), "unrelated")
	}
	restarted := NewVariantIDs(db, time.Now)
	if len(restarted.byID) != 0 {
		t.Fatal("eager registry load")
	}
	ref, ok := restarted.Lookup(wanted)
	if !ok || ref.Key != key || ref.ReleaseID != "selected" {
		t.Fatalf("persisted lookup: %+v %v", ref, ok)
	}
	if len(restarted.byID) != 1 {
		t.Fatalf("lookup loaded %d mappings, want one", len(restarted.byID))
	}
	if id := restarted.IDFor(key, "selected"); id != wanted {
		t.Fatal("restart changed id")
	}
	// Occupied hash values are checked using a point read too.
	collision := VariantHash(key, "collision")
	if _, err := db.Exec(`INSERT INTO variants_ids(media_id,rating_key,release_id,last_seen) VALUES(?,?,?,?)`, collision, int64(core.MovieKey(99)), "occupied", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if got := restarted.IDFor(key, "collision"); got == collision {
		t.Fatal("persisted collision was overwritten")
	}
	if len(restarted.byID) > 3 {
		t.Fatal("collision scanned registry")
	}
}

// A cache generation may end between a touch and its flush, or between
// a client receiving an ID and pruning protecting that client's live pair.
func TestVariantRegistryRetentionAcrossEviction(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Now()
	r := NewVariantIDs(db, func() time.Time { return now })
	touched := VariantRef{Key: core.MovieKey(1), ReleaseID: "touched"}
	live := VariantRef{Key: core.MovieKey(2), ReleaseID: "live"}
	expired := VariantRef{Key: core.MovieKey(3), ReleaseID: "expired"}
	ids, err := r.IDsFor(ctx, []VariantRef{touched, live, expired})
	if err != nil {
		t.Fatal(err)
	}

	now = now.Add(variantRetention + time.Hour)
	if got := r.IDFor(touched.Key, touched.ReleaseID); got != ids[touched] {
		t.Fatal("lookup before eviction missed")
	}
	for i := int64(0); len(r.byID) < maxVariantIDs; i++ {
		r.cacheLocked(-i-1, variantEntry{ref: VariantRef{Key: core.MovieKey(i + 4)}})
	}
	// A reverse lookup of a row outside the cache must enforce the same cap.
	miss := VariantRef{Key: core.MovieKey(4), ReleaseID: "uncached"}
	missID := NewVariantIDs(db, func() time.Time { return now }).IDFor(miss.Key, miss.ReleaseID)
	if ref, ok := r.Lookup(missID); !ok || ref != miss {
		t.Fatalf("reverse lookup across eviction = %+v, %v", ref, ok)
	}
	if len(r.byID) > maxVariantIDs || len(r.byPair) != len(r.byID) {
		t.Fatal("reverse lookup left the cache over capacity or its indexes out of sync")
	}

	if _, err := r.Prune(ctx, nil, []VariantRef{live}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []VariantRef{touched, live} {
		if got, ok := r.Lookup(ids[ref]); !ok || got != ref {
			t.Fatalf("prune lost %v after eviction", ref)
		}
	}
	if _, ok := r.byID[ids[expired]]; ok {
		t.Fatal("prune kept an expired, unreferenced mapping in the cache")
	}
	if got, ok := r.Lookup(ids[expired]); !ok || got != expired {
		t.Fatal("prune lost a previously issued binding")
	}
}

func TestReadVariantIDsDoesNotPublishMissesOrTouchHits(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Now()
	writer := NewVariantIDs(db, func() time.Time { return now })
	key := core.MovieKey(603)
	legacy := VariantRef{Key: key, ReleaseID: "legacy"}
	legacyID := writer.IDFor(key, legacy.ReleaseID)
	if legacyID == 0 {
		t.Fatal("failed to publish legacy binding")
	}
	concrete := VariantRef{Key: key, ReleaseID: "observed"}
	if err := partids.Publish(ctx, db, key, []string{concrete.ReleaseID}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour * 24)
	reader := NewVariantIDs(db, func() time.Time { return now })
	choice := VariantRef{Key: key, ReleaseID: partids.ReleaseChoicePrefix + concrete.ReleaseID}
	missing := VariantRef{Key: key, ReleaseID: "no stored source"}
	ids, err := reader.ReadIDs(ctx, []VariantRef{legacy, concrete, choice, missing})
	if err != nil {
		t.Fatal(err)
	}
	if ids[legacy] != legacyID || ids[concrete] == 0 || ids[choice] == 0 || ids[choice] == ids[concrete] || ids[missing] != 0 {
		t.Fatalf("unexpected read projection: %v", ids)
	}
	for _, want := range []VariantRef{legacy, concrete, choice} {
		if got, ok := reader.Lookup(ids[want]); !ok || got != want {
			t.Fatalf("replay of %d: %+v, %v", ids[want], got, ok)
		}
	}
	if len(reader.pending) != 0 {
		t.Fatalf("reads scheduled writes: %v", reader.pending)
	}
}
