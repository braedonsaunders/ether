package app

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
)

type pairOptions struct {
	accept  bool   // the servers convert for each other
	film    string // ffmpeg's test picture; empty: a small one
	seconds int
}

// serverPair is a cluster of two full servers on one PostgreSQL schema, with
// their private connection, and one film that both can read.
type serverPair struct {
	apps  [2]*App
	urls  [2]string
	media []byte
	title core.Title
	owner int64

	database, ffmpeg, ffprobe string
}

func newServerPairWith(t *testing.T, o pairOptions) *serverPair {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires ffmpeg")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("requires ffprobe")
	}
	pgURL := clusterSchemaURL(t)
	t.Setenv("ETHER_DEPLOYMENT_FILE", "")
	t.Setenv(config.DatabaseURLEnv, "")
	t.Setenv(config.NodeRolesEnv, "")
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "media.mp4")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", cmp.Or(o.film, "testsrc2=size=320x240:rate=12"), "-f", "lavfi", "-i", "sine=frequency=440", "-t", strconv.Itoa(cmp.Or(o.seconds, 65)), "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-movflags", "+faststart", file).CombinedOutput(); err != nil {
		t.Fatalf("generate media: %v %s", err, out)
	}
	p := &serverPair{title: core.Title{Key: core.MovieKey(999), Type: core.TypeMovie, IDs: core.IDs{TMDB: 999}, Title: "Pair Fixture", Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}}
	p.database, p.ffmpeg, p.ffprobe = pgURL, ffmpeg, ffprobe
	if p.media, err = os.ReadFile(file); err != nil {
		t.Fatal(err)
	}
	var logs io.Writer = io.Discard
	if os.Getenv("ETHER_TEST_LOG") != "" {
		logs = os.Stderr
	}
	for n := range p.apps {
		dir := t.TempDir()
		if n > 0 {
			token, _, err := clusterconfig.NewToken(ctx, p.apps[0].db, p.apps[0].cfg, pgURL, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := clusterconfig.Join(ctx, clusterconfig.JoinOptions{DataDir: dir, Token: token.String()}); err != nil {
				t.Fatal(err)
			}
		}
		cfg, err := config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cfg.Close() })
		if err := cfg.Update(func(c *config.Config) error {
			c.SetupComplete = true
			if n == 0 {
				c.Database = config.Database{Driver: config.DatabasePostgres, URL: pgURL}
			}
			c.Plex.Token = "test-owner"
			c.Plex.RemoteAccess = false
			c.Server.DefaultStreamLimit = 8
			c.Server.InternalAddress = "https://127.0.0.1"
			c.Server.PrivatePort = 0
			c.Transcode.FFmpegPath, c.Transcode.FFprobePath = ffmpeg, ffprobe
			c.Transcode.HWAccel = "none"
			c.Transcode.AcceptRemoteTranscodes = o.accept
			c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "jellyfin": {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}}, "emby": {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}}, "vela": {Enabled: true}, "silo": {Enabled: true}}
			for i := range c.Quality.Profiles {
				c.Quality.Profiles[i].MinSizeMBPerMin, c.Quality.Profiles[i].MaxSizeMBPerMin = 0, 0
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		logger := slog.New(slog.NewTextHandler(logs, nil)).With("server", n)
		a, err := New(ctx, Options{
			DataDir: dir, Logger: logger, FixtureMedia: &operabilityMedia{tmdb: 999, relID: "pair-fixture", body: p.media},
			plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}},
			diskUsage:  func() (int64, int64, error) { return 1 << 40, 1 << 39, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.startCluster(ctx); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
				t.Fatal(err)
			}
			if err := a.catalog.UpsertTitle(ctx, p.title, true); err != nil {
				t.Fatal(err)
			}
			if _, err := a.db.ExecContext(ctx, "UPDATE catalog_titles SET detail=1,detail_at=? WHERE key=?", time.Now().Unix(), int64(p.title.Key)); err != nil {
				t.Fatal(err)
			}
		} else if err := a.users.RefreshViewers(ctx); err != nil {
			t.Fatal(err)
		}
		stop, err := a.startPrivateRuntime(ctx)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(a.Handler())
		a.frontends.start(ctx, server.Listener.Addr())
		t.Cleanup(func() {
			server.CloseClientConnections()
			server.Close()
			a.frontends.stop()
			stop()
			a.stopCluster()
			a.Close()
		})
		a.markPublicReady()
		p.apps[n], p.urls[n] = a, server.URL
	}
	owner, err := p.apps[0].users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.owner = owner.ID
	if !o.accept {
		return p
	}
	for deadline := time.Now().Add(time.Minute); p.apps[0].deployment.getPlayback() == nil || p.apps[1].deployment.getPlayback() == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the servers don't take part in the cluster")
		}
	}
	return p
}

// balancedApp is one app behind a balancer that sends every request to the next server.
type balancedApp struct {
	t      *testing.T
	pair   *serverPair
	header http.Header
	next   int
	failed []string
}

func (b *balancedApp) request(ctx context.Context, method, path, body string, extra ...string) *http.Response {
	b.t.Helper()
	server := b.next % 2
	b.next++
	r, err := http.NewRequestWithContext(ctx, method, b.pair.urls[server]+path, strings.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	for k, values := range b.header {
		r.Header[k] = values
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(extra); i += 2 {
		r.Header.Set(extra[i], extra[i+1])
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		b.t.Fatal(err)
	}
	return resp
}

// call notes an answer that is an error and goes on, as an app does.
func (b *balancedApp) call(method, path, body string, extra ...string) []byte {
	b.t.Helper()
	server := b.next % 2
	resp := b.request(b.t.Context(), method, path, body, extra...)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode >= 300 {
		route, _, _ := strings.Cut(path, "?")
		b.failed = append(b.failed, fmt.Sprintf("%s %s on server %d: %d %v %.200s", method, route, server, resp.StatusCode, err, raw))
		b.t.Errorf("%s", b.failed[len(b.failed)-1])
	}
	return raw
}
