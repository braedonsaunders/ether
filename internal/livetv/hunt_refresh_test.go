package livetv

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestHuntAbandonedRefreshDoesNotBlockOwnerForHalfHour(t *testing.T) {
	t.Setenv(store.TestPostgresEnv, "")
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clock := &testClock{now: guideTestNow}
	// Only the durable lease survives a crash. There is no refresh worker.
	old := &Service{o: Options{DB: db, Now: clock.Now}}
	lease, err := old.acquireRefresh(t.Context(), "home")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.release()
	replacement := &Service{o: Options{DB: db, Now: clock.Now}}
	clock.Set(guideTestNow.Add(30 * time.Minute))
	next, err := replacement.acquireRefreshWait(t.Context(), "home", 0)
	if err != nil {
		t.Fatalf("owner edit still blocked after 30 minutes without a worker: %v", err)
	}
	next.release()
}
