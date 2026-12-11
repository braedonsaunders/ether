package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/releasereports"
	"github.com/braedonsaunders/ether/internal/resolver"
)

func badReleaseOwnerApp(t *testing.T) (*App, func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	a := setupTestApp(t, true)
	if err := a.playback.ReconcilePins(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.users.SetOwner(context.Background(), plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://localhost/ether/api/bad-releases/"+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1000"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Plex-Token", "test-owner")
		r.Header.Set("X-Ether-Request", "1")
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w
	}
	return a, call
}

// Blocking a bad release puts it on the blocklist with the owner's reason,
// and its cached bytes are cleared once nothing uses it any more.
func TestBadReleaseBlocksWithReasonAndClearsCacheWhenUnused(t *testing.T) {
	old := badReleaseClearEvery
	badReleaseClearEvery = 10 * time.Millisecond
	t.Cleanup(func() { badReleaseClearEvery = old })
	a, call := badReleaseOwnerApp(t)
	ctx := context.Background()
	if err := a.cache.Put("rel", 0, []byte("cached")); err != nil {
		t.Fatal(err)
	}
	// A stream still reads it.
	if err := a.cache.Pin("rel", "playback:live"); err != nil {
		t.Fatal(err)
	}

	w := call("POST", "block", `{"releaseId":"rel","reason":"wrong_audio","note":"French dub","title":"The Signal","releaseName":"The.Signal.1999.1080p"}`)
	if w.Code != 200 {
		t.Fatalf("block %d %s", w.Code, w.Body)
	}
	var res badReleaseResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.CacheCleared || !res.CacheScheduled {
		t.Fatalf("result %+v, want the clear scheduled while in use", res)
	}
	if blocked, err := a.resolver.ReleaseBlocked(ctx, "rel"); err != nil || !blocked {
		t.Fatalf("blocked %v %v", blocked, err)
	}
	entries, _, err := a.resolver.Blocklist(ctx, resolver.BlockFilter{Source: resolver.BlockOwner})
	if err != nil || len(entries) != 1 {
		t.Fatalf("blocklist %+v %v", entries, err)
	}
	if e := entries[0]; e.ReleaseID != "rel" || e.Reason != "Wrong audio or language: French dub · Blocked from Activity" || !e.Manual || e.Name != "The.Signal.1999.1080p" {
		t.Fatalf("blocklist entry %+v", e)
	}
	if !a.cache.Has("rel", 0) {
		t.Fatal("bytes cleared while a stream still used them")
	}

	if err := a.cache.Unpin("rel", "playback:live"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for a.cache.Has("rel", 0) {
		if time.Now().After(deadline) {
			t.Fatal("bytes not cleared once the release was unused")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if w := call("POST", "block", `{"releaseId":"rel","reason":"boring"}`); w.Code != 400 {
		t.Fatalf("unknown reason %d", w.Code)
	}
}

func insertPlay(t *testing.T, a *App, id string, user int64, username, title, releaseID string, started int64) {
	t.Helper()
	if _, err := a.db.Exec(`INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,bytes,release_id,release_name) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, user, 603, username, title, "web", "Chrome", "directplay", started, started, 1000, releaseID, map[bool]string{true: "Release." + releaseID}[releaseID != ""]); err != nil {
		t.Fatal(err)
	}
}

// Viewers see only their own plays, report each release once, and the
// owner gets a notification and one grouped row per release.
func TestViewerReportsNotifyOwnerAndGroup(t *testing.T) {
	a, call := badReleaseOwnerApp(t)
	ctx := context.Background()
	insertPlay(t, a, "p1", 5, "ann", "The Signal", "relA", 100)
	insertPlay(t, a, "p2", 6, "bob", "The Signal", "relA", 200)
	insertPlay(t, a, "p3", 5, "ann", "Untracked", "", 300)
	ann := &core.User{ID: 5, Username: "ann"}
	bob := &core.User{ID: 6, Username: "bob"}
	rep := releaseReporter{a}

	var mu sync.Mutex
	var events []notify.Event
	if a.notifications == nil {
		t.Fatal("notifications unavailable")
	}
	stop := a.notifications.Subscribe(func(e notify.Event) {
		if e.Kind != "viewer.reported" {
			return // problems the test app logs on its own
		}
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	})
	defer stop()

	raw, err := rep.ReportablePlays(ctx, ann)
	if err != nil {
		t.Fatal(err)
	}
	plays := raw.(reportablePlays).Plays
	if len(plays) != 1 || plays[0].PlayID != "p1" || plays[0].ReleaseName != "Release.relA" || plays[0].Reported {
		t.Fatalf("ann's plays = %+v", plays)
	}
	if _, err := rep.ReportPlay(ctx, ann, "p2", releasereports.ReasonFake, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("reporting another viewer's play err = %v", err)
	}
	if _, err := rep.ReportPlay(ctx, ann, "p1", releasereports.ReasonFake, "Just a trailer"); err != nil {
		t.Fatal(err)
	}
	if _, err := rep.ReportPlay(ctx, ann, "p1", releasereports.ReasonBroken, ""); !errors.Is(err, releasereports.ErrDuplicate) {
		t.Fatalf("second report err = %v", err)
	}
	if _, err := rep.ReportPlay(ctx, bob, "p2", releasereports.ReasonOutOfSync, ""); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := append([]notify.Event(nil), events...)
	mu.Unlock()
	if len(got) != 2 || got[0].Kind != "viewer.reported" || !strings.Contains(got[0].Message, "ann reported The Signal: Fake.") || !strings.Contains(got[0].Message, "Just a trailer") {
		t.Fatalf("notifications = %+v", got)
	}
	raw, _ = rep.ReportablePlays(ctx, ann)
	if plays := raw.(reportablePlays).Plays; len(plays) != 1 || !plays[0].Reported {
		t.Fatalf("ann's plays after reporting = %+v", plays)
	}

	w := call("GET", "reports", "")
	var page releaseReportsPage
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
		t.Fatalf("reports %d %s", w.Code, w.Body)
	}
	if page.Open != 1 || len(page.Groups) != 1 || page.Groups[0].ReleaseID != "relA" || page.Groups[0].Count != 2 || page.Groups[0].Title != "The Signal" {
		t.Fatalf("owner reports = %+v", page)
	}
	if status := a.releaseReportsStatus(ctx).(map[string]int); status["open"] != 1 {
		t.Fatalf("badge status = %+v", status)
	}

	if w := call("POST", "reports/dismiss", `{"releaseId":"relA"}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"dismissed":2`) {
		t.Fatalf("dismiss %d %s", w.Code, w.Body)
	}
	if w := call("GET", "reports", ""); !strings.Contains(w.Body.String(), `"open":0`) {
		t.Fatalf("after dismiss %s", w.Body)
	}
	if blocked, _ := a.resolver.ReleaseBlocked(ctx, "relA"); blocked {
		t.Fatal("dismiss blocked the release")
	}

	// Block and find another closes the release's open reports.
	if _, err := rep.ReportPlay(ctx, ann, "p1", releasereports.ReasonFake, ""); err != nil {
		t.Fatal(err)
	}
	w = call("POST", "block", `{"releaseId":"relA","reason":"fake"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"reportsClosed":1`) {
		t.Fatalf("block from report %d %s", w.Code, w.Body)
	}
	if w := call("GET", "reports", ""); !strings.Contains(w.Body.String(), `"open":0`) {
		t.Fatalf("after block %s", w.Body)
	}
}
