package plex

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// hookedActivityStore is an in-memory PlaybackActivityStore that runs afterExpire
// once ExpireActivities has returned, standing in for a stop that lands between
// the janitor's decisions.
type hookedActivityStore struct {
	mu          sync.Mutex
	m           map[string]frontend.PlaybackActivity
	afterExpire func()
}

func (h *hookedActivityStore) HasActivity(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.m[id]
	return ok
}
func (h *hookedActivityStore) EnsureActivity(id string, key int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.m[id]; !ok && key > 0 {
		h.m[id] = frontend.PlaybackActivity{ID: id, SessionKey: key}
	}
}
func (h *hookedActivityStore) UpsertActivity(id string, fn func(*frontend.PlaybackActivity)) frontend.PlaybackActivity {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.m[id]
	a.ID = id
	fn(&a)
	h.m[id] = a
	return a
}
func (h *hookedActivityStore) RemoveActivity(id string) (frontend.PlaybackActivity, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a, ok := h.m[id]
	delete(h.m, id)
	return a, ok
}
func (h *hookedActivityStore) ListActivities() []frontend.PlaybackActivity {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []frontend.PlaybackActivity
	for _, a := range h.m {
		out = append(out, a)
	}
	return out
}
func (h *hookedActivityStore) RenewActivity(id string, notAfter, updatedAt time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	a, ok := h.m[id]
	if !ok || a.State == "stopped" || a.UpdatedAt.After(notAfter) {
		return false
	}
	a.UpdatedAt = updatedAt
	h.m[id] = a
	return true
}
func (h *hookedActivityStore) ExpireActivities(now time.Time, ttl time.Duration) []frontend.PlaybackActivity {
	h.mu.Lock()
	var out []frontend.PlaybackActivity
	for id, a := range h.m {
		if now.Sub(a.UpdatedAt) > ttl {
			out = append(out, a)
			delete(h.m, id)
		}
	}
	h.mu.Unlock()
	if h.afterExpire != nil {
		h.afterExpire()
	}
	return out
}

// A silent entry retained for active media must not be removed and then
// re-created: a stop landing in between found nothing to remove and the
// entry came back.
func TestRetainedActivityIsNotResurrectedByConcurrentStop(t *testing.T) {
	f, _ := issue94Fixture(t, true, "open")
	store := &hookedActivityStore{m: map[string]frontend.PlaybackActivity{}}
	f.srv.sessions.bind(store)
	h := []string{"X-Plex-Client-Identifier", "phone", "X-Plex-Session-Identifier", "play-race"}
	for _, path := range []string{"decision?", "start.m3u8?"} {
		if r := f.get(t, "/video/:/transcode/universal/"+path+issue94Query("trans-race", 3000), h...); r.Code != 200 {
			t.Fatalf("%s %d", path, r.Code)
		}
	}
	if r := f.get(t, "/:/timeline?ratingKey=1000000000000550&state=playing&time=1000", h...); r.Code != 200 {
		t.Fatal(r.Code)
	}
	entries := f.srv.sessions.list()
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	id := entries[0].id
	encoder, ok := f.srv.plexHLSSession("trans-race")
	if !ok {
		t.Fatal("missing encoder")
	}
	fake := encoder.(*fakeHLS)
	now := fixedNow.Add(5 * time.Minute)
	fake.ServeSegment(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), 1)
	fake.lastAccess = now
	store.afterExpire = func() { f.srv.sessions.remove(id) } // the stop
	if expired := f.srv.expirePlaybackActivities(now, 3*time.Minute); len(expired) != 0 {
		t.Fatalf("active media fetch expired the entry: %d", len(expired))
	}
	if f.srv.sessions.has(id) {
		t.Fatal("entry was resurrected after a stop removed it")
	}
}

// Renewing an entry takes no playback gate: one viewer's slow playback
// operation must not hold the janitor, and so every viewer's expiry, behind
// it. Cancelling the server stands in for the gate's deadline (the server's
// lifetime) passing while the gate is busy.
func TestRetainedActivityRenewalDoesNotWaitOnThePlaybackGate(t *testing.T) {
	f, _ := issue94Fixture(t, true, "open")
	h := []string{"X-Plex-Client-Identifier", "phone", "X-Plex-Session-Identifier", "play-gate"}
	for _, path := range []string{"decision?", "start.m3u8?"} {
		if r := f.get(t, "/video/:/transcode/universal/"+path+issue94Query("trans-gate", 3000), h...); r.Code != 200 {
			t.Fatalf("%s %d", path, r.Code)
		}
	}
	if r := f.get(t, "/:/timeline?ratingKey=1000000000000550&state=playing&time=1000", h...); r.Code != 200 {
		t.Fatal(r.Code)
	}
	entries := f.srv.sessions.list()
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	e := entries[0]
	encoder, ok := f.srv.plexHLSSession("trans-gate")
	if !ok {
		t.Fatal("missing encoder")
	}
	now := fixedNow.Add(5 * time.Minute)
	fake := encoder.(*fakeHLS)
	fake.ServeSegment(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), 1)
	fake.lastAccess = now

	unlock, err := f.srv.lockPlaybackOwner(context.Background(), e.user.ID, e.client.ClientID)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	f.srv.cancel()

	if expired := f.srv.expirePlaybackActivities(now, 3*time.Minute); len(expired) != 0 {
		t.Fatalf("entry served by active media expired while the gate was busy: %d", len(expired))
	}
	if !f.srv.sessions.has(e.id) {
		t.Fatal("entry was dropped")
	}
}

// Renewal never creates an entry, never touches a stopped one, and leaves one
// a newer timeline already refreshed.
func TestSessionActivitiesRenewOnlyWhatIsPresent(t *testing.T) {
	t0 := fixedNow
	for name, bind := range map[string]func(*sessionActivities){
		"local":  func(*sessionActivities) {},
		"broker": func(a *sessionActivities) { a.bind(&hookedActivityStore{m: map[string]frontend.PlaybackActivity{}}) },
	} {
		t.Run(name, func(t *testing.T) {
			a := newSessionActivities()
			bind(a)
			if a.renew("gone", t0, t0.Add(time.Minute)) || a.has("gone") {
				t.Fatal("renewing an absent entry created it")
			}
			a.update("live", func(e *playEntry) { e.state, e.updatedAt = "playing", t0 })
			if !a.renew("live", t0, t0.Add(time.Minute)) {
				t.Fatal("present entry not renewed")
			}
			if got := a.update("live", func(*playEntry) {}); !got.updatedAt.Equal(t0.Add(time.Minute)) {
				t.Fatalf("updatedAt = %v", got.updatedAt)
			}
			if a.renew("live", t0, t0.Add(2*time.Minute)) {
				t.Fatal("entry refreshed by a newer timeline was overwritten")
			}
			a.update("live", func(e *playEntry) { e.state = "stopped" })
			if a.renew("live", t0.Add(time.Hour), t0.Add(2*time.Hour)) {
				t.Fatal("stopped entry renewed")
			}
		})
	}
}
