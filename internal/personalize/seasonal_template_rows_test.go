package personalize

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// halloweenSlot is a Home seasonal row using the built-in Halloween
// template, active on testNow.
func halloweenSlot(t *testing.T, pos int) core.Row {
	t.Helper()
	row := core.Row{ID: NewRowID(),
		Source: core.RowSource{Kind: core.RowSourceSeasonal, Seasonal: &core.SeasonalConfig{
			Holidays: []core.SeasonalHoliday{{ID: core.HolidayHalloween, Enabled: true}},
		}},
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: pos, Audience: core.Audience{Mode: core.AudienceEveryone}},
	}
	if id := row.Source.Seasonal.Active(testNow).ID; id != core.HolidayHalloween {
		t.Fatalf("test needs Halloween active on %s, got %q", testNow.Format("2006-01-02"), id)
	}
	return row
}

// A Home seasonal slot serving a built-in holiday template reaches the
// collection service on the production path. The owner-row revision pass
// used to look the "seasonal-template:" id up as a saved collection, fail,
// and drop the slot, so LayoutSeasonalRow never ran and the holiday row
// never reached Home on any client (Plex, Jellyfin/Emby, Vela, Silo).
func TestSeasonalTemplateSlotReachesRealCollectionService(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var studio *collections.Service
	h := newHarness(t, func(opts *Options) {
		studio, err = collections.New(db, opts.Catalog, quietLogger(), collections.WithNow(func() time.Time { return testNow }))
		if err != nil {
			t.Fatal(err)
		}
		opts.Collections = studio
	})
	const template = "seasonal-halloween"
	const slot = seasonalTemplateRef + template
	const slug = "home-holiday-" + template
	saved := func() int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM collections_specs WHERE slug=?`, slug).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	owner := &core.User{ID: 1, IsOwner: true}

	// The template resolves to a revision before its collection exists,
	// and resolving it never saves the collection.
	before, err := studio.LayoutRowInputRevision(ctx, owner, slot)
	if err != nil {
		t.Fatalf("seasonal template slot has no input revision: %v", err)
	}
	if before == "" {
		t.Fatal("seasonal template slot has an empty input revision")
	}
	if n := saved(); n != 0 {
		t.Fatalf("resolving the revision saved the holiday collection (%d rows)", n)
	}
	if _, err := studio.LayoutRowInputRevision(ctx, owner, seasonalTemplateRef+"not-a-holiday"); err == nil {
		t.Fatal("an unknown seasonal template resolved to a revision")
	}

	mustSavePage(t, h.e, rpage(core.PageHome, halloweenSlot(t, 1)))
	h.rebuild(*owner)
	// A waited Home read returns after its owner-row publication, which
	// is what opens the holiday template.
	h.e.home(ctx, owner, hubContext(testNow, core.DeviceTV), "", 12, true)
	if n := saved(); n != 1 {
		t.Fatalf("Home's publication never opened the holiday template: %d %q rows saved", n, slug)
	}

	// Saving the collection keeps the slot's revision, so the slot stays
	// in the owner-row scope it was published under.
	after, err := studio.LayoutRowInputRevision(ctx, owner, slot)
	if err != nil {
		t.Fatalf("saved seasonal template slot has no input revision: %v", err)
	}
	if after != before {
		t.Fatalf("seasonal slot revision moved when its collection was saved: %s -> %s", before, after)
	}
}

// noSeasonalRevision is a collection host whose revision pass rejects the
// seasonal slot (how the real service behaved before it resolved
// templates; a host can still reject it, for example on a read error).
type noSeasonalRevision struct{ *keptListCollections }

func (n noSeasonalRevision) LayoutRowInputRevision(_ context.Context, _ *core.User, id string) (string, error) {
	if strings.HasPrefix(id, seasonalTemplateRef) {
		return "", core.ErrNotFound
	}
	return id, nil
}

// A lead read (a library page's dedupe pass over Home) without a published
// seasonal row drops the seasonal slot by id. It used to drop the last
// placed id, which is a real row when the revision pass had already
// removed the seasonal slot.
func TestLeadReadNeverCutsRealOwnerRowForSeasonalSlot(t *testing.T) {
	const listKind = "plugin:streaming/netflix"
	action := core.PluginListRowID(listKind, map[string]string{"genre": "Action"})
	cols := &keptListCollections{rows: map[string]core.CollectionRow{}, gate: make(chan struct{})}
	h := newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		var items []core.Title
		for j := 0; j < 6; j++ {
			items = append(items, cat.titles[movieKey(6, j)])
		}
		cols.rows[action] = core.CollectionRow{Hub: core.Hub{ID: action, Title: "Latest Netflix Movies", Type: core.TypeMovie, Items: items}}
		o.Collections = noSeasonalRevision{cols}
	})
	// Registered after the harness, so this runs before the engine closes.
	t.Cleanup(func() { close(cols.gate) })
	owner := core.User{ID: 1, IsOwner: true}
	list := prow(listKind, core.PlacementPinned, 1)
	list.Source.Params = map[string]string{"genre": "Action"}
	mustSavePage(t, h.e, rpage(core.PageHome, list, halloweenSlot(t, 2)))
	h.rebuild(owner)

	h.e.homeLeadFor(t.Context(), &owner, hubContext(testNow, core.DeviceTV), 12, false, nil)
	_, published := cols.reads()
	if !slices.Contains(published, action) {
		t.Fatalf("lead read cut the placed row %s: published reads %v", action, published)
	}
	for _, read := range published {
		if strings.HasPrefix(read, seasonalTemplateRef) {
			t.Fatalf("lead read opened seasonal template %s", read)
		}
	}
}
