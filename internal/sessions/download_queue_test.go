package sessions

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDownloadQueueRestartIgnoresCancelledRun(t *testing.T) {
	st := NewDownloadQueueStore()
	u := &core.User{ID: 1}
	q := st.QueueFor(u.ID, "client", true)
	it := st.Add(q, u, core.Title{Key: core.MovieKey(1)}, core.ClientCaps{}, false, func() (core.DownloadBooking, string) {
		return core.DownloadBooking{ID: "fixture"}, ""
	})
	start := func() DownloadStart {
		t.Helper()
		jobs := st.StartReady(context.Background(), 1, func(*core.User) bool { return true })
		if len(jobs) != 1 || jobs[0].Item != it {
			t.Fatalf("started jobs = %v, want one run of item %d", jobs, it.ID)
		}
		return jobs[0]
	}
	old := start()
	t.Cleanup(st.StopForRestart)
	assertBusy := func() {
		t.Helper()
		if jobs := st.StartReady(context.Background(), 2, func(*core.User) bool { return true }); len(jobs) != 0 {
			t.Fatal("a replacement started while the cancelled worker was still cleaning up")
		}
	}
	st.StopForRestart()
	assertBusy()
	st.FinishRun(it)

	restarted := start()
	st.BeginRestart(q, []int64{it.ID})
	st.FinishRestart(it, core.DownloadBooking{ID: "restarted"}, "")
	assertBusy()
	if restarted.Context.Err() == nil {
		t.Fatal("restart did not cancel the worker")
	}
	st.FinishRun(it)
	current := start()
	st.Progress(old.Context, it, .75)
	st.Fail(old.Context, it, "old error")
	if st.Complete(old.Context, it, "old.mp4", 1, time.Now()) ||
		old.Context.Err() == nil || old.Run == current.Run ||
		it.Status != downloadDeciding || it.Progress != 0 || it.Booking.ID != "restarted" {
		t.Fatalf("cancelled run changed the new run: %+v", it)
	}
	if !st.Complete(current.Context, it, "current.mp4", 1, time.Now()) {
		t.Fatal("current run could not complete")
	}
}

func TestDownloadQueueAdmitsOnlyNewItems(t *testing.T) {
	st := NewDownloadQueueStore()
	u := &core.User{ID: 1}
	q := st.QueueFor(u.ID, "client", true)
	title := core.Title{Key: core.MovieKey(1)}
	caps := core.ClientCaps{}
	first := st.Add(q, u, title, caps, false, func() (core.DownloadBooking, string) { return core.DownloadBooking{ID: "fixture"}, "" })
	duplicate := st.Add(q, u, title, caps, false, func() (core.DownloadBooking, string) {
		t.Fatal("duplicate went through admission")
		return core.DownloadBooking{}, ""
	})
	if duplicate != first {
		t.Fatal("deduplicated item changed identity")
	}
	refused := st.Add(q, u, title, caps, true, func() (core.DownloadBooking, string) { return core.DownloadBooking{}, "quota" })
	t.Cleanup(st.StopForRestart)
	jobs := st.StartReady(context.Background(), 2, func(*core.User) bool { return true })
	if len(jobs) != 1 || jobs[0].Item != first || refused.Status != downloadError {
		t.Fatalf("jobs = %v, refused status = %q", jobs, refused.Status)
	}
}

func TestDownloadQueueEmptyPersistenceBounded(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	u := core.User{ID: 1}
	usersFn := func(context.Context) ([]core.User, error) { return []core.User{u}, nil }
	storageID := func() string { return "srv-1" }

	// Single empty queue survives Save -> Load.
	st := NewDownloadQueueStore()
	q := st.QueueFor(u.ID, "client", true)
	p := DownloadQueuePersistence{Queue: st, DB: db, StorageID: storageID, Users: usersFn}
	if err := p.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	reloaded := NewDownloadQueueStore()
	DownloadQueuePersistence{Queue: reloaded, DB: db, StorageID: storageID, Users: usersFn}.Load(ctx)
	got := reloaded.QueueByID(q.ID, u.ID, "client")
	if got == nil || got.ID != q.ID {
		t.Fatalf("reloaded QueueByID(%d) = %+v, want queue %d", q.ID, got, q.ID)
	}
	if reloaded.empty.Len() != 1 {
		t.Fatalf("reloaded empty LRU len = %d, want 1", reloaded.empty.Len())
	}

	// Restoring more than maxEmptyDownloadQueues keeps only the newest bounded set.
	many := NewDownloadQueueStore()
	total := maxEmptyDownloadQueues + 25
	for i := 1; i <= total; i++ {
		many.Mu.Lock()
		many.NextQueue = int64(i)
		mq := &DownloadQueue{ID: int64(i), UserID: u.ID, ClientID: fmt.Sprintf("client-%d", i)}
		many.Queues[mq.ID] = mq
		many.ByClient[downloadClientKey(u.ID, mq.ClientID)] = mq.ID
		many.Mu.Unlock()
	}
	if err := (DownloadQueuePersistence{Queue: many, DB: db, StorageID: storageID, Users: usersFn}).Save(); err != nil {
		t.Fatalf("Save many: %v", err)
	}
	bounded := NewDownloadQueueStore()
	DownloadQueuePersistence{Queue: bounded, DB: db, StorageID: storageID, Users: usersFn}.Load(ctx)
	if len(bounded.Queues) != maxEmptyDownloadQueues || bounded.empty.Len() != maxEmptyDownloadQueues {
		t.Fatalf("bounded queues=%d empty=%d, want %d", len(bounded.Queues), bounded.empty.Len(), maxEmptyDownloadQueues)
	}
	if bounded.QueueByID(1, u.ID, "client-1") != nil {
		t.Fatal("oldest empty queue was not evicted on Load")
	}
	newestID := int64(total)
	if bounded.QueueByID(newestID, u.ID, fmt.Sprintf("client-%d", newestID)) == nil {
		t.Fatalf("newest empty queue %d missing after Load", newestID)
	}
}
