package migrate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// parkedCatalog holds the first title lookup of an import until release is
// closed. The import's caller goes away at that moment, as a closed page does.
type parkedCatalog struct {
	watchlistCatalog
	leave   context.CancelFunc
	release chan struct{}
	lookups atomic.Int32
}

func (c *parkedCatalog) Get(ctx context.Context, k core.RatingKey) (*core.Title, error) {
	if c.lookups.Add(1) == 1 {
		c.leave()
		// An import still tied to its caller ends here instead of waiting.
		select {
		case <-c.release:
		case <-ctx.Done():
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.watchlistCatalog.Get(ctx, k)
}

func importJobCall(t *testing.T, ctx context.Context, h http.Handler, method, path, body string, out any) int {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body)))
	if out != nil && rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
		}
	}
	return rec.Code
}

// An import answers at once, goes on without its caller, and can be found again
// by a reloaded page until it is done. Asking twice does not import twice.
func TestImportRunsBehindItsRequest(t *testing.T) {
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO auth_users(id,plex_id,created_at,updated_at) VALUES(1,99,0,0)`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	catalog := &parkedCatalog{leave: cancel, release: make(chan struct{})}
	svc := New(db, catalog)
	t.Cleanup(svc.Close)
	plan, err := svc.savePlan(t.Context(), Plan{Source: "machine", Viewers: []Viewer{{LocalUserID: 1}},
		Items: []Item{{Viewer: 1, Key: core.MovieKey(11), Watchlist: true, Views: 1, ViewedAt: 1700000000}}})
	if err != nil {
		t.Fatal(err)
	}
	h := svc.Handler()
	body := `{"id":"` + plan.ID + `"}`

	var started ImportStatus
	if code := importJobCall(t, ctx, h, http.MethodPost, "/import", body, &started); code != http.StatusOK || started.Status != "running" {
		t.Fatalf("start = %d %+v, want a running import", code, started)
	}
	var again ImportStatus
	importJobCall(t, t.Context(), h, http.MethodPost, "/import", body, &again)
	var jobs Jobs
	importJobCall(t, t.Context(), h, http.MethodGet, "/jobs?viewer=1&source=plex", "", &jobs)
	var polled ImportStatus
	importJobCall(t, t.Context(), h, http.MethodGet, "/import/"+plan.ID, "", &polled)
	if again.Status != "running" || polled.Status != "running" || polled.Plan != nil {
		t.Fatalf("while running: second start %+v, poll %+v", again, polled)
	}
	if jobs.Import == nil || jobs.Import.Status != "running" || jobs.Import.Plan == nil || len(jobs.Import.Plan.Items) != 1 {
		t.Fatalf("a reloaded page finds %+v, want the running import with its plan", jobs.Import)
	}
	var other Jobs
	importJobCall(t, t.Context(), h, http.MethodGet, "/jobs?viewer=2&source=plex", "", &other)
	if other.Import != nil {
		t.Fatalf("another viewer sees %+v", other.Import)
	}

	close(catalog.release)
	svc.running.Wait()
	importJobCall(t, t.Context(), h, http.MethodGet, "/import/"+plan.ID, "", &polled)
	if polled.Status != "done" || polled.Done != 1 || polled.Total != 1 || polled.Plan == nil || !polled.Plan.Imported {
		t.Fatalf("after the import: %+v", polled)
	}
	if got := catalog.lookups.Load(); got != 1 {
		t.Fatalf("%d title lookups, want one import", got)
	}
}

func TestImportFailureIsReported(t *testing.T) {
	db := store.OpenTest(t)
	svc := New(db, watchlistCatalog{})
	t.Cleanup(svc.Close)
	plan, err := svc.savePlan(t.Context(), Plan{Source: "csv:trakt:history", Lists: []List{{Kind: "invalid", Viewer: 1, Keys: []core.RatingKey{core.MovieKey(11)}}}})
	if err != nil {
		t.Fatal(err)
	}
	h := svc.Handler()
	if code := importJobCall(t, t.Context(), h, http.MethodPost, "/import", `{"id":"`+plan.ID+`"}`, nil); code != http.StatusOK {
		t.Fatalf("start = %d", code)
	}
	svc.running.Wait()
	var jobs Jobs
	importJobCall(t, t.Context(), h, http.MethodGet, "/jobs?viewer=1&source=csv", "", &jobs)
	if jobs.Import == nil || jobs.Import.Status != "error" || jobs.Import.Plan.Imported {
		t.Fatalf("a failed import reports %+v", jobs.Import)
	}
	if code := importJobCall(t, t.Context(), h, http.MethodPost, "/import", `{"id":"gone"}`, nil); code != http.StatusBadRequest {
		t.Fatalf("an unknown preview = %d, want a refusal at once", code)
	}
}

// In a cluster the page's next question can reach a node that does not have the
// job. It answers from what the database says.
func TestImportStatusOnAnotherNode(t *testing.T) {
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO auth_users(id,plex_id,created_at,updated_at) VALUES(1,99,0,0)`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	catalog := &parkedCatalog{leave: cancel, release: make(chan struct{})}
	here, there := New(db, catalog), New(db, catalog)
	t.Cleanup(here.Close)
	t.Cleanup(there.Close)
	plan, err := here.savePlan(t.Context(), Plan{Source: "machine",
		Items: []Item{{Viewer: 1, Key: core.MovieKey(11), Watchlist: true, Views: 1, ViewedAt: 1700000000}}})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(want string) {
		t.Helper()
		var got ImportStatus
		code := importJobCall(t, t.Context(), there.Handler(), http.MethodGet, "/import/"+plan.ID, "", &got)
		if code != http.StatusOK || got.Status != want {
			t.Fatalf("the other node answers %d %+v, want %q", code, got, want)
		}
	}
	ask("error") // nobody runs it and it is not imported

	body := `{"id":"` + plan.ID + `"}`
	importJobCall(t, ctx, here.Handler(), http.MethodPost, "/import", body, nil)
	// SQLite has one node, so only PostgreSQL has a running import to report.
	if store.DialectOf(db) == store.Postgres {
		ask("running")
		var again ImportStatus
		importJobCall(t, t.Context(), there.Handler(), http.MethodPost, "/import", body, &again)
		if again.Status != "running" {
			t.Fatalf("a second start on the other node = %+v", again)
		}
	}
	close(catalog.release)
	here.running.Wait()
	there.running.Wait()
	ask("done")
	if got := catalog.lookups.Load(); got != 1 {
		t.Fatalf("%d title lookups, want one import", got)
	}
	if code := importJobCall(t, t.Context(), there.Handler(), http.MethodGet, "/import/gone", "", nil); code != http.StatusNotFound {
		t.Fatalf("an unknown plan = %d", code)
	}
}
