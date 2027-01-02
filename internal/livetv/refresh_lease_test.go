package livetv

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	_ "github.com/braedonsaunders/ether/internal/cluster" // the table of servers
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A process that is gone leaves its lease behind. An owner's edit waits for it no longer
// than for a refresh that runs, and one that runs is waited for, here and on another server.
func TestARefreshThatIsGoneHoldsNobodyUp(t *testing.T) {
	db := store.OpenTest(t)
	clock := &testClock{now: guideTestNow}
	here, there := &Service{o: Options{DB: db, Now: clock.Now}}, &Service{o: Options{DB: db, Now: clock.Now}}
	free := func(s *Service, when string, want bool) {
		t.Helper()
		lease, err := s.acquireRefreshWait(t.Context(), "home", 0)
		if err != nil && !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("%s: %v", when, err)
		}
		if (err == nil) != want {
			t.Errorf("%s: free %t, want %t", when, err == nil, want)
		}
		if lease != nil {
			lease.release()
		}
	}
	gone, err := there.acquireRefresh(t.Context(), "home")
	if err != nil {
		t.Fatal(err)
	}
	defer gone.release()
	for at := time.Duration(0); at < 10*time.Minute; at += refreshLeaseKeep {
		clock.Set(guideTestNow.Add(at))
		if err := gone.keep(t.Context()); err != nil {
			t.Fatal(err)
		}
		free(here, "while it is kept", false)
	}
	clock.Set(clock.Now().Add(ownerEditLeaseWait))
	free(here, "after nobody kept it for as long as an edit waits", true)

	// What Ether 0.4.2 wrote stands for half an hour. It counts while a server runs that
	// ran when it was written.
	taken := clock.Now()
	var seen int64
	if seen, err = store.ClockMillis(t.Context(), store.DialectOf(db), db); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		started time.Time
		seen    int64
		free    bool
	}{
		{"no server registers", time.Time{}, 0, true},
		{"its server runs", taken.Add(-time.Hour), seen, false},
		{"its server was started again", taken.Add(time.Second), seen, true},
		{"its server was not seen for a while", taken.Add(-time.Hour), seen - (10 * time.Minute).Milliseconds(), true},
	} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO livetv_refresh_leases(id,holder,until_ms) VALUES(?,?,?)`, "home", "0123456789abcdef0123456789abcdef", taken.Add(wholeLeaseTime).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if tc.seen != 0 {
			if _, err := db.ExecContext(t.Context(), `INSERT INTO cluster_nodes(id,started_at,last_seen) VALUES(?,?,?)`, "node", tc.started.UnixMilli(), tc.seen); err != nil {
				t.Fatal(err)
			}
		}
		free(here, tc.name, tc.free)
		for _, q := range []string{`DELETE FROM livetv_refresh_leases`, `DELETE FROM cluster_nodes`} {
			if _, err := db.ExecContext(t.Context(), q); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A server that stood still while it refreshed a source comes back with an old list. Another
// one has refreshed the source meanwhile, or the owner has deleted it: neither is undone.
func TestALateRefreshWritesNothing(t *testing.T) {
	db := store.OpenTest(t)
	clock := &testClock{now: guideTestNow}
	here, there := testService(t, Options{DB: db, Now: clock.Now}), testService(t, Options{DB: db, Now: clock.Now})
	save := func(s *Service, lease *refreshLease, read *sourceSettings, name string) error {
		_, err := s.saveSourceImport(t.Context(), Source{ID: "home", Name: "Home", read: read},
			Fetched{Channels: []Channel{{ID: "one", Name: name, Kind: "iptv", Enabled: true, StreamURL: "https://example.invalid/" + name}}},
			guideForm{lean: true}, planProgrammes(nil), nil, lease, func() {})
		return err
	}
	stored := func() (names []string) {
		t.Helper()
		rows, err := db.QueryContext(t.Context(), `SELECT data FROM livetv_channels`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			var c Channel
			if err := errors.Join(rows.Scan(&raw), json.Unmarshal(raw, &c)); err != nil {
				t.Fatal(err)
			}
			names = append(names, c.Name)
		}
		return names
	}
	take := func(s *Service) *refreshLease {
		t.Helper()
		lease, err := s.acquireRefresh(t.Context(), "home")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.release)
		return lease
	}
	stoodStill := take(there)
	clock.Set(clock.Now().Add(ownerEditLeaseWait))
	if err := save(here, take(here), nil, "new"); err != nil {
		t.Fatal(err)
	}
	if err := save(there, stoodStill, nil, "old"); !errors.Is(err, errSourceBusy) {
		t.Errorf("the older refresh ended with %v", err)
	}
	if got := stored(); !slices.Equal(got, []string{"new"}) {
		t.Errorf("stored %v", got)
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM livetv_channels`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM livetv_sources`); err != nil {
		t.Fatal(err)
	}
	if err := save(here, here.refreshing["home"], &sourceSettings{}, "deleted"); !errors.Is(err, errSourceDeleted) {
		t.Errorf("the refresh of a deleted source ended with %v", err)
	}
	if got := stored(); len(got) != 0 {
		t.Errorf("stored %v of a deleted source", got)
	}
}
