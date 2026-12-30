package safety

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestFlushOfflinePastDeletedViewer(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO auth_users(id,plex_id,created_at,updated_at) VALUES(1,1,0,0),(2,2,0,0)`); err != nil {
		t.Fatal(err)
	}
	end := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []int64{1, 2} {
		s.CountOffline(id, end.Add(-time.Minute), end)
	}
	// The watch table has no foreign key. Make a missing viewer a permanent write error.
	if _, err := db.Exec(`DROP TABLE safety_watch_days`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE safety_watch_days(user_id BIGINT NOT NULL CHECK(user_id<>1), day TEXT NOT NULL,
		seconds BIGINT NOT NULL DEFAULT 0, bonus_minutes INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(user_id, day))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM auth_users WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	s.FlushOffline(ctx)
	s.offline.Range(func(id, _ any) bool {
		t.Errorf("viewer %v still waiting", id)
		return true
	})
	var seconds int
	if err := db.QueryRow(`SELECT seconds FROM safety_watch_days WHERE user_id=2`).Scan(&seconds); err != nil || seconds != 60 {
		t.Fatalf("remaining viewer got %d seconds, %v", seconds, err)
	}
}
