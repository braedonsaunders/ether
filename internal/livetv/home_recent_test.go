package livetv

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRecentHomeChannelsComeFromTheViewingHistory(t *testing.T) {
	migrationDialects(t, func(t *testing.T, db *sql.DB) {
		ctx := t.Context()
		now := time.Date(2026, time.December, 20, 12, 20, 0, 0, time.UTC)
		// Two servers of a cluster share only the database.
		first := &Service{o: Options{DB: db, Now: func() time.Time { return now }}}
		second := &Service{o: Options{DB: db, Now: func() time.Time { return now }}}
		play := func(id, channel string, viewer int64, ago time.Duration, watched int64, attempt any) {
			t.Helper()
			if _, err := db.ExecContext(ctx, `INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,
				started,updated,channel_id,watched_ms,attempt_ms) VALUES(?,?,1,'','','','','',?,0,?,?,?)`,
				id, viewer, now.Add(-ago).Unix(), channel, watched, attempt); err != nil {
				t.Fatal(err)
			}
		}
		check := func(viewer int64, want ...string) {
			t.Helper()
			for _, s := range []*Service{first, second} {
				if got, err := s.recentHomeIDs(ctx, &core.User{ID: viewer}); err != nil || !slices.Equal(got, want) {
					t.Fatalf("viewer %d: %v, %v; want %v", viewer, got, err, want)
				}
			}
		}
		play("a1", "news", 1, 3*time.Hour, 60_000, nil)
		play("a2", "sports", 1, 2*time.Hour, 5_000, nil)
		play("old", "films", 1, homeRecentWindow+time.Second, 60_000, nil)
		play("film", "", 1, time.Minute, 60_000, nil)
		play("failed", "broken", 1, time.Minute, 0, nil)
		play("attempt", "tried", 1, time.Minute, 60_000, int64(0))
		play("b1", "music", 2, time.Minute, 60_000, nil)
		check(1, "sports", "news")
		check(2, "music")
		check(3)
		revision := first.recentHomeRevision(ctx, &core.User{ID: 1})
		if revision == "" || revision != second.recentHomeRevision(ctx, &core.User{ID: 1}) {
			t.Fatalf("servers disagree on revision %q", revision)
		}

		play("a3", "news", 1, time.Minute, 60_000, nil)
		check(1, "news", "sports")
		if got := first.recentHomeRevision(ctx, &core.User{ID: 1}); got == revision || got == "" {
			t.Fatalf("revision after watching another channel: %q", got)
		}

		// Clearing the history deletes the viewer's plays.
		if _, err := db.ExecContext(ctx, `DELETE FROM stats_plays WHERE user_id=1`); err != nil {
			t.Fatal(err)
		}
		check(1)
		if got := first.recentHomeRevision(ctx, &core.User{ID: 1}); got != "" {
			t.Fatalf("revision after clearing the history: %q", got)
		}
		check(2, "music")
	})
}

func TestHomeOnNowStartsWithRecentChannels(t *testing.T) {
	s := testService(t, Options{})
	ctx := core.WithLiveApp(t.Context(), "silo")
	viewer, other := &core.User{ID: 7}, &core.User{ID: 8}
	// The last watched channel lies past the end of the prepared selection.
	const channels = homeChannelLimit + 20
	for n := 1; n <= channels; n++ {
		id := "channel-" + strconv.Itoa(n)
		data, err := json.Marshal(Channel{ID: id, Number: strconv.Itoa(n), Name: id, Kind: "iptv", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES(?,?)`, id, data); err != nil {
			t.Fatal(err)
		}
	}
	// Direct SQL bypasses the lineup commit path; read channel existence as a commit would.
	s.enabled(ctx)
	now := s.o.Now()
	read := func(u *core.User) []string {
		t.Helper()
		if err := s.WaitForAppAvailability(ctx, u); err != nil {
			t.Fatal(err)
		}
		ctx, stats := store.WithQueryStats(ctx)
		row, _, err := s.HomeOnNow(ctx, u, now, now.Add(time.Hour), homeChannelLimit)
		if err != nil {
			t.Fatal(err)
		}
		if stats.MaxRows() > homeChannelLimit || stats.Queries() > 20 {
			t.Fatalf("unbounded Home live read: %d queries, up to %d rows", stats.Queries(), stats.MaxRows())
		}
		ids := make([]string, len(row))
		for i, c := range row {
			ids[i] = c.ID
		}
		return ids
	}
	lineup := read(viewer)
	if len(lineup) != homeChannelLimit || lineup[0] != "channel-1" {
		t.Fatalf("row without a history: %v", lineup)
	}
	before := s.HomeOnNowRevision(ctx, viewer)

	watch := func(id, channel string, ago time.Duration) {
		t.Helper()
		if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,
			started,updated,channel_id,watched_ms) VALUES(?,?,1,'','','','','',?,0,?,60000)`,
			id, viewer.ID, now.Add(-ago).Unix(), channel); err != nil {
			t.Fatal(err)
		}
	}
	last := "channel-" + strconv.Itoa(channels)
	watch("one", "channel-3", 2*time.Hour)
	watch("two", last, time.Hour)
	watch("gone", "channel-deleted", time.Minute)
	got := read(viewer)
	if want := []string{last, "channel-3", "channel-1", "channel-2", "channel-4"}; len(got) < 5 || !slices.Equal(got[:5], want) {
		t.Fatalf("row = %v, want it to start with %v", got, want)
	}
	if len(got) > homeChannelLimit || len(slices.Compact(slices.Sorted(slices.Values(got)))) != len(got) {
		t.Fatalf("row repeats a channel or is too long: %v", got)
	}
	if after := s.HomeOnNowRevision(ctx, viewer); before == "" || after == before {
		t.Fatalf("revision %q did not change from %q", after, before)
	}
	if row := read(other); !slices.Equal(row, lineup) {
		t.Fatalf("another viewer's row changed: %v", row)
	}
	if _, err := s.o.DB.ExecContext(ctx, `DELETE FROM stats_plays WHERE user_id=?`, viewer.ID); err != nil {
		t.Fatal(err)
	}
	if row := read(viewer); !slices.Equal(row, lineup) || s.HomeOnNowRevision(ctx, viewer) != before {
		t.Fatalf("row after clearing the history: %v", row)
	}
}
