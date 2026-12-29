package trakt

// H17: season, episode and person entries with an identity count as read
// in a watchlist snapshot (under their own kind), so a watchlist holding
// only such entries is a readable answer. A bare kind - no ID, no title -
// does not count.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestWatchlistSnapshotOtherKindsNeedIdentity(t *testing.T) {
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	body := `[]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	c := New(Options{
		Config:     config.Trakt{Enabled: true, ClientID: "cid", ClientSecret: "sec"},
		DB:         db,
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return now },
	})
	if err := c.saveTokens(context.Background(), Tokens{UserID: 7, AccessToken: "a", RefreshToken: "r", ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}

	body = `[{"type":"season","show":{"title":"Lost","ids":{"trakt":6}}},{"type":"person","person":{"name":"An Actor","ids":{"trakt":9}}},{"type":"episode"}]`
	snapshot, err := c.WatchlistSnapshot(context.Background(), 7)
	if err != nil || !snapshot.Complete {
		t.Fatalf("snapshot = %+v, %v", snapshot, err)
	}
	if len(snapshot.Unidentified) != 2 ||
		snapshot.Unidentified[0].Type != core.MediaType("season") ||
		snapshot.Unidentified[1].Type != core.MediaType("person") {
		t.Fatalf("unidentified = %+v, want one identified season and one identified person", snapshot.Unidentified)
	}

	body = `[{"type":"movie"},{"type":"person","person":{}}]`
	snapshot, err = c.WatchlistSnapshot(context.Background(), 7)
	if err != nil || !snapshot.Complete {
		t.Fatalf("snapshot = %+v, %v", snapshot, err)
	}
	if len(snapshot.Unidentified) != 0 || len(snapshot.Titles) != 0 {
		t.Fatalf("bare kinds counted as read: %+v", snapshot.Unidentified)
	}
}
