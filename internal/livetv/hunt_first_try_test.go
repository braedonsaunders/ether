package livetv

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/livetvtest"
)

// Airings must be searchable while the channel index is still being built.
func TestHuntFirstLiveSearchFindsProgrammeBeforeIndexIsBuilt(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	s := testService(t, Options{Now: func() time.Time { return now }})

	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	c := Channel{ID: "c1", Name: "Station One", Number: "1", Kind: "iptv", Enabled: true, SourceID: "provider", GuideID: "c1", Group: "News", StreamURL: "https://example.invalid/live"}
	b, _ := json.Marshal(c)
	if _, err = tx.ExecContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES(?,?)`, c.ID, b); err != nil {
		t.Fatal(err)
	}
	p := Programme{Start: now.Add(-time.Minute), End: now.Add(time.Hour), Item: Item{Title: "Zebra Crossing Live", Rating: "G"}}
	pb, _ := json.Marshal(p)
	if _, err = livetvtest.InsertAiring(ctx, tx, "provider", "c1", p.Start.UnixMilli(), p.End.UnixMilli(), pb); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveOwnerGroups(ctx, []OwnerGroup{{ID: "news", Name: "News", Groups: []OwnerGroupSource{{SourceID: "provider", Name: "News"}}}}); err != nil {
		t.Fatal(err)
	}

	// Hold the service in the middle of backfill so a fast worker cannot
	// finish before the first search reads the readiness flag.
	s.searchMu.Lock()
	s.searchBuilding = true
	s.searchMu.Unlock()
	host := liveTVHost{s: s}
	owner := &core.User{ID: 1, IsOwner: true}
	first, err := host.SearchLiveTV(ctx, owner, "Zebra", 20)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Partial || len(first.Programmes) != 1 || first.Programmes[0].Item.Title != p.Item.Title {
		t.Fatalf("search during channel backfill = %+v, want partial results including %q", first, p.Item.Title)
	}
}
