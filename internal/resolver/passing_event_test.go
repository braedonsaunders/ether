package resolver

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cardigann"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPassingEmptyGrabDoesNotCondemnRelease(t *testing.T) {
	ctx := context.Background()
	cfg := config.Indexer{ID: "example", Name: "Example", URL: "https://fakeusenet.invalid/", Kind: config.IndexerKindCardigann, Definition: "fakeusenet", Protocol: "usenet", Enabled: true}
	ix := cardigann.New(cardigann.Options{HTTPClient: &http.Client{Transport: houseTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}})
	data, err := os.ReadFile("../cardigann/testdata/usenet.yml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Install(ctx, data, "", ""); err != nil {
		t.Fatal(err)
	}
	b, err := ix.Backend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rel := core.Release{ID: "example-release", Name: "Example", NZBURL: cfg.URL + "grab"}
	_, err = b.FetchNZB(ctx, rel, nil)
	if err == nil {
		t.Fatal("empty download accepted")
	}
	at := time.Unix(1700000000, 0)
	s := &Service{now: func() time.Time { return at }}
	if permanentGrabFailure(err) {
		s.recordFailedValidation(ctx, rel, validation{err: err})
	}
	at = at.Add(23 * time.Hour)
	if s.recentlyFailedRelease(rel) {
		t.Fatalf("still skipped after 23 hours for one empty download: %v", err)
	}
}

// The day that 0.4 gave a release for such an answer ends with the update; what an
// indexer or a check said of the post itself stays.
func TestUpdateLetsGoOfOddAnswers(t *testing.T) {
	db := store.OpenTest(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// The schema is ready, but the server has not yet run the cleanup.
	exec(`DELETE FROM schema_migrations WHERE component=? AND version=1`, legacyNZBAnswersBackfill)
	exec(store.BackfillPending(legacyNZBAnswersBackfill))
	reasons := map[string]bool{ // stays
		`example: the download for "x" is not an NZB`:                                      false,
		`newznab: response for "x" is not an NZB: the indexer sent an HTML page (9 bytes)`: false,
		"nzb: invalid document: XML syntax error on line 9: unexpected EOF":                false,
		"newznab error 300: No such item":                                                  true,
		core.ErrArticleMissing.Error():                                                     true,
	}
	now := time.Now()
	for reason := range reasons {
		exec(`INSERT INTO resolver_failed_grabs(content_id,reason,updated_at) VALUES (?,?,?)`, reason, reason, now.Unix())
	}
	// More than one cleanup chunk is needed even if other marks are kept.
	exec(`WITH RECURSIVE entries(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM entries WHERE n<501)
	      INSERT INTO resolver_failed_grabs(content_id,reason,updated_at)
	      SELECT 'legacy-' || CAST(n AS TEXT), 'not an NZB', ? FROM entries`, now.Unix())
	s := New(&fakeIndexer{}, nil, db, testCfg(), Options{Now: func() time.Time { return now }})
	t.Cleanup(func() { _ = s.Close() })
	for reason, stays := range reasons {
		if s.recentlyFailedGrabKey(reason) != stays {
			t.Errorf("startup included the wrong mark for %q", reason)
		}
		s.reloadFailedGrab(t.Context(), reason)
		if s.recentlyFailedGrabKey(reason) != stays {
			t.Errorf("reload included the wrong mark for %q", reason)
		}
	}
	// A fresh mark can reuse the old wording and even replace the same key.
	const renewed = "legacy-2"
	s.noteFailedGrab(t.Context(), []string{renewed}, "nzb: invalid document")
	if err := store.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	reasons[renewed] = true
	for reason, stays := range reasons {
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM resolver_failed_grabs WHERE content_id=?`, reason).Scan(&n); err != nil || (n == 1) != stays {
			t.Errorf("%q: %d rows, stays %v, %v", reason, n, stays, err)
		}
	}
	var remaining int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM resolver_failed_grabs WHERE `+legacyNZBAnswer).Scan(&remaining); err != nil || remaining != 0 {
		t.Errorf("remaining legacy answers: %d, %v", remaining, err)
	}
}
