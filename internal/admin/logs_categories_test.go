package admin_test

import (
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
)

type logsResponse struct {
	Entries    []admin.LogEntry `json:"entries"`
	Total      int              `json:"total"`
	Categories []admin.LogFacet `json:"categories"`
	Components []admin.LogFacet `json:"components"`
}

func categorizedLogs(t *testing.T) http.Handler {
	t.Helper()
	store := newStore(t, nil)
	buf := admin.NewLogBuffer(50)
	log := slog.New(admin.TeeHandler(slog.NewTextHandler(io.Discard, nil), buf))
	log.Error("failed to open database", "err", "disk full")
	log.Debug("in-progress pin skipped: pin share of cache budget full", "component", "playback", "release", "Some.Movie.2160p", "bytes", 669509521)
	log.Error("release failed to open", "component", "playback", "session", "s1")
	log.Warn("segment late", "component", "transcode")
	log.Error("indexer search failed", "component", "newznab")
	log.With("frontend", "jellyfin").Error("frontend response", "status", 500)
	log.Info("catalog: refresh done")
	return admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), Logs: buf})
}

func getLogs(t *testing.T, h http.Handler, query string) logsResponse {
	t.Helper()
	rec := serve(h, req(http.MethodGet, "/ether/api/logs"+query, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET logs%s: %d %s", query, rec.Code, rec.Body)
	}
	var out logsResponse
	decode(t, rec, &out)
	return out
}

func messages(entries []admin.LogEntry) string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Category+": "+e.Message)
	}
	return strings.Join(out, " | ")
}

func facetCount(facets []admin.LogFacet, name string) int {
	for _, f := range facets {
		if f.Category == name || f.Component == name {
			return f.Count
		}
	}
	return -1
}

func TestLogsResponseCarriesCategories(t *testing.T) {
	h := categorizedLogs(t)
	got := getLogs(t, h, "")
	want := "server: failed to open database | playback: in-progress pin skipped: pin share of cache budget full | playback: release failed to open | playback: segment late | sources: indexer search failed | apps: frontend response | library: catalog: refresh done"
	if messages(got.Entries) != want {
		t.Fatalf("entries:\n got %s\nwant %s", messages(got.Entries), want)
	}
	if len(got.Categories) != 10 || got.Categories[0].Category != "server" || got.Categories[9].Category != "other" {
		t.Fatalf("categories should list every bucket in order: %+v", got.Categories)
	}
	if facetCount(got.Categories, "playback") != 3 || facetCount(got.Categories, "other") != 0 {
		t.Fatalf("category counts: %+v", got.Categories)
	}
	if facetCount(got.Components, "playback") != 2 || facetCount(got.Components, "newznab") != 1 || got.Components[0].Component != "playback" {
		t.Fatalf("component counts, busiest first: %+v", got.Components)
	}
}

func TestLogsFilterByCategoryLevelAndText(t *testing.T) {
	h := categorizedLogs(t)
	// "What went wrong in Playback": errors in one category.
	got := getLogs(t, h, "?category=playback&level=error")
	if messages(got.Entries) != "playback: release failed to open" {
		t.Fatalf("playback errors: %s", messages(got.Entries))
	}
	// The category counts ignore the category filter but keep level.
	if facetCount(got.Categories, "server") != 1 || facetCount(got.Categories, "playback") != 1 || facetCount(got.Categories, "sources") != 1 {
		t.Fatalf("counts under level=error: %+v", got.Categories)
	}
	// Several categories, comma-separated or repeated; unknown ones ignored.
	for _, q := range []string{"?category=server,sources", "?category=server&category=sources", "?category=server&category=sources&category=bogus"} {
		if got := getLogs(t, h, q); messages(got.Entries) != "server: failed to open database | sources: indexer search failed" {
			t.Fatalf("%s: %s", q, messages(got.Entries))
		}
	}
	// Combined with the text filter.
	if got := getLogs(t, h, "?category=playback&q=segment"); messages(got.Entries) != "playback: segment late" {
		t.Fatalf("category+q: %s", messages(got.Entries))
	}
	// Existing parameters keep working on their own.
	if got := getLogs(t, h, "?level=warn&q=frontend"); messages(got.Entries) != "apps: frontend response" {
		t.Fatalf("level+q: %s", messages(got.Entries))
	}
}

func TestLogsFilterByComponent(t *testing.T) {
	h := categorizedLogs(t)
	got := getLogs(t, h, "?component=playback")
	if messages(got.Entries) != "playback: in-progress pin skipped: pin share of cache budget full | playback: release failed to open" {
		t.Fatalf("component=playback: %s", messages(got.Entries))
	}
	// The component counts ignore the component filter; category counts
	// apply it.
	if facetCount(got.Components, "transcode") != 1 || facetCount(got.Categories, "playback") != 2 || facetCount(got.Categories, "server") != 0 {
		t.Fatalf("facets under component=playback: %+v %+v", got.Components, got.Categories)
	}
	if got := getLogs(t, h, "?component=playback,transcode&level=warn"); messages(got.Entries) != "playback: release failed to open | playback: segment late" {
		t.Fatalf("components+level: %s", messages(got.Entries))
	}
	if got := getLogs(t, h, "?component=newznab&category=playback"); len(got.Entries) != 0 {
		t.Fatalf("component AND category: %s", messages(got.Entries))
	}
}

func TestLogsDownloadAddsCategories(t *testing.T) {
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	dir := t.TempDir()
	body := `time=2026-12-10T10:00:00.000Z level=DEBUG msg="in-progress pin skipped: pin share of cache budget full" component=playback bytes=669509521` + "\n" +
		`time=2026-12-10T10:00:01.000Z level=ERROR msg="failed to open database" err="disk full"` + "\n" +
		"goroutine 1 [running]:\n"
	if err := os.WriteFile(filepath.Join(dir, "ether.log"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), LogDir: dir})
	r := req(http.MethodGet, "/ether/api/logs/download", "")
	r.Header.Set("X-Plex-Token", ownerToken)
	out := serve(h, r).Body.String()
	for _, want := range []string{
		"component=playback bytes=669509521 category=playback\n",
		`err="disk full" category=server` + "\n",
		"goroutine 1 [running]:\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "[running]: category=") {
		t.Fatalf("non-record line got a category:\n%s", out)
	}

	buf := admin.NewLogBuffer(10)
	slog.New(buf.Handler()).Warn("segment late", "component", "transcode")
	h = admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), Logs: buf, LogDir: t.TempDir()})
	r = req(http.MethodGet, "/ether/api/logs/download", "")
	r.Header.Set("X-Plex-Token", ownerToken)
	if out := serve(h, r).Body.String(); !strings.Contains(out, " WARN [playback] segment late component=transcode") {
		t.Fatalf("in-memory download:\n%s", out)
	}
}
