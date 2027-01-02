package livetv

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/store"
)

// A channel is found by its identity as soon as it is saved, and no longer once it is
// switched off or gone. Asking again reads no channel anew.
func TestChannelsAreFoundByTheirIdentity(t *testing.T) {
	s := testService(t, Options{})
	guid := func(id string) string {
		t.Helper()
		g, err := ids.StringGUID(ids.Channel, id)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	save := func(id string, enabled bool) {
		t.Helper()
		if _, err := s.SaveChannel(t.Context(), Channel{ID: id, Name: id, Number: "1", Kind: "iptv", Enabled: enabled, StreamURL: "https://example.invalid/" + id}); err != nil {
			t.Fatal(err)
		}
	}
	find := func(id string) bool {
		t.Helper()
		c, found, more, err := s.ChannelByGUID(t.Context(), guid(id))
		if err != nil || more || found && c.ID != id {
			t.Fatalf("%s: %q, %t, %t, %v", id, c.ID, found, more, err)
		}
		return found
	}
	if find("one") {
		t.Error("a channel that isn't there is found")
	}
	for i := range 5 {
		save(fmt.Sprint("channel-", i), i != 3)
	}
	save("one", true)
	if !find("one") || !find("channel-4") || find("channel-3") {
		t.Error("the channels that are on aren't those that are found")
	}
	before := s.guids.Load()
	if got, err := s.GuideChannelIDsByGUID(t.Context(), []string{guid("channel-4"), guid("channel-3"), guid("nobody"), "x", guid("one")}); err != nil || !slices.Equal(got, []string{"channel-4", "one"}) {
		t.Errorf("a guide's channels: %v, %v", got, err)
	}
	if s.guids.Load() != before {
		t.Error("the same lineup was worked out again")
	}
	save("one", false)
	if find("one") {
		t.Error("a channel that was switched off is still found")
	}
	save("channel-3", true)
	if !find("channel-3") {
		t.Error("a channel that was switched on isn't found")
	}
	// Two with one identity are none.
	index := *s.guids.Load()
	n, _ := guidNumber(guid("channel-4"))
	index.at[n] = -1
	if id, more := index.find(guid("channel-4")); id != "" || !more {
		t.Errorf("an ambiguous identity is %q, %t", id, more)
	}
}

// A beta's index goes, and what the beta asks with stays: a beta server can stand beside
// this one, or come back.
func TestTheBetasIndexGoesAndItsQuestionsWork(t *testing.T) {
	ctx := store.WithMigrationCeiling(context.Background(), map[string]int{"livetv_channel_guid": 1})
	var db *sql.DB
	var err error
	url := os.Getenv(store.TestPostgresEnv)
	if url != "" {
		db, err = store.OpenTestPostgres(ctx, url)
	} else {
		db, err = store.OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE INDEX livetv_channel_guid ON livetv_channels(ether_channel_guid(id))`)
	exec(`INSERT INTO livetv_channels(id,data) VALUES('one','{"id":"one","enabled":true}')`)
	if err := store.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	indexes := `SELECT COUNT(*) FROM sqlite_master WHERE name='livetv_channel_guid'`
	if url != "" {
		indexes = `SELECT COUNT(*) FROM pg_indexes WHERE schemaname=current_schema() AND indexname='livetv_channel_guid'`
	}
	var left int
	if err := db.QueryRowContext(t.Context(), indexes).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d indexes are left, %v", left, err)
	}
	guid, err := ids.StringGUID(ids.Channel, "one")
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err := db.QueryRowContext(t.Context(), `SELECT id FROM livetv_channels WHERE ether_channel_guid(id)=?`, guid).Scan(&id); err != nil || id != "one" {
		t.Errorf("the beta's question: %q, %v", id, err)
	}
}
