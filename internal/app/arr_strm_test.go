package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

type testArrDownloadSTRM struct {
	t *testing.T
}

func (f testArrDownloadSTRM) ResolveArrDownloadSTRM(_ context.Context, id string, link *url.URL) (core.Release, error) {
	f.t.Helper()
	if id != "radarr" || link.Host != "127.0.0.1:32400" || link.Query().Get("token") != "signed-link" {
		return core.Release{}, core.ErrSourceUnavailable
	}
	return core.Release{ID: "pinned", Protocol: core.ProtocolTorrent, Target: &core.ReleaseTarget{ExactFile: "movie.mkv"}}, nil
}

func TestArrOwnSTRMUsesExactGrabbedRelease(t *testing.T) {
	link, err := readArrSTRM(strings.NewReader("\ufeff#EXTM3U\n\nhttp://127.0.0.1:32400/arr-download/radarr/stream/id/0?token=signed-link\nhttp://other.local/ignored"))
	if err != nil {
		t.Fatal(err)
	}
	resolved, owned, err := resolveArrSTRM(context.Background(), testArrDownloadSTRM{t}, "radarr", link)
	if err != nil || !owned || resolved.ID != "pinned" || resolved.Target.ExactFile != "movie.mkv" {
		t.Fatalf("not the exact grabbed release: %+v %t %v", resolved, owned, err)
	}
	link.RawQuery = "token=invalid"
	if _, own, err := resolveArrSTRM(context.Background(), testArrDownloadSTRM{t}, "radarr", link); !own || err == nil {
		t.Fatal("an invalid Ether link was allowed to become an HTTP source")
	}
	if _, own, err := resolveArrSTRM(context.Background(), struct{}{}, "radarr", link); !own || err == nil {
		t.Fatal("an Ether link was allowed without the internal resolver")
	}
}

func TestArrSTRMHTTPRangeAndBlockedFallback(t *testing.T) {
	ctx := context.Background()
	var requests atomic.Int32
	mediaBytes := []byte(strings.Repeat("sample-video", 1024))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://[fd00:ec2::254]/metadata", http.StatusFound)
			return
		}
		if r.Header.Get("Range") == "" {
			t.Error("media opened without a Range request")
		}
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(mediaBytes))
	}))
	defer server.Close()
	policy := egress.Current()
	egress.Set(egress.Policy{Enabled: true})
	defer egress.Set(policy)
	guard := &safefetch.Guard{
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "media.test" {
				return []netip.Addr{netip.MustParseAddr("10.0.0.20")}, nil
			}
			return nil, fmt.Errorf("unknown host")
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			if host != "10.0.0.20" {
				t.Errorf("blocked address reached the dialer: %s", host)
				return nil, errors.New("blocked")
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}
	service := debrid.NewService(config.Debrid{}, debrid.Options{DirectGuard: guard})
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	row := config.ArrIntegration{ID: "movies", Kind: "radarr", Name: "Movies", URL: "http://radarr.test", APIKey: "test-key",
		ArrSyncSettings: config.ArrSyncSettings{ArrPath: "/movies", EtherPath: root},
	}
	if err := cfg.Update(func(c *config.Config) error { c.ArrIntegrations = []config.ArrIntegration{row}; return nil }); err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, db: db, catalog: cat, collections: cols, debrid: service}
	title := core.Title{Key: core.MovieKey(78), Type: core.TypeMovie, Title: "Movie", IDs: core.IDs{TMDB: 78}}
	item := collections.ArrItem{ID: 17, TMDB: 78, HasFile: true, MovieFile: collections.ArrFile{Path: "/movies/movie.strm"}}
	if err := a.refreshArrItem(ctx, row, item.ID, item, &title); err != nil {
		t.Fatal(err)
	}
	sources := adapters.NewStreamSources(arrFallbackIndexer{})
	sources.SetArrFiles(a.arrLocalReleases, a.prepareArrFile, a.openArrFile)
	engine := debrid.NewEngine(service, debrid.EngineOptions{Inner: sources.WrapEngine(nil)})
	defer engine.Close()
	req := core.SearchRequest{Type: core.TypeMovie, ArrTitleKey: title.Key, Title: title.Title, IDs: title.IDs}
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "movie.strm"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("#EXTM3U\nhttp://media.test/movie.mp4\n")
	results, err := sources.Search(ctx, req)
	if err != nil || len(results) != 2 || requests.Load() != 0 {
		t.Fatalf("search should list a lazy STRM plus remote: %d, calls %d, %v", len(results), requests.Load(), err)
	}
	payload, err := sources.FetchNZB(ctx, results[0])
	if err != nil {
		t.Fatal(err)
	}
	media, err := engine.Open(ctx, results[0].ID, payload)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 32)
	if _, err := media.ReadAt(got, 64); err != nil || !bytes.Equal(got, mediaBytes[64:96]) {
		t.Errorf("bad media range: %q, %v", got, err)
	}
	_ = media.Close()
	if status := a.arrFileChecks.status(row); status == nil || status.Reachable != 1 {
		t.Fatalf("HTTP reachability: %+v", status)
	}
	for _, blocked := range []string{"http://169.254.169.254/latest/meta-data", "http://[fd00:ec2::254]/metadata", "http://127.0.0.1/media", "http://media.test/redirect"} {
		write(blocked)
		before := requests.Load()
		if _, err := sources.FetchNZB(ctx, results[0]); err == nil {
			t.Errorf("allowed %s", blocked)
		}
		want := int32(0)
		if strings.HasSuffix(blocked, "/redirect") {
			want++
		}
		if got := requests.Load() - before; got != want {
			t.Errorf("blocked link made %d requests, want %d", got, want)
		}
		if data, err := sources.FetchNZB(ctx, results[1]); err != nil || string(data) != "remote" {
			t.Fatalf("normal remote candidate did not remain available: %q, %v", data, err)
		}
	}
	if status := a.arrFileChecks.status(row); status == nil || status.Unreachable != 1 {
		t.Fatalf("STRM failure reachability: %+v", status)
	}
	write("http://media.test/movie.mp4\n" + strings.Repeat("#", maxArrSTRMBytes))
	if _, err := sources.FetchNZB(ctx, results[0]); err == nil {
		t.Fatal("cached STRM offer accepted a now-oversized file")
	}
	if found, err := sources.Search(ctx, req); err != nil || len(found) != 1 || found[0].ID != "remote" {
		t.Fatalf("oversized STRM did not fall back: %d, %v", len(found), err)
	}
}

