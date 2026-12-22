package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

type mediuxLibraryTransport struct {
	mu     sync.Mutex
	calls  map[string]int
	poster []byte
}

func (f *mediuxLibraryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	path := req.URL.Path
	f.mu.Lock()
	f.calls[path]++
	f.mu.Unlock()
	header := make(http.Header)
	header.Set("Cache-Control", "public, no-cache")
	header.Set("ETag", `"test"`)
	if req.Header.Get("If-None-Match") == `"test"` {
		return &http.Response{StatusCode: http.StatusNotModified, Header: header, Body: http.NoBody}, nil
	}
	var body io.Reader
	switch path {
	case "/movies":
		body = strings.NewReader(`{"data":[{"chunk":0,"path":"/movies/chunks/0"}],"meta":{"scheme":"idRange","chunkSize":10000}}`)
	case "/movies/chunks/0":
		body = strings.NewReader(`{"data":[{"id":6100,"hasSets":true},{"id":6101,"hasSets":true},{"id":6102,"hasSets":false},{"id":6103,"hasSets":true},{"id":6104,"hasSets":true}]}`)
	case "/movies/6100/sets":
		body = strings.NewReader(`{"data":[{"id":10,"creator":{"username":"popular"},"language":"en","downloadCount":900},{"id":11,"creator":{"username":"fav"},"language":"xx","downloadCount":3}]}`)
	case "/movies/6103/sets":
		body = strings.NewReader(`{"data":[{"id":12,"creator":{"username":"fav"},"language":"xx","downloadCount":10}]}`)
	case "/movies/6104/sets":
		body = strings.NewReader(`{"data":[{"id":13,"creator":{"username":"fav"},"language":"xx","downloadCount":8}]}`)
	case "/movie-set/11", "/movie-set/12", "/movie-set/13":
		setID, movie := 11, 6100
		switch path {
		case "/movie-set/12":
			setID, movie = 12, 6103
		case "/movie-set/13":
			setID, movie = 13, 6104
		}
		body = strings.NewReader(fmt.Sprintf(`{"data":{"kind":"movieSet","id":%d,"creator":{"username":"fav"},"language":"xx","movie":{"id":%d,"title":"Movie","poster":{"id":%q,"extension":"jpg","language":"xx"}}}}`,
			setID, movie, routeSweepMediUXPosterID))
	case "/assets/original/" + routeSweepMediUXPosterID + ".jpg":
		header.Set("Content-Type", "image/jpeg")
		body = bytes.NewReader(f.poster)
	case "/assets/w300/" + routeSweepMediUXPosterID + ".avif", "/assets/placeholder/" + routeSweepMediUXPosterID + ".avif":
		return &http.Response{StatusCode: http.StatusNotFound, Header: header, Body: http.NoBody}, nil
	default:
		return nil, fmt.Errorf("unexpected Mediux lookup %s", path)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(body)}, nil
}

func TestMediUXLibraryPreviewApplyAdditionAndUndo(t *testing.T) {
	t.Run("keep up to date", func(t *testing.T) { testMediUXLibraryPreviewApplyAndUndo(t, true) })
	t.Run("one-time", func(t *testing.T) { testMediUXLibraryPreviewApplyAndUndo(t, false) })
}