func TestArrLocalReleasesAllowedDuringSpeculativePrewarm(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	row := config.ArrIntegration{
		ID:   "tv",
		Kind: "sonarr",
		Name: "Sonarr",
		URL:  "http://sonarr.test",
		ArrSyncSettings: config.ArrSyncSettings{
			ArrPath:   "/tv",
			EtherPath: root,
		},
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.ArrIntegrations = []config.ArrIntegration{row}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, db: db, catalog: cat, collections: cols}

	show := core.Title{Key: core.ShowKey(81723), Type: core.TypeShow, Title: "Show", IDs: core.IDs{TMDB: 81723}}
	if err := os.WriteFile(filepath.Join(root, "ep1.mkv"), []byte("video-data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ep2.strm"), []byte("http://media.test/ep2.mkv"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "ep2.strm"), filepath.Join(root, "ep3-link.mkv")); err != nil {
		t.Fatal(err)
	}
	item := collections.ArrItem{
		ID:   1221,
		TMDB: 81723,
		EpisodePaths: []collections.ArrEpisodePath{
			{Season: 4, Episode: 6, Path: "/tv/ep1.mkv"},
			{Season: 4, Episode: 7, Path: "/tv/ep2.strm"},
			{Season: 4, Episode: 8, Path: "/tv/ep3-link.mkv"},
		},
	}
	if err := a.refreshArrItem(ctx, row, item.ID, item, &show); err != nil {
		t.Fatal(err)
	}
	rawItem, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE arr_titles SET data=? WHERE key=?`, string(rawItem), int64(show.Key)); err != nil {
		t.Fatal(err)
	}

	detailCtx := core.WithIndexerPurpose(ctx, core.IndexerPurposeDetail)
	unattendedCtx := core.WithUnattendedSearch(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup))
	specCtx, cancelSpec := core.WithSpeculative(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup))
	defer cancelSpec()
	bgCtx := core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "detail", ctx: detailCtx},
		{name: "unattended", ctx: unattendedCtx},
		{name: "speculative", ctx: specCtx},
		{name: "background", ctx: bgCtx},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqMKV := core.SearchRequest{Type: core.TypeEpisode, ArrTitleKey: show.Key, Season: 4, Episode: 6}
			releases := a.arrLocalReleases(tc.ctx, reqMKV)
			if len(releases) != 1 || releases[0].Name != "ep1.mkv" {
				t.Fatalf("arrLocalReleases(mkv) = %+v, want ep1.mkv", releases)
			}
			if _, err := a.prepareArrFile(tc.ctx, releases[0]); err != nil {
				t.Fatalf("prepareArrFile(mkv) failed under %s: %v", tc.name, err)
			}

			for _, ep := range []int{7, 8} {
				reqStrm := core.SearchRequest{Type: core.TypeEpisode, ArrTitleKey: show.Key, Season: 4, Episode: ep}
				if got := a.arrLocalReleases(tc.ctx, reqStrm); len(got) != 0 {
					t.Fatalf("arrLocalReleases(ep%d strm) = %+v, want skipped under %s", ep, got, tc.name)
				}
				fg := a.arrLocalReleases(ctx, reqStrm)
				if len(fg) != 1 {
					t.Fatalf("foreground arrLocalReleases(ep%d strm) = %+v, want 1 release", ep, fg)
				}
				if _, err := a.prepareArrFile(tc.ctx, fg[0]); !errors.Is(err, core.ErrForegroundOnly) {
					t.Fatalf("prepareArrFile(ep%d strm) err = %v, want ErrForegroundOnly", ep, err)
				}
			}
		})
	}
}