func testMediUXLibraryPreviewApplyAndUndo(t *testing.T, updates bool) {
	if dsn, ok := store.NewTestPostgresTarget(t); ok {
		t.Setenv(config.DatabaseURLEnv, dsn)
	}
	var jpegData bytes.Buffer
	if err := jpeg.Encode(&jpegData, image.NewRGBA(image.Rect(0, 0, 2, 3)), nil); err != nil {
		t.Fatal(err)
	}
	transport := &mediuxLibraryTransport{calls: map[string]int{}, poster: jpegData.Bytes()}
	dir := t.TempDir()
	opts := Options{fixtureMediUXTransport: transport}
	configure := func(cfg *config.Config) { cfg.Catalog.TMDBDisabled = true }
	a := setupTestAppIn(t, dir, true, opts, configure)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ownerID := owner.ID
	old := time.Now().Add(-time.Hour).Unix()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := a.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(id, added int64) {
		t.Helper()
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,browsable,added_at,released_ts)
			VALUES (?, 'movie', ?, 'Local movie', 'local movie', 1, ?, 1500000000)`, core.MovieKey(id), id, added)
	}
	add(6100, old)
	add(6101, old)
	add(6102, old)
	add(6104, old)
	count := 4
	if raw := os.Getenv("ETHER_TEST_MEDIUX_SCALE"); raw != "" {
		var err error
		count, err = strconv.Atoi(raw)
		if err != nil || count < 4 {
			t.Fatalf("invalid scale %q", raw)
		}
		exec(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<?)
			INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,browsable,added_at,released_ts)
			SELECT CAST(? AS BIGINT)+n,'movie',100000+n,'Catalog movie','catalog movie',1,?,1500000000 FROM seq`,
			count-4, core.MovieKey(100000), old)
	}
	exec(`INSERT INTO catalog_manual_artwork(key,kind,data,content_type,stamp) VALUES (?, 'poster', ?, 'image/jpeg', 'owner:existing')`,
		core.MovieKey(6101), jpegData.Bytes())
	a.catalog.CatalogueSourcesChanged()

	const endpoint = "/ether/api/artwork/mediux/libraries"
	request := func(method, path, body string) artworkservice.MediUXLibraryJob {
		t.Helper()
		req := httptest.NewRequest(method, endpoint+path, strings.NewReader(body)).WithContext(ctx)
		req.RemoteAddr = "127.0.0.1:1000"
		req.Header.Set("X-Ether-Admin-Token", "test-owner")
		req.Header.Set("X-Ether-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		a.Handler().ServeHTTP(response, req)
		var job artworkservice.MediUXLibraryJob
		if err := json.Unmarshal(response.Body.Bytes(), &job); response.Code != 200 || err != nil || job.ID == "" {
			t.Fatalf("%s %s returned %d %s (decode %v)", method, path, response.Code, response.Body, err)
		}
		return job
	}
	job := request("POST", "", `{"libraryId":1,"creators":["FAV"],"language":"xx","slots":["poster"]}`)
	load := func() artworkservice.MediUXLibraryJob {
		t.Helper()
		current, err := a.artwork.ReadMediUXLibrary(ctx, ownerID, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		return current
	}
	pace := func(context.Context) error { return nil }
	// Drive the worker explicitly so the test can restart Ether between the
	// durable preview and the separate owner approval.
	m := a.mediuxArtwork().(*ownerMediUX)
	job = load()
	started := time.Now()
	m.workMediUXLibrary(store.WithBackgroundDB(ctx), pace)
	t.Logf("%s preview of %d titles took %s", store.DialectOf(a.db), count, time.Since(started))
	job = load()
	if job.Phase != "ready" || job.WithSets != 3 || job.Scanned != count || job.Eligible != 2 || len(job.Samples) != 2 || job.Samples[0].Creator != "fav" || job.FeedUpdates {
		t.Fatalf("preview = %+v", job)
	}
	sample := httptest.NewRequest(http.MethodGet, endpoint+"/"+job.ID+"/images/"+job.Samples[0].Key, nil).WithContext(ctx)
	sample.RemoteAddr = "127.0.0.1:1000"
	sample.Header.Set("X-Ether-Admin-Token", "test-owner")
	sampleImage := httptest.NewRecorder()
	a.Handler().ServeHTTP(sampleImage, sample)
	if sampleImage.Code != http.StatusOK || sampleImage.Header().Get("Content-Type") != "image/jpeg" ||
		!bytes.Equal(sampleImage.Body.Bytes(), jpegData.Bytes()) {
		t.Fatalf("library sample original fallback: %d %s", sampleImage.Code, sampleImage.Header().Get("Content-Type"))
	}
	if _, err := a.artwork.ReadMediUXApplication(ctx, ownerID, artworkservice.MediUXLibraryChild(job.ID, core.MovieKey(6100))); err != core.ErrNotFound {
		t.Fatalf("preview wrote artwork: %v", err)
	}
	a.Close()
	a = setupTestAppIn(t, dir, true, opts, configure)
	m = a.mediuxArtwork().(*ownerMediUX)
	body := fmt.Sprintf(`{"action":"apply","excluded":[%q]}`, core.MovieKey(6104).String())
	if updates {
		body = fmt.Sprintf(`{"action":"apply","excluded":[%q],"feedUpdates":true}`, core.MovieKey(6104).String())
	}
	job = request("POST", "/"+job.ID, body)
	job = request("POST", "/"+job.ID, `{"action":"apply"}`)
	if job.FeedUpdates != updates {
		t.Fatalf("approve/retry consent = %v, want %v", job.FeedUpdates, updates)
	}
	job = load()
	started = time.Now()
	m.workMediUXLibrary(store.WithBackgroundDB(ctx), pace)
	t.Logf("%s apply of %d titles took %s", store.DialectOf(a.db), count, time.Since(started))
	job = load()
	if job.Phase != "active" || job.Applied != 1 || job.Skipped != 1 || job.Processed != count || job.Total != 1 || job.Done != 1 ||
		(job.Next > 0) != updates {
		t.Fatalf("apply = %+v", job)
	}
	seen, err := a.artwork.MediUXLibrarySeen(ctx, job.ID, []int64{int64(core.MovieKey(6100)), int64(core.MovieKey(6102))})
	if err != nil || seen[core.MovieKey(6100)] != updates || seen[core.MovieKey(6102)] != updates {
		t.Fatalf("membership checkpoint = %v, want tracked = %v (%v)", seen, updates, err)
	}
	assertStamp := func(id int64, expected string) {
		t.Helper()
		var stamp string
		err := a.db.QueryRowContext(ctx, `SELECT stamp FROM catalog_manual_artwork WHERE key=? AND kind='poster'`, core.MovieKey(id)).Scan(&stamp)
		if expected == "" && err == sql.ErrNoRows {
			return
		}
		if err != nil || expected == "" || !strings.HasPrefix(stamp, expected) {
			t.Fatalf("movie %d: stamp %q, want %q (err %v)", id, stamp, expected, err)
		}
	}
	assertStamp(6100, "mediux:")
	assertStamp(6101, "owner:existing")
	assertStamp(6102, "")
	assertStamp(6104, "")
	assertFeed := func(id int64) {
		t.Helper()
		childID := artworkservice.MediUXLibraryChild(job.ID, core.MovieKey(id))
		app, err := a.artwork.ReadMediUXApplication(ctx, ownerID, childID)
		if err != nil || app.FeedUpdates != updates || app.AutoSync {
			t.Fatalf("child %d consent = %v, legacy flag = %v (%v)", id, app.FeedUpdates, app.AutoSync, err)
		}
		targets, err := a.artwork.MediUXFeedTargets(ctx, ownerID)
		if err != nil || slices.Contains(targets[app.Set], childID) != updates {
			t.Fatalf("child %d daily feed targets = %v, want enrolled = %v (%v)", id, targets, updates, err)
		}
	}
	assertFeed(6100)

	// This title enters a concrete library after the job was activated even
	// though the catalogue insertion timestamp predates its activation.
	add(6103, old)
	a.catalog.CatalogueSourcesChanged()
	job.Through = time.Now().Add(-2 * time.Minute).Unix()
	calls := func() map[string]int {
		transport.mu.Lock()
		defer transport.mu.Unlock()
		return maps.Clone(transport.calls)
	}
	before := calls()
	// Exercise the due worker. For one-time jobs, simulate a leftover schedule
	// from the older behavior to prove it is retired before any requests.
	job.Next = time.Now().Add(-time.Second).Unix()
	job.Waiting = !updates
	if err := a.artwork.SaveMediUXLibrary(ctx, ownerID, &job); err != nil {
		t.Fatal(err)
	}
	m.workMediUXLibrary(store.WithBackgroundDB(ctx), pace)
	job = load()
	if updates {
		assertStamp(6103, "mediux:")
		assertFeed(6103)
		if job.Applied != 2 || job.InitiallyApplied != 1 || job.Processed != count+1 {
			t.Fatalf("addition = %+v", job)
		}
	} else {
		assertStamp(6103, "")
		if job.Next != 0 || job.Waiting || job.Applied != 1 || job.Processed != count {
			t.Fatalf("one-time job picked up later work: %+v", job)
		}
		if err := m.feedPass(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		if after := calls(); !maps.Equal(before, after) {
			t.Fatalf("one-time job made later calls: before %v, after %v", before, after)
		}
	}
	childID := artworkservice.MediUXLibraryChild(job.ID, core.MovieKey(6100))
	child, err := a.artwork.ReadMediUXApplication(ctx, ownerID, childID)
	if err != nil || len(child.Assets) != 1 {
		t.Fatalf("read installed artwork: %+v, %v", child, err)
	}
	asset := child.Assets[0].MediUXPreviewAsset
	revision := asset.Version
	asset.Source.Art.ID = "staged-replacement"
	staged := []artworkservice.MediUXImage{{Asset: asset, Data: jpegData.Bytes(), Type: "image/jpeg"}}
	header := child.Header
	header.UpdatedAt = time.Now().UTC()
	assertFeedSuppressed := func() {
		t.Helper()
		if targets, err := a.artwork.MediUXFeedTargets(ctx, ownerID); err != nil || len(targets) != 0 {
			t.Fatalf("inactive library selected for feed: %v (%v)", targets, err)
		}
		before := calls()
		if err := m.feedPass(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		if after := calls(); !maps.Equal(before, after) {
			t.Fatalf("inactive library hit provider: before %v, after %v", before, after)
		}
		if err := a.artwork.SyncMediUXFromFeed(ctx, ownerID, childID, header, staged); !errors.Is(err, artworkservice.ErrMediUXFeedInactive) {
			t.Fatalf("staged feed write should be inactive, got %v", err)
		}
		current, err := a.artwork.ReadMediUXApplication(ctx, ownerID, childID)
		if err != nil || len(current.Assets) != 1 || !current.FeedAvailable() || current.FeedUpdates ||
			current.Assets[0].Status != "applied" || current.Assets[0].Version != revision {
			t.Fatalf("inactive feed changed installed artwork or its consent: %+v (%v)", current, err)
		}
	}
	additionID := artworkservice.MediUXLibraryChild(job.ID, core.MovieKey(6103))
	explicit := true
	if updates {
		// An active phase by itself does not authorize inherited updates.
		job.FeedUpdates = false
		if err := a.artwork.SaveMediUXLibrary(ctx, ownerID, &job); err != nil {
			t.Fatal(err)
		}
		assertFeedSuppressed()
		job.FeedUpdates = true
		if err := a.artwork.SaveMediUXLibrary(ctx, ownerID, &job); err != nil {
			t.Fatal(err)
		}
		assertFeed(6100)
		if _, err := a.artwork.UpdateMediUXPreferences(ctx, ownerID, additionID, nil, &explicit); err != nil {
			t.Fatal(err)
		}
	}
	job = request("POST", "/"+job.ID, `{"action":"stop"}`)
	if job.Phase != "stopped" {
		t.Fatalf("stop = %+v", job)
	}
	if updates {
		addition, err := a.artwork.ReadMediUXApplication(ctx, ownerID, additionID)
		if err != nil || !addition.FeedUpdates {
			t.Fatalf("Stop cleared independent title consent: %+v (%v)", addition, err)
		}
		targets, err := a.artwork.MediUXFeedTargets(ctx, ownerID)
		if err != nil || len(targets) != 1 || !slices.Equal(targets[addition.Set], []string{additionID}) {
			t.Fatalf("Stop should leave only the independently opted-in title: %v (%v)", targets, err)
		}
		// Keep an edit the owner made after applying the batch.
		exec(`UPDATE catalog_manual_artwork SET stamp='owner:later' WHERE key=? AND kind='poster'`, core.MovieKey(6103))
		assertFeedSuppressed()
		// The owner can still opt in this set independently of its stopped
		// batch. The same staged image can now commit with that consent.
		if _, err := a.artwork.UpdateMediUXPreferences(ctx, ownerID, childID, nil, &explicit); err != nil {
			t.Fatal(err)
		}
		assertFeed(6100)
		if err := a.artwork.SyncMediUXFromFeed(ctx, ownerID, childID, header, staged); err != nil {
			t.Fatalf("individually opted-in set could not update: %v", err)
		}
		current, err := a.artwork.ReadMediUXApplication(ctx, ownerID, childID)
		if err != nil || len(current.Assets) != 1 || current.Assets[0].Version == revision || current.Assets[0].Source.Art.ID != asset.Source.Art.ID {
			t.Fatalf("independent feed update did not commit: %+v (%v)", current, err)
		}
	}
	job = request("POST", "/"+job.ID, `{"action":"revert"}`)
	job = load()
	m.workMediUXLibrary(store.WithBackgroundDB(ctx), pace)
	job = load()
	if job.Phase != "reverted" || job.Restored != 1 || (job.Preserved == 1) != updates {
		t.Fatalf("revert = %+v", job)
	}
	assertStamp(6100, "")
	assertStamp(6101, "owner:existing")
	if updates {
		assertStamp(6103, "owner:later")
	} else {
		assertStamp(6103, "")
	}
	if targets, err := a.artwork.MediUXFeedTargets(ctx, ownerID); err != nil || len(targets) != 0 {
		t.Fatalf("restored library still has feed targets: %v (%v)", targets, err)
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	for _, path := range []string{"/movies/6101/sets", "/movies/6102/sets", "/movie-set/10", "/config"} {
		if count := transport.calls[path]; count != 0 {
			t.Errorf("unexpected lookup %s (%d calls)", path, count)
		}
	}
	for _, path := range []string{"/assets/w300/" + routeSweepMediUXPosterID + ".avif", "/assets/placeholder/" + routeSweepMediUXPosterID + ".avif"} {
		if count := transport.calls[path]; count != 1 {
			t.Errorf("missing rendition %s was requested %d times, want 1", path, count)
		}
	}
	if count := transport.calls["/movies/6100/sets"]; count != 1 {
		t.Errorf("previewed title was looked up %d times", count)
	}
}
